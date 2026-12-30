package sun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
	// The guidance is composed in one place (instructions.go) so a chat turn and
	// an Earth agent turn see the same identity, tool guidance, memory index and
	// runtime handover. A pinned conversation runs on an agent runtime however
	// its turn reached this decision, so the prompt is told that rather than
	// being handed the plain-conversation wording by assumption.
	onEarth := false
	if conversationKey != "" {
		if rt, err := a.store.GetConversationRuntime(bot.ID, conversationKey); err == nil {
			onEarth = rt.Pinned()
		}
	}
	instructions := a.botInstructions(bot, conversationKey, onEarth)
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
	decision := map[string]any{"kind": "managedTools", "service": "local", "codec": codecForClientFormat(clientFormat), "instructions": instructions, "tools": definitions,
		"stream": map[string]any{"heartbeat": streamCfg.Heartbeat, "show_intermediate": streamCfg.ShowIntermediate, "activity": streamCfg.Activity}}
	// Results of delegated work that finished since this conversation's last
	// turn. A direct conversation's transcript is the client's, so the only
	// place to put them is this request's prompt; the engine inserts them
	// immediately before the person's new message, where they read as news
	// that arrived while they were away rather than as part of their own words.
	if conversationKey != "" {
		pending, err := a.store.TakePendingFollowUps(bot.ID, conversationKey)
		if err != nil {
			return nil, err
		}
		if len(pending) > 0 {
			notices := make([]map[string]string, 0, len(pending))
			ids := make([]string, 0, len(pending))
			for _, p := range pending {
				notices = append(notices, map[string]string{"content": "[Delegated task result — inserted automatically, not written by the user]\n\n" + p.Text})
				ids = append(ids, p.ID)
			}
			if err := a.store.MarkPendingFollowUpsDelivered(ids); err != nil {
				return nil, err
			}
			decision["notices"] = notices
		}
	}
	return decision, nil
}

func (a *Application) integration(c config.Config) (*gateway.Registry, *bridge.Service, error) {
	if c.IntegrationToken == "" {
		return nil, nil, nil
	}
	registry, err := gateway.New(gateway.Config{URL: c.GatewayURL, BindingID: c.GatewayBindingID, ControlToken: c.GatewayControlToken, ServiceToken: c.IntegrationToken}, a.store)
	if err != nil {
		return nil, nil, err
	}
	// The tool handler is read per call from a.bottools rather than captured here.
	// This service is built before environments open, and a handler from that
	// moment has no environment bridge, so its meta-tools would answer
	// TresorBotToolSearch with "no environments are enabled" while environments
	// are running.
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
			// Read per request: the environment bridge is attached after startup
			// replaced the handler, and this closure outlives it.
			tools := a.bottools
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
			// The gateway forwards whichever spelling the client requested, which
			// may differ from the stored alias by the optional `bot/` prefix, so
			// resolution normalises that instead of demanding the exact string.
			bot, e := a.store.BotByAliasOrSpelling(ex.AliasID)
			if e != nil {
				failure(403, "bot_not_found")
				return
			}
			// Direct chat is the alias-resolved managed-tools turn: Tresor
			// synthesizes AssignmentID "chat" and there is no execution
			// authority. A gateway-registered turn carries a real assignment and
			// keeps its authority check.
			directChat := ex.AssignmentID == "chat"
			scope := bottools.Scope{ExecutionID: ex.ExecutionID, AssignmentID: ex.AssignmentID, BotID: bot.ID, Alias: bot.Alias, Service: ex.Service, Epoch: ex.Epoch, DirectChat: directChat,
				// The client's conversation, forwarded by Tresor. Empty means this
				// call belongs to no identifiable conversation, and a tool that
				// needs one says so rather than acting on the whole bot. Normalised
				// here because Tresor forwards the client's raw identity verbatim.
				ConversationKey: store.NormalizeConversationKey(request.ConversationID)}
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
				if bottools.SteerAck(payload) {
					// The update reached a job that is already running. There is
					// nothing to wait for here: the recipient's answer comes back
					// through the follow-up path of the original send.
					_ = json.NewEncoder(w).Encode(map[string]any{"version": contracts.IntegrationVersion, "payload": payload})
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
				if childSettled(payload) {
					_ = a.store.MarkDelegationFollowUp(child.ID)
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
