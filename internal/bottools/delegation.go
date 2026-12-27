package bottools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
	"tresorbot/internal/store"
)

// ContactView deliberately excludes workspace, runner and private instructions.
type ContactView struct {
	Target      string `json:"target"`
	Alias       string `json:"alias"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (h *Handler) Contacts(botID string) ([]ContactView, error) {
	contacts, err := h.s.ListContacts(botID)
	if err != nil {
		return nil, err
	}
	result := []ContactView{}
	for _, c := range contacts {
		b, err := h.s.GetBot(c.Target)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !b.Enabled || b.ID == botID {
			continue
		}
		if len(result) >= 100 || len(c.Description) > 4096 {
			return nil, errors.New("contacts exceed tool limit")
		}
		result = append(result, ContactView{b.ID, b.Alias, b.Name, c.Description})
	}
	return result, nil
}

// EarthView lists a runner the sender may target with TresorBotSendMessage.
type EarthView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Adapters is what the Earth reported it can run. A runtime switch must name
	// one of these, so listing them is how a bot picks a valid agent instead of
	// guessing a name and being refused. Absent means the Earth has not reported
	// its catalogue yet, which is not the same as offering nothing.
	Adapters []string `json:"adapters,omitempty"`
}

// Earths lists non-revoked runners available as SendToEarth targets.
func (h *Handler) Earths() ([]EarthView, error) {
	runners, err := h.s.ListRunners()
	if err != nil {
		return nil, err
	}
	out := []EarthView{}
	for _, r := range runners {
		if r.Revoked {
			continue
		}
		if len(out) >= 100 {
			return nil, errors.New("earths exceed tool limit")
		}
		adapters, err := h.s.RunnerAdapters(r.ID)
		if err != nil {
			adapters = nil
		}
		out = append(out, EarthView{ID: r.ID, Name: r.Name, Adapters: adapters})
	}
	return out, nil
}

// DelegationDefinitions returns the tool surface for a bot. A Worker has no
// memory and cannot delegate, so it only gets discovery tools; ordinary brains
// also get contacts and messaging. EarthList always ships so a brain can choose
// where TresorBotSendMessage should run.
func (h *Handler) DelegationDefinitions(botID string) ([]map[string]any, error) {
	contacts, err := h.Contacts(botID)
	if err != nil {
		return nil, err
	}
	b, err := h.s.GetBot(botID)
	if err != nil {
		return nil, err
	}
	definitions := []map[string]any{
		{"name": "TresorBotContactsList", "description": "List your currently permitted bot contacts and their descriptions.", "parameters": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}, "operation": "execute-tool", "label": "TresorBotContactsList"},
		{"name": "TresorBotEarthList", "description": "List the Earth machines available to run delegated work.", "parameters": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}, "operation": "execute-tool", "label": "TresorBotEarthList"},
	}
	if b.IsWorker() {
		// Worker: no memory, no delegation. It returns a final message to its caller.
		return definitions, nil
	}
	// The runtime switch ships for every brain, whatever its contacts: it is
	// about this conversation's own execution, not about reaching anyone. Its
	// schema is static -- no per-bot enum -- so the MCP bridge's process-lifetime
	// cache of /definitions stays correct.
	definitions = append(definitions, map[string]any{"name": "TresorBotRuntimeSwitch", "description": "Switch THIS conversation onto a real machine and a coding agent, or clear it back to a plain conversation. By default you have no agent runtime: you answer as a conversation, with your memory and tools. Call this only when the person asks for it, or when the work plainly needs a machine (a shell, files, a repository). It is expensive: the conversation starts on a different runtime, your prompt cache is lost, so do it at most once per conversation and never as a routine step. Send earth and agent together, plus compacted_conversation: a summary of what this conversation has done so far, which becomes the new runtime's only history and must stand on its own. To go back to a plain conversation, send clear: true with compacted_conversation and no earth or agent. Use TresorBotEarthList to see the Earths and the agents each one reports.", "parameters": map[string]any{"type": "object", "properties": map[string]any{"earth": map[string]any{"type": "string", "maxLength": 256, "description": "Earth id or name to run this conversation on. Omit only when clearing."}, "agent": map[string]any{"type": "string", "maxLength": 64, "description": "The agent adapter to run on that Earth, for example pi. Omit only when clearing."}, "compacted_conversation": map[string]any{"type": "string", "maxLength": 65536, "description": "A summary of this conversation so far. The new runtime has no other history, so it must be complete enough to continue from."}, "clear": map[string]any{"type": "boolean", "description": "Set true to drop the agent runtime and return this conversation to a plain conversation."}}, "required": []string{"compacted_conversation"}, "additionalProperties": false}, "operation": "execute-tool", "label": "TresorBotRuntimeSwitch"})
	if len(contacts) == 0 {
		return definitions, nil
	}
	targets := []string{}
	for _, c := range contacts {
		targets = append(targets, c.Target)
	}
	definitions = append(definitions, map[string]any{"name": "TresorBotSendMessage", "description": "Send a message to a permitted bot. Set async when the work is long: the recipient then works on its own and its answer arrives later as a separate message in this conversation, so reply to the user straight away. Otherwise this waits a short time for the reply, and if the recipient is still working when that runs out the answer also arrives later: tell the user you will report back and do not repeat the request. While a recipient you sent work to is still running, call this again with that job's child_task_id (synchronous only, no async) to add information to the same running job instead of starting a new one: the recipient reads it while it works, and its final answer still comes back the normal way. Use TresorBotContactsList to discover recipients and TresorBotEarthList to choose where the recipient should run. Include only the context you intend to share; do not copy private history.", "parameters": map[string]any{"type": "object", "properties": map[string]any{"target_bot": map[string]any{"type": "string", "enum": targets}, "task": map[string]any{"type": "string", "maxLength": 32768}, "relevant_context": map[string]any{"type": "string", "maxLength": 32768}, "earth": map[string]any{"type": "string", "maxLength": 256, "description": "Optional Earth id or name to run the recipient on. Omit to use the bot's default."}, "async": map[string]any{"type": "boolean", "description": "Set true when the work will take a long time. The recipient keeps working on its own and its answer arrives later as a separate message in this conversation, so you can reply to the user immediately instead of waiting."}, "child_task_id": map[string]any{"type": "string", "maxLength": 64, "description": "Optional. The child_task_id an earlier accepted TresorBotSendMessage returned: the text you send is given to that same running job as an update instead of starting a new one. Not allowed together with async."}}, "required": []string{"target_bot", "task", "relevant_context"}, "additionalProperties": false}, "operation": "execute-tool", "label": "TresorBotSendMessage"})
	return definitions, nil
}

// resolveEarth accepts a runner ID or an exact runner name and returns its ID.
func (h *Handler) resolveEarth(earth string) (string, error) {
	runners, err := h.s.ListRunners()
	if err != nil {
		return "", err
	}
	match := ""
	for _, r := range runners {
		if r.Revoked {
			continue
		}
		if r.ID == earth {
			return r.ID, nil
		}
		if r.Name == earth {
			if match != "" && match != r.ID {
				return "", errors.New("ambiguous earth name")
			}
			match = r.ID
		}
	}
	if match == "" {
		return "", errors.New("unknown earth")
	}
	return match, nil
}

func (h *Handler) ListEarthTool(ctx context.Context, r Request) (any, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 503, err
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(r.Arguments, &args) != nil || args == nil || len(args) != 0 {
		return domain("invalid_arguments"), 400, nil
	}
	earths, err := h.Earths()
	if err != nil {
		return nil, 503, err
	}
	return map[string]any{"earths": earths}, 200, nil
}

// PrepareDelegation persists child identity before admitting a long-lived HTTP
// subscriber. task_dependencies owns replay; no memory mutex spans this wait.
func (h *Handler) PrepareDelegation(ctx context.Context, scope Scope, r Request) (store.Task, any, int, error) {
	if err := ctx.Err(); err != nil {
		return store.Task{}, nil, 503, err
	}
	g, err := h.validateScope(scope)
	if err != nil {
		return store.Task{}, domain("execution_unauthorized"), 403, nil
	}
	var args struct {
		Target  string `json:"target_bot"`
		Task    string `json:"task"`
		Context string `json:"relevant_context"`
		Earth   string `json:"earth"`
		Async   bool   `json:"async"`
		// ChildTaskID turns this call into an update for work already sent: the
		// recipient reads the text while that job runs.
		ChildTaskID string `json:"child_task_id"`
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(r.Arguments, &fields) != nil || len(fields) < 3 || len(fields) > 6 {
		return store.Task{}, domain("invalid_arguments"), 400, nil
	}
	for _, name := range []string{"target_bot", "task", "relevant_context"} {
		var v string
		b, ok := fields[name]
		if !ok || bytes.Equal(bytes.TrimSpace(b), []byte("null")) || json.Unmarshal(b, &v) != nil {
			return store.Task{}, domain("invalid_arguments"), 400, nil
		}
	}
	for _, name := range []string{"earth", "child_task_id"} {
		raw, ok := fields[name]
		if !ok {
			continue
		}
		var v string
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &v) != nil {
			return store.Task{}, domain("invalid_arguments"), 400, nil
		}
	}
	d := json.NewDecoder(bytes.NewReader(r.Arguments))
	d.DisallowUnknownFields()
	var extra any
	if d.Decode(&args) != nil || d.Decode(&extra) != io.EOF || strings.TrimSpace(args.Task) == "" || len(args.Task) > 32768 || len(args.Context) > 32768 || len(args.Earth) > 256 || len(args.ChildTaskID) > 64 || !validOperationID(r.OperationID) {
		return store.Task{}, domain("invalid_arguments"), 400, nil
	}
	// A bot may never message itself.
	if args.Target == scope.BotID {
		return store.Task{}, domain("delegation_denied"), 403, nil
	}
	// A Worker has no memory and cannot delegate, so it cannot send messages.
	if sender, err := h.s.GetBot(scope.BotID); err == nil && sender.IsWorker() {
		return store.Task{}, domain("delegation_denied"), 403, nil
	}
	if args.ChildTaskID != "" {
		// Steering an existing job is synchronous by definition: the caller either
		// sees that job finish inside this call or waits for the answer later, and
		// "async while steering" would have no meaning. Refusing the combination
		// keeps the model from silently getting one of the two behaviours.
		if args.Async {
			return store.Task{}, domain("invalid_arguments"), 400, nil
		}
		// The parent scope is resolved the same way as admission, so the steering
		// call is authorized against the same identity as the original send.
		if _, err := h.validateScope(scope); err != nil {
			return store.Task{}, domain("execution_unauthorized"), 403, nil
		}
		child, payload, status := h.steerDelegation(ctx, scope, args.Target, args.ChildTaskID, args.Task, args.Context)
		return child, payload, status, nil
	}
	targetRunner := ""
	if args.Earth != "" {
		id, err := h.resolveEarth(args.Earth)
		if err != nil {
			return store.Task{}, domain("unknown_earth"), 400, nil
		}
		targetRunner = id
	}
	// The dependency hash includes context even when empty; replay cannot silently
	// change the specialist's input. Nothing from the parent is implicitly copied.
	body, _ := json.Marshal(map[string]string{"text": "Delegated task:\n" + args.Task + "\n\nRelevant context:\n" + args.Context, "delegated_task": args.Task, "relevant_context": args.Context})
	// Direct chat has no execution authority to fence against; the alias was
	// already resolved and the synthetic parent carries the identity. The
	// Earth-Pi path keeps its assignment/execution fence.
	var fences []store.ChildAdmissionFence
	if !scope.DirectChat {
		fences = append(fences, store.ChildAdmissionFence{RunnerID: scope.RunnerID, AssignmentID: scope.AssignmentID, ExecutionID: scope.ExecutionID, Epoch: scope.Epoch})
	}
	child, err := h.s.AdmitChild(g.TaskID, args.Target, r.OperationID, body, store.ChildOptions{TargetRunnerID: targetRunner, Async: args.Async}, fences...)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrConflict):
			return store.Task{}, domain("delegation_conflict"), 409, nil
		case errors.Is(err, store.ErrInvalid), errors.Is(err, store.ErrDisabled), errors.Is(err, store.ErrNotFound):
			return store.Task{}, domain("delegation_denied"), 403, nil
		}
		return store.Task{}, nil, 503, err
	}
	return child, nil, 200, nil
}

// AcceptedPayload is the answer to a delegation the sender should not wait for.
//
// It is deliberately not an error and not an empty result: the model needs to know
// the work was accepted so it can tell the user, and the user needs nothing else
// until the answer arrives on its own.
func AcceptedPayload(child store.Task) map[string]any {
	return map[string]any{
		"child_task_id": child.ID,
		"status":        "accepted",
		"note":          "The recipient is working on this. Its answer will arrive as a separate message in this conversation.",
	}
}

// SteerFunc delivers a steer message to the live execution of a delegated
// child. Nil means steering is not available in this process (for example a Sun
// without a runner transport); the tool then reports a clear refusal.
type SteerFunc func(ctx context.Context, child store.Task, text string) error

// WithSteer attaches the live-delivery hook a steer uses.
func (h *Handler) WithSteer(steer SteerFunc) *Handler {
	h.steer = steer
	return h
}

// steerDelegation routes a SendMessage call that names an existing child as an
// update for that job rather than a new delegation.
//
// Ownership is enforced through the parent row, not the current execution: a
// direct-chat parent is synthesized per execution, so the sender's second turn
// gets a fresh parent while the job it wants to steer still hangs off the first.
// What must match is the bot and the conversation, which is the scope the
// recipient's permission was granted for.
func (h *Handler) steerDelegation(ctx context.Context, scope Scope, target, childID, task, relevant string) (store.Task, any, int) {
	child, parent, status := h.resolveSteerable(scope, target, childID)
	if status != 200 {
		return store.Task{}, domain(steerCode(status)), status
	}
	text := strings.TrimSpace(task)
	if strings.TrimSpace(relevant) != "" {
		text += "\n\nRelevant context:\n" + strings.TrimSpace(relevant)
	}
	if text == "" {
		return store.Task{}, domain("invalid_arguments"), 400
	}
	if h.steer == nil {
		return store.Task{}, domain("steering_unavailable"), 503
	}
	senderName := "the bot that sent you this task"
	if sender, err := h.s.GetBot(parent.BotID); err == nil && strings.TrimSpace(sender.Name) != "" {
		senderName = sender.Name
	}
	// The recipient is mid-turn. Wording it as an update rather than a second
	// request is what keeps it folding the information into the work it is
	// already doing instead of starting over.
	message := "Update from " + senderName + " while you work (not a new task — fold this into what you are already doing; do not start over):\n\n" + text
	if err := h.steer(ctx, child, message); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// The execution ended between the check and delivery. The caller's
			// original send still answers later through the follow-up path.
			return store.Task{}, domain("child_not_running"), 409
		}
		return store.Task{}, domain("steering_unavailable"), 503
	}
	return child, map[string]any{
		"child_task_id": child.ID,
		"status":        "steered",
		"note":          "The update was given to the recipient while it works. Its answer will still arrive as a separate message in this conversation.",
	}, 200
}

// SteerAck reports whether a SendMessage result is the acknowledgement of a
// steer: the update reached a running recipient. Such a call must return at
// once rather than wait for the recipient, whose answer arrives on its own
// through the same follow-up path as the original send.
func SteerAck(payload any) bool {
	m, ok := payload.(map[string]any)
	if !ok {
		return false
	}
	status, _ := m["status"].(string)
	return status == "steered"
}

// steerCode maps a resolveSteerable refusal status onto a stable tool error code.
func steerCode(status int) string {
	if status == 409 {
		return "child_not_running"
	}
	return "delegation_denied"
}

// resolveSteerable loads the child a steer names and checks every condition
// that must hold before it is worth delivering anything.
func (h *Handler) resolveSteerable(scope Scope, target, childID string) (store.Task, store.Task, int) {
	if target == "" || childID == "" {
		return store.Task{}, store.Task{}, 400
	}
	info, err := h.s.RunningDelegatedChild(childID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Task{}, store.Task{}, 403
		}
		return store.Task{}, store.Task{}, 503
	}
	child, parent := info.Child, info.Parent
	// A bot may steer only a job it asked for, in the conversation that asked
	// for it. Comparing the conversation key is what stops a second chat of the
	// same bot from steering work a different chat started, which the sender
	// would otherwise be able to do on the strength of the bot alone.
	if parent.BotID != scope.BotID {
		return store.Task{}, store.Task{}, 403
	}
	if key := store.ConversationKeyForTask(parent); scope.ConversationKey != "" && key != "" && key != scope.ConversationKey {
		return store.Task{}, store.Task{}, 403
	}
	if target != child.BotID {
		return store.Task{}, store.Task{}, 403
	}
	// The contact grant must still hold: steering is a second message to the
	// same recipient, and a revoked contact must not keep sending it.
	contacts, err := h.s.ListContacts(parent.BotID)
	if err == nil {
		allowed := false
		for _, c := range contacts {
			if c.Target == child.BotID {
				allowed = true
				break
			}
		}
		if !allowed {
			return store.Task{}, store.Task{}, 403
		}
	}
	// Only a job that is actually running has a session to steer. A queued child
	// has not opened one yet, and a terminal child is already finished.
	if child.State != "running" || child.AssignmentID == "" || info.Runner == "" {
		return store.Task{}, store.Task{}, 409
	}
	// The adapter must say it supports mid-run input; a refusal here is clearer
	// than a message that arrives nowhere.
	caps, err := h.s.RunnerAdapterCapabilities(info.Runner, info.Adapter)
	if err == nil {
		steerable := false
		for _, c := range caps {
			if c == "steer" {
				steerable = true
				break
			}
		}
		// A runner that has never reported capabilities is treated as unknown
		// only when it reported nothing at all; when it reported the adapter,
		// the absence of the label is a refusal.
		if !steerable && len(caps) > 0 {
			return store.Task{}, store.Task{}, 403
		}
	}
	return child, parent, 200
}

func (h *Handler) validateScope(scope Scope) (store.GatewayRegistration, error) {
	if scope.DirectChat {
		// Direct chat is authorized by alias with no execution authority and no
		// durable parent task. Synthesize a lightweight parent so delegation can
		// attach a child via AdmitChild. The parent also carries the conversation
		// this execution belongs to, so a settled child's answer can find its way
		// back to the right chat later.
		t, err := h.s.EnsureDirectParent(scope.BotID, scope.ExecutionID, scope.ConversationKey)
		if err != nil {
			return store.GatewayRegistration{}, err
		}
		return store.GatewayRegistration{TaskID: t.ID}, nil
	}
	if scope.RunnerID == "" {
		return h.s.ValidateGatewayExecution(scope.ExecutionID, scope.AssignmentID, scope.BotID, scope.Alias, scope.Service, scope.Epoch)
	}
	task, err := h.s.ValidateNativeAssignment(scope.AssignmentID, scope.RunnerID, scope.Epoch)
	if err != nil || task.BotID != scope.BotID {
		return store.GatewayRegistration{}, store.ErrConflict
	}
	return store.GatewayRegistration{TaskID: task.ID}, nil
}

func validOperationID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// DelegationWait bounds how long a sending turn holds its request open waiting
// for a recipient.
//
// Delegation used to wait indefinitely. That made the answer depend on the
// sender's HTTP connection staying alive for as long as the recipient worked --
// a long file read or a slow machine routinely outlived it, and the answer was
// then lost even though the work had finished. The wait is now short enough to
// answer quick work in the same breath and short enough that a lost connection
// is rare, and anything slower is handed back to the conversation later.
const DelegationWait = 45 * time.Second

// ErrChildStillRunning reports that the wait elapsed with the recipient still
// working. It is not a failure: the child is healthy and its answer will be
// delivered separately, so callers must answer "on it" rather than report an
// error the user would read as the work being lost.
var ErrChildStillRunning = errors.New("child still running")

// AwaitChild waits without a bound. It is kept for callers that genuinely must
// see the outcome, and for tests; tool execution uses AwaitChildWithin.
func (h *Handler) AwaitChild(ctx context.Context, scope Scope, id string) (any, error) {
	return h.awaitChild(ctx, scope, id, 0)
}

// AwaitChildWithin waits at most wait for the child to settle, then reports
// ErrChildStillRunning so the caller can answer "on it" and let the follow-up
// arrive later.
func (h *Handler) AwaitChildWithin(ctx context.Context, scope Scope, id string, wait time.Duration) (any, error) {
	return h.awaitChild(ctx, scope, id, wait)
}

// awaitChild observes persistence only. Disconnection never cancels the child,
// expires a slot, or treats needs_attention as a terminal outcome.
func (h *Handler) awaitChild(ctx context.Context, scope Scope, id string, wait time.Duration) (any, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var deadline <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		deadline = timer.C
	}
	for {
		// Re-check authorization on every pass, exactly as before: a turn
		// cancelled mid-wait must stop observing, and ownership can only be
		// revoked while the wait is in flight.
		child, err := h.ownedChild(scope, id)
		if err != nil {
			return nil, err
		}
		switch child.State {
		case "completed":
			var result struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(child.Result, &result) != nil || len(result.Text) > 256*1024 {
				return nil, errors.New("invalid child result")
			}
			return map[string]any{"child_task_id": child.ID, "status": child.State, "text": result.Text}, nil
		case "failed", "cancelled":
			return map[string]any{"child_task_id": child.ID, "status": child.State, "error": map[string]string{"code": "child_" + child.State}}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline:
			return nil, ErrChildStillRunning
		case <-ticker.C:
		}
	}
}

// ownedChild resolves a child the scope may observe and reports the same
// authorization error callers already handle.
//
// Authorization is by bot and conversation, not by the current parent task row:
// a direct-chat parent is synthesized per execution, while the child a second
// turn waits on (or steers) hangs off the previous turn's parent. Comparing the
// parent task instead would make "wait for the job I just started" fail on the
// very next turn.
func (h *Handler) ownedChild(scope Scope, id string) (store.Task, error) {
	if _, err := h.validateScope(scope); err != nil {
		return store.Task{}, errors.New("delegation execution no longer authorized")
	}
	info, err := h.s.RunningDelegatedChild(id)
	if err != nil {
		return store.Task{}, err
	}
	if info.Parent.BotID != scope.BotID {
		return store.Task{}, errors.New("child does not belong to execution")
	}
	if key := store.ConversationKeyForTask(info.Parent); scope.ConversationKey != "" && key != "" && key != scope.ConversationKey {
		return store.Task{}, errors.New("child does not belong to execution")
	}
	return info.Child, nil
}

func (h *Handler) ListContactsTool(ctx context.Context, scope Scope, r Request) (any, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 503, err
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(r.Arguments, &args) != nil || args == nil || len(args) != 0 {
		return domain("invalid_arguments"), 400, nil
	}
	contacts, err := h.Contacts(scope.BotID)
	if err != nil {
		return nil, 503, err
	}
	return map[string]any{"contacts": contacts}, 200, nil
}
