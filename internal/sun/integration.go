package sun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"tresorbot/internal/bottools"
	"tresorbot/internal/bridge"
	"tresorbot/internal/chatinput"
	"tresorbot/internal/config"
	"tresorbot/internal/contracts"
	"tresorbot/internal/gateway"
	"tresorbot/internal/runnertransport"
	"tresorbot/internal/store"
)

// botDecision builds the managed-tools decision for a bot: its memory index and
// guidance plus the TresorBot tool surface. The downstream model answers; the
// tools give it access to the bot's memory and contacts. Used for both direct
// chat and a Pi-driven task, so the downstream model sees the same brain.
//
// conversationKey names the conversation this decision is being built for. It is
// what a runtime switch is stored against, and what carries a handover summary
// from a previous runtime into this one. Empty means the turn has no
// identifiable conversation, which only costs the ability to switch.
func (a *Application) botDecision(bot store.Bot, clientFormat, conversationKey string) (any, error) {
	delegation, err := a.bottools.DelegationDefinitions(bot.ID)
	if err != nil {
		return nil, err
	}
	definition := append(bottools.Definitions(), delegation...)
	definitions := definition
	if a.environments != nil {
		definitions = append(definitions, bottools.EnvironmentDefinitions()...)
	}
	instructions := "You are the bot " + bot.Name + ". Use TresorBotMemoryList, TresorBotMemoryRead and TresorBotMemoryWrite for durable memory. Private memory belongs to this bot; shared writes require permission. Use TresorBotContactsList to discover permitted recipients and TresorBotSendMessage for explicitly requested communication; it runs the recipient on an Earth and waits for its reply. Include only the context you intend to share. Read revisions before modifying existing Markdown."
	instructions += " You answer as a conversation unless this conversation has been switched to an agent runtime; use TresorBotRuntimeSwitch only when the person asks for a machine or the work plainly needs one, since switching is expensive and loses the prompt cache."
	if index, err := a.memory.Index(bot.ID, bot.ID); err == nil && strings.TrimSpace(index) != "" {
		instructions += "\n\n" + index
	}
	// A conversation that arrived here from another runtime has a handover summary
	// as its only history. It goes below the bot's own identity so the bot knows
	// who it is before it reads what happened.
	if conversationKey != "" {
		if rt, err := a.store.GetConversationRuntime(bot.ID, conversationKey); err == nil && strings.TrimSpace(rt.Compacted) != "" {
			instructions += "\n\nWhere this conversation got to before it moved to this runtime:\n" + rt.Compacted
		}
	}
	// The stream policy shapes streaming response content only; the client's
	// stream request always governs the transport.
	streamCfg, err := a.store.StreamSettings()
	if err != nil {
		return nil, err
	}
	// Activity is the wording for progress frames; the gateway substitutes
	// {label}/{tool} with whatever step the bot is on.
	// The codec names the wire format the client actually spoke: the gateway
	// validates it against the route it is serving, so announcing chat for an
	// anthropic or gemini client would be rejected outright.
	return map[string]any{"kind": "managedTools", "service": "local", "codec": codecForClientFormat(clientFormat), "instructions": instructions, "tools": definitions,
		"stream": map[string]any{"heartbeat": streamCfg.Heartbeat, "show_intermediate": streamCfg.ShowIntermediate, "activity": streamCfg.Activity}}, nil
}

func (a *Application) integration(c config.Config) (*gateway.Registry, *bridge.Service, error) {
	if c.IntegrationToken == "" {
		return nil, nil, nil
	}
	registry, err := gateway.New(gateway.Config{URL: c.GatewayURL, BindingID: c.GatewayBindingID, ControlToken: c.GatewayControlToken, ServiceToken: c.IntegrationToken}, a.store)
	if err != nil {
		return nil, nil, err
	}
	// newTools, not bottools.New: a second handler without the bridge would answer
	// TresorBotToolSearch with "no environments are enabled" on the integration
	// path specifically, which looks like a configuration problem rather than a bug.
	tools := a.newTools()
	parse := func(raw json.RawMessage, alias string) (json.RawMessage, bool, error) {
		input, e := chatinput.Parse(raw, alias)
		if e != nil {
			return nil, false, e
		}
		body, _ := json.Marshal(map[string]any{"chat": input})
		return body, input.Stream, nil
	}
	service, err := bridge.New(bridge.Options{Token: c.IntegrationToken, ResolveBinding: registry.ResolveBinding, Store: a.store,
		ValidateChat: func(raw json.RawMessage, alias, format string) error {
			// The bot only reads a chat-shaped body. Every other format is served
			// by the gateway's codec, which already decoded and validated it, so
			// the bot's own reader must not reject a body it never sees.
			if format != "openai" {
				return nil
			}
			_, e := chatinput.Parse(raw, alias)
			return e
		},
		Invoke: bridge.ChatInvoker(a.store, func() { a.dispatch.Wake() }, parse),
		Managed: func(input bridge.Input, bot store.Bot) (any, error) {
			// No execution authority to verify: the bot is identified by the
			// requested alias resolved in the bridge. Supply its tools and memory.
			return a.botDecision(bot, input.Routing.ClientFormat, input.Conversation)
		},
		ChatDecision: func(bot store.Bot, bindingID, clientFormat, conversation string) (any, error) {
			// Direct chat: the resolved downstream model answers with the bot's
			// memory and tools attached. No Earth Pi session substitutes it.
			return a.botDecision(bot, clientFormat, conversation)
		},
		Tools: func(w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
			reply := func(status int, payload any) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{"version": contracts.IntegrationVersion, "payload": payload})
			}
			failure := func(status int, code string) {
				reply(status, map[string]any{"error": map[string]any{"code": code, "message": code, "retryable": status >= 500}})
			}
			var request contracts.ManagedToolRequest
			d := json.NewDecoder(bytes.NewReader(raw))
			d.DisallowUnknownFields()
			if d.Decode(&request) != nil || request.Validate() != nil {
				failure(400, "invalid_tool_request")
				return
			}
			ex := request.Execution
			// No execution authority to verify. Identify the bot from the alias the
			// gateway routed on, so tool effects land in the right bot's memory.
			bot, e := a.store.BotByAlias(ex.AliasID)
			if e != nil {
				failure(403, "bot_not_found")
				return
			}
			// Direct chat is the alias-resolved managed-tools turn: Tresor
			// synthesizes AssignmentID "chat" and there is no execution
			// authority. A gateway-registered turn carries a real assignment and
			// keeps its authority check.
			directChat := ex.AssignmentID == "chat"
			scope := bottools.Scope{ExecutionID: ex.ExecutionID, AssignmentID: ex.AssignmentID, BotID: bot.ID, Alias: ex.AliasID, Service: ex.Service, Epoch: ex.Epoch, DirectChat: directChat,
				// The client's conversation, forwarded by Tresor. Empty means this
				// call belongs to no identifiable conversation, and a tool that
				// needs one says so rather than acting on the whole bot.
				ConversationKey: request.ConversationID}
			toolRequest := bottools.Request{OperationID: request.OperationID, Tool: request.Tool, Arguments: request.Arguments, Reconcile: request.Reconcile}
			if request.Tool == "TresorBotEarthList" {
				payload, status, e := tools.ListEarthTool(r.Context(), toolRequest)
				if e != nil {
					failure(503, "tools_unavailable")
					return
				}
				reply(status, payload)
				return
			}
			if request.Tool == bottools.RuntimeSwitchTool {
				payload, status, e := tools.SwitchRuntime(r.Context(), scope, toolRequest)
				if e != nil {
					failure(503, "tool_operation_uncertain")
					return
				}
				reply(status, payload)
				return
			}
			if request.Tool == "TresorBotContactsList" {
				payload, status, e := tools.ListContactsTool(r.Context(), scope, toolRequest)
				if e != nil {
					failure(503, "contacts_unavailable")
					return
				}
				reply(status, payload)
				return
			}
			if request.Tool == "TresorBotSendMessage" {
				child, payload, status, e := tools.PrepareDelegation(r.Context(), scope, toolRequest)
				if e != nil {
					failure(503, "delegation_uncertain")
					return
				}
				if status != 200 {
					reply(status, payload)
					return
				}
				a.dispatch.Wake()
				// Commit only after durable admission so the service header
				// deadline stays separate from task time. No body heartbeat is
				// needed on this direct service channel; the final JSON remains bounded.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				if child.Async {
					_ = json.NewEncoder(w).Encode(map[string]any{"version": contracts.IntegrationVersion, "payload": bottools.AcceptedPayload(child)})
					return
				}
				payload, e = tools.AwaitChildWithin(r.Context(), scope, child.ID, bottools.DelegationWait)
				if errors.Is(e, bottools.ErrChildStillRunning) {
					// Not an error: the recipient is healthy and still working, and its
					// answer will arrive as a later turn. Reporting this as uncertain
					// used to tell the sender the outcome was lost when nothing was.
					payload = map[string]any{
						"child_task_id": child.ID,
						"status":        "accepted",
						"note":          "The recipient is still working. Its answer will arrive as a separate message in this conversation.",
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"version": contracts.IntegrationVersion, "payload": payload})
					return
				}
				if e != nil {
					replyPayload := map[string]any{"error": map[string]any{"code": "delegation_uncertain", "message": "delegation outcome unavailable", "retryable": false}}
					_ = json.NewEncoder(w).Encode(map[string]any{"version": contracts.IntegrationVersion, "payload": replyPayload})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"version": contracts.IntegrationVersion, "payload": payload})
				return
			}
			payload, status, e := tools.Execute(r.Context(), scope, toolRequest)
			if e != nil {
				failure(503, "tool_operation_uncertain")
				return
			}
			reply(status, payload)
		}})
	return registry, service, err
}
func (a *Application) authorizeGateway(registry *gateway.Registry) func(context.Context, store.Assignment, store.Task) (*runnertransport.GatewayScope, error) {
	if registry == nil {
		return nil
	}
	return func(ctx context.Context, assignment store.Assignment, task store.Task) (*runnertransport.GatewayScope, error) {
		var bot store.Bot
		if json.Unmarshal(task.Snapshot, &bot) != nil {
			return nil, store.ErrInvalid
		}
		g, e := registry.Ensure(ctx, assignment, bot)
		if e != nil {
			return nil, e
		}
		return &runnertransport.GatewayScope{URL: g.URL, Capability: g.Capability, ExecutionID: g.ExecutionID, AssignmentID: g.AssignmentID, Epoch: g.Epoch, Alias: g.Alias}, nil
	}
}

// codecForClientFormat names the gateway codec serving a client protocol. An
// unknown format falls back to chat, which the gateway then rejects explicitly
// rather than this service guessing at a wire contract.
func codecForClientFormat(format string) string {
	switch format {
	case "anthropic":
		return "anthropic-messages.v1"
	case "openai_responses":
		return "openai-responses.v1"
	case "gemini":
		return "gemini-generate-content.v1"
	}
	return "openai-chat.v1"
}
