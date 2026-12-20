package bottools

// TresorBotRuntimeSwitch lets a bot move its own conversation onto a real
// machine and a coding agent, or clear that and go back to being a plain
// conversation.
//
// A bot is a conversation identity: by default it has no agent runtime and the
// model answers with the bot's memory and tools attached. Some work needs a
// machine -- a shell, files, a repository -- and for that the agent may pin THIS
// conversation to an Earth and an adapter. Every later turn of the conversation
// then runs there until the pin is cleared.
//
// The pin is per conversation, never on the bot row, because the switch is
// expensive: the transcript goes to a different runtime and the prompt cache is
// lost. A bot that pinned its whole self would silently move every other
// conversation the owner has with it.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"tresorbot/internal/store"
)

// RuntimeSwitchTool is the name of the switch tool.
const RuntimeSwitchTool = "TresorBotRuntimeSwitch"

type runtimeSwitchArgs struct {
	Earth     string `json:"earth"`
	Agent     string `json:"agent"`
	Compacted string `json:"compacted_conversation"`
	Clear     bool   `json:"clear"`
}

// SwitchRuntime is the switch tool's handler.
//
// It stores the pin (which also closes the conversation it happened in) and
// reports where the conversation now runs. The compaction the caller supplied is
// stored with the pin and becomes the new runtime's only history.
func (h *Handler) SwitchRuntime(ctx context.Context, scope Scope, r Request) (any, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 503, err
	}
	var args runtimeSwitchArgs
	if err := decodeRuntimeSwitch(r.Arguments, &args); err != nil {
		return domain("invalid_arguments"), 400, nil
	}
	bot, err := h.s.GetBot(scope.BotID)
	if err != nil || !bot.Enabled {
		return domain("bot_disabled"), 403, nil
	}
	// A Worker exists to answer one caller, not to hold a conversation, so it has
	// nothing to switch.
	if bot.IsWorker() {
		return domain("runtime_denied"), 403, nil
	}
	// A turn with no conversation identity cannot be pinned, because "this
	// conversation only" would have nothing to mean. Refusing beats pinning the
	// whole bot, which would change what every other conversation does.
	key := strings.TrimSpace(scope.ConversationKey)
	if key == "" {
		return domain("no_conversation"), 400, nil
	}
	if len(args.Compacted) > store.MaxCompactedBytes {
		return domain("compacted_too_large"), 400, nil
	}
	// A switch must say what the next runtime inherits: it starts with no
	// transcript, so an empty summary would make the conversation look like it had
	// lost its history.
	if strings.TrimSpace(args.Compacted) == "" {
		return domain("compacted_required"), 400, nil
	}
	earth, agent := strings.TrimSpace(args.Earth), strings.TrimSpace(args.Agent)
	// Clearing drops the runtime; setting pins both together. Sending neither
	// without clear is malformed rather than a clear, so a forgotten field cannot
	// silently drop the runtime the person asked for.
	if args.Clear && (earth != "" || agent != "") {
		return domain("invalid_arguments"), 400, nil
	}
	if !args.Clear && (earth == "" || agent == "") {
		return domain("invalid_arguments"), 400, nil
	}
	runnerID := ""
	if !args.Clear {
		id, rerr := h.resolveEarth(earth)
		if rerr != nil {
			return domain("unknown_earth"), 400, nil
		}
		runnerID = id
	}
	// The write is recorded under its operation id, like every other tool, so a
	// replayed call reports the outcome it already had instead of acting twice.
	canonical, derr := json.Marshal([]any{RuntimeSwitchTool, json.RawMessage(r.Arguments), key})
	if derr != nil {
		return nil, 503, derr
	}
	sc, _ := json.Marshal(scope)
	op, _, err := h.s.BeginToolOperation(r.OperationID, hash(sc), hash(canonical))
	if errors.Is(err, store.ErrToolOperationConflict) {
		return domain("operation_conflict"), 409, nil
	}
	if err != nil {
		return nil, 503, err
	}
	if op.State == "complete" {
		var payload any
		if json.Unmarshal(op.Payload, &payload) != nil {
			return nil, 503, errors.New("invalid recorded tool outcome")
		}
		return payload, op.Status, nil
	}
	if args.Clear {
		if err := h.s.ClearConversationRuntime(scope.BotID, key, args.Compacted); err != nil {
			if errors.Is(err, store.ErrInvalid) {
				return h.complete(r.OperationID, domain("invalid_arguments"), 400)
			}
			return nil, 503, err
		}
		return h.complete(r.OperationID, map[string]any{
			"conversation_runtime": "cleared",
			"note":                 "This conversation is a plain conversation again. What it did before is in your instructions as a summary.",
		}, 200)
	}
	if err := h.s.SetConversationRuntime(scope.BotID, key, runnerID, agent, args.Compacted); err != nil {
		switch {
		case errors.Is(err, store.ErrInvalid):
			// The Earth does not offer that adapter, or the arguments were malformed.
			return h.complete(r.OperationID, domain("unknown_agent"), 400)
		case errors.Is(err, store.ErrNotFound):
			return h.complete(r.OperationID, domain("unknown_earth"), 400)
		default:
			return nil, 503, err
		}
	}
	return h.complete(r.OperationID, map[string]any{
		"conversation_runtime": map[string]any{"earth": runnerID, "agent": agent},
		"note":                 "This conversation now runs on that Earth and agent. The next message in it starts a new session there, with the summary you supplied as its history. Do not switch again in this conversation unless the person asks.",
	}, 200)
}

// decodeRuntimeSwitch enforces the tool's argument set strictly, the way the
// memory tools do: unknown keys are refused rather than ignored so a typo cannot
// look like it worked.
func decodeRuntimeSwitch(raw json.RawMessage, into *runtimeSwitchArgs) error {
	fields := map[string]json.RawMessage{}
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return errors.New("arguments must be an object")
	}
	allowed := map[string]bool{"earth": true, "agent": true, "compacted_conversation": true, "clear": true}
	for name := range fields {
		if !allowed[name] {
			return errors.New("unknown argument")
		}
	}
	// Types are checked here so a numeric earth or a string clear is a refusal
	// rather than a silent coercion.
	for name, target := range map[string]any{"earth": new(string), "agent": new(string), "compacted_conversation": new(string)} {
		value, ok := fields[name]
		if !ok {
			continue
		}
		if json.Unmarshal(value, target) != nil {
			return errors.New(name + " must be a string")
		}
	}
	if value, ok := fields["clear"]; ok {
		var clear bool
		if json.Unmarshal(value, &clear) != nil {
			return errors.New("clear must be true or false")
		}
	}
	return json.Unmarshal(raw, into)
}
