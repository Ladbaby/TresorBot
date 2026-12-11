package environments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"tresorbot/internal/chatinput"
	"tresorbot/internal/store"
)

// DefaultMaxPendingPerBot bounds how much input work may queue behind one bot.
//
// It exists because an input is a firehose Sun does not control: a busy Slack
// workspace or a mail folder replay can produce events far faster than an Earth
// finishes turns. Without a cap the queue grows without bound and every upstream
// is told "accepted" for work that will age for hours. With it, the upstream is
// told to retry — which is the truth, and which keeps the queue honest.
const DefaultMaxPendingPerBot = 100

// Store is the persistence intake needs. It is an interface so intake can be
// tested without a database, and so the dependency is visible.
type Store interface {
	GetEnvironmentInstance(name string) (store.EnvironmentInstance, error)
	LookupEnvironmentEvent(instance, eventID string) (store.EnvironmentEvent, bool, error)
	RecordEnvironmentEvent(store.EnvironmentEvent) error
	GetBot(id string) (store.Bot, error)
	RecordInboundConversation(instance, conversation, label string) error
	BotByAlias(alias string) (store.Bot, error)
	ListContacts(botID string) ([]store.Contact, error)
	QueuedTaskCount(botID string) (int, error)
	AdmitTask(botID, scope, key string, input []byte) (store.Task, bool, error)
	// Conversation admission keeps a channel chat continuous instead of starting
	// a new conversation for every message.
	AdmitConversationTask(botID, scope, key, sessionID string, input []byte) (store.Task, bool, error)
	ConversationBySession(botID, scope, sessionID string) (store.ConversationRef, error)
	ConversationMessages(conversationID string) ([]chatinput.Message, error)
	// Commands act on a conversation rather than adding work to it.
	CancelActiveTurn(conversationID string) (string, error)
	ResetConversation(botID, scope, sessionID string) error
}

// ErrInvalidCommand reports a command Sun does not implement.
var ErrInvalidCommand = errors.New("unknown command")

// Intake is the single admission path for every input source.
//
// Everything inbound — an adapter's emitted event, a webhook the adapter parsed,
// a scheduled tick — goes through Admit. That is what makes dedupe, backpressure
// and provenance uniform: a new source cannot accidentally skip them, because
// there is no other door.
type Intake struct {
	Store Store
	// MaxPendingPerBot bounds queued work per bot. Zero uses the default.
	MaxPendingPerBot int
	// Wake nudges the dispatcher after admission. Nil is allowed, for tests.
	Wake func()
	// Logf records admission decisions that an operator may need to see.
	Logf func(format string, args ...any)
	// Inspect reports one configured instance and its resolved bot. It is a hook
	// rather than a store method because the host layer owns instance caching.
	Inspect func(instance string) (Instance, error)
	// Signal shows status to the person waiting. It is best-effort: a channel that
	// cannot render it, or a failure to send, must not affect admission.
	Signal func(instance string, p SignalParams)
}

// Instance is what intake needs to know about a configured input source.
type Instance struct {
	Name        string
	Environment string
	BotID       string
	Enabled     bool
}

func (i *Intake) signal(instance string, p SignalParams) {
	if i.Signal == nil {
		return
	}
	// Never block admission on a courtesy.
	go i.Signal(instance, p)
}

func (i *Intake) logf(format string, args ...any) {
	if i.Logf != nil {
		i.Logf(format, args...)
	}
}

func (i *Intake) maxPending() int {
	if i.MaxPendingPerBot > 0 {
		return i.MaxPendingPerBot
	}
	return DefaultMaxPendingPerBot
}

// Admit validates, dedupes, renders and admits one event.
//
// The return value is the ack the adapter receives, and its shape is the whole
// contract: an adapter advances its cursor only on Accepted, or on !Retryable.
// The ordering below is therefore not arbitrary:
//
//  1. Validate the envelope, before touching state.
//  2. Check the event ledger, before resolving anything that can change. A bot's
//     alias is mutable and admission's dedupe hash binds the bot id, so resolving
//     first would let a retarget turn a redelivery into a conflict.
//  3. Resolve the instance and bot, so a misconfigured source is rejected
//     permanently instead of being retried forever.
//  4. Apply backpressure, which is retryable by nature.
//  5. Render and admit, then record the outcome.
func (i *Intake) Admit(ctx context.Context, e Event) (Ack, error) {
	if err := ctx.Err(); err != nil {
		return Retry("cancelled"), err
	}
	if err := e.Validate(); err != nil {
		i.logf("input %q rejected event: %v", e.Instance, err)
		return Reject("invalid_event"), err
	}
	if i.Store == nil || i.Inspect == nil {
		return Retry("intake_unavailable"), errors.New("intake is not configured")
	}
	// A command is answered here rather than admitted as work: /stop and /new do
	// something to the conversation, and running a model to say so would cost a
	// turn and depend on the model choosing to comply.
	if e.Kind == KindCommand {
		return i.command(ctx, e)
	}
	// Step 2: the ledger is authoritative for "already handled". A duplicate of a
	// previously rejected event is acknowledged too, so an upstream that retries a
	// permanently bad event eventually stops.
	if recorded, found, err := i.Store.LookupEnvironmentEvent(e.Instance, e.EventID); err != nil {
		return Retry("ledger_unavailable"), err
	} else if found {
		if recorded.TaskID == "" {
			// Already rejected once. Report the same verdict without re-admitting.
			i.logf("input %q duplicate event %q was previously rejected: %s", e.Instance, e.EventID, recorded.RejectedReason)
			return Accept("", true), nil
		}
		return Accept(recorded.TaskID, true), nil
	}
	// Step 3: resolve the instance, then the bot.
	inst, err := i.Inspect(e.Instance)
	if err != nil {
		return i.reject(e, "unknown_instance", err)
	}
	if !inst.Enabled {
		return i.reject(e, "instance_disabled", fmt.Errorf("%w: %s", ErrUnknownInstance, e.Instance))
	}
	bot, err := i.resolveBot(inst, e.Target)
	if err != nil {
		return i.reject(e, "unknown_target", err)
	}
	if err := i.authorizeTarget(inst, bot, e.Target); err != nil {
		return i.reject(e, "unauthorized_target", err)
	}
	if !bot.Enabled {
		return i.reject(e, "bot_disabled", fmt.Errorf("%w: %s", ErrUnknownTarget, bot.ID))
	}
	// Step 4: backpressure.
	pending, err := i.Store.QueuedTaskCount(bot.ID)
	if err != nil {
		return Retry("backpressure_check_failed"), err
	}
	if pending >= i.maxPending() {
		i.logf("input %q deferred event %q: bot %s has %d queued (cap %d)", e.Instance, e.EventID, bot.Alias, pending, i.maxPending())
		return Retry("bot_pending_cap"), ErrBackpressure
	}
	// Step 5: render and admit.
	rendered, err := Render(e)
	if err != nil {
		return i.reject(e, "render_failed", err)
	}
	// Step 6: admit.
	//
	// An event that names a conversation is admitted as a conversation turn, keyed
	// on that conversation, so its history accumulates. Admitting it as a plain
	// task fed a bare text payload with no chat array and no session id, and
	// AdmitTask mints a fresh session for each one -- which is why every Telegram
	// message started a brand-new conversation with no memory of the last.
	var task store.Task
	var created bool
	scope := "input:" + e.Instance
	if e.ReplyTo != nil && e.ReplyTo.Conversation != "" {
		sessionID := "input:" + e.Instance + ":" + e.ReplyTo.Conversation
		task, created, err = i.admitTurn(scope, bot, sessionID, e.EventID, rendered)
	} else {
		task, created, err = i.Store.AdmitTask(bot.ID, scope, e.EventID, rendered)
	}
	if err != nil {
		// A conversation whose previous turn has not settled is retryable: the
		// upstream keeps the message and redelivers it once the turn finishes, so a
		// quick follow-up queues behind the first instead of being dropped.
		if errors.Is(err, store.ErrConversationBusy) {
			return Retry("conversation_busy"), err
		}
		// ErrConflict here means request_keys already holds this (scope, key) with a
		// different content hash. Treating it as retryable would loop forever, so it
		// is recorded as a rejection and acknowledged.
		if errors.Is(err, store.ErrConflict) {
			return i.reject(e, "duplicate_key_conflict", err)
		}
		if errors.Is(err, store.ErrDisabled) {
			return i.reject(e, "bot_disabled", err)
		}
		if errors.Is(err, store.ErrInvalid) {
			return i.reject(e, "invalid_task", err)
		}
		return Retry("admission_failed"), err
	}
	// A signal, not a delivery: this only tells the person the message arrived.
	// Sent after admission so a rejected event does not react to itself.
	if e.ReplyTo != nil && e.ReplyTo.Conversation != "" {
		i.signal(e.Instance, SignalParams{Instance: e.Instance, Route: *e.ReplyTo, State: SignalWorking, TaskID: task.ID})
	}
	occurred := ""
	if !e.OccurredAt.IsZero() {
		occurred = e.OccurredAt.UTC().Format("2006-01-02T15:04:05Z07:00")
	}
	// A conversation that reached this bot is allowed to be answered. Recorded
	// before the task runs so that a reply produced quickly cannot lose a race with
	// its own allow-list entry, which would refuse the answer to a message Sun had
	// just accepted.
	if e.ReplyTo != nil && e.ReplyTo.Conversation != "" {
		label := e.Origin.Sender
		if e.Origin.Channel != "" && e.Origin.Channel != "direct" {
			label = strings.TrimSpace(e.Origin.Channel + " " + label)
		}
		if err := i.Store.RecordInboundConversation(e.Instance, e.ReplyTo.Conversation, label); err != nil {
			// Not fatal: the message is still answerable from the tool path if the
			// operator has allowed the conversation, and refusing the message over a
			// bookkeeping failure would lose real content.
			i.logf("input %q could not record conversation %q: %v", e.Instance, e.ReplyTo.Conversation, err)
		}
	}
	// Recording the outcome after admission is deliberate: a crash between the two
	// leaves a task with no ledger row, and the next delivery re-admits it as a
	// duplicate through request_keys, which is safe. The reverse order would record
	// an event as handled that no task exists for — a lost event.
	// The route is persisted with the event because it is the only record of where a
	// reply belongs. It is opaque JSON written by the adapter; if it cannot be
	// marshalled the event is still admitted, since losing the reply target is
	// better than losing the message.
	replyTo := ""
	if e.ReplyTo != nil {
		if raw, err := json.Marshal(e.ReplyTo); err == nil {
			replyTo = string(raw)
		} else {
			i.logf("input %q event %q has an unusable reply route: %v", e.Instance, e.EventID, err)
		}
	}
	if err := i.Store.RecordEnvironmentEvent(store.EnvironmentEvent{Instance: e.Instance, EventID: e.EventID, Kind: e.Kind, OccurredAt: occurred, TaskID: task.ID, ReplyTo: replyTo}); err != nil {
		i.logf("input %q could not record event %q: %v", e.Instance, e.EventID, err)
		return Retry("ledger_write_failed"), err
	}
	if created && i.Wake != nil {
		i.Wake()
	}
	if created {
		i.logf("input %q admitted event %q as task %s for bot %s (%s)", e.Instance, e.EventID, task.ID, bot.Alias, e.Kind)
	}
	return Accept(task.ID, !created), nil
}

// authorizeTarget decides whether an instance may send work to a bot other than
// its own.
//
// An adapter writes Event.Target, so it is untrusted input. Without this check a
// single installed input could address every bot in Sun — it would know their ids
// or aliases and nothing would stop it. The gate is a real contact edge from the
// instance's configured bot, which is exactly the permission an operator already
// grants deliberately on the Bots tab; delegation uses the same edge.
//
// The instance's own bot is always allowed: that is the configured destination,
// and requiring a self-contact would be nonsense.
func (i *Intake) authorizeTarget(inst Instance, bot store.Bot, target string) error {
	if strings.TrimSpace(target) == "" || bot.ID == inst.BotID {
		return nil
	}
	contacts, err := i.Store.ListContacts(inst.BotID)
	if err != nil {
		return err
	}
	for _, contact := range contacts {
		if contact.Target == bot.ID {
			return nil
		}
	}
	return fmt.Errorf("%w: instance %q may not reach bot %s", ErrUnknownTarget, inst.Name, bot.Alias)
}

// reject records a permanent verdict and returns it.
func (i *Intake) reject(e Event, code string, cause error) (Ack, error) {
	if err := i.Store.RecordEnvironmentEvent(store.EnvironmentEvent{Instance: e.Instance, EventID: e.EventID, Kind: e.Kind, RejectedReason: code}); err != nil {
		i.logf("input %q could not record rejection of %q: %v", e.Instance, e.EventID, err)
	}
	i.logf("input %q rejected event %q: %s (%v)", e.Instance, e.EventID, code, cause)
	return Reject(code), cause
}

// KindCommand marks an event that asks Sun to do something rather than say
// something. The adapter parses the user's text; Sun only acts on it.
const KindCommand = "command"

// command executes an adapter command and answers it.
//
// The command names are fixed here, not in each adapter, so /stop means the same
// thing on every channel and a new adapter cannot invent its own semantics.
func (i *Intake) command(ctx context.Context, e Event) (Ack, error) {
	if err := ctx.Err(); err != nil {
		return Retry("cancelled"), err
	}
	inst, err := i.Inspect(e.Instance)
	if err != nil {
		return i.reject(e, "unknown_instance", err)
	}
	bot, err := i.resolveBot(inst, e.Target)
	if err != nil {
		return i.reject(e, "unknown_target", err)
	}
	// A command with no conversation has nothing to act on: /stop names a turn
	// and /new names a conversation. Reaching the deref below without this check
	// panicked the whole intake path, which takes every other instance's messages
	// down with it.
	if e.ReplyTo == nil || e.ReplyTo.Conversation == "" {
		return i.reject(e, "command_without_conversation", fmt.Errorf("%w: command needs a conversation", ErrInvalidEvent))
	}
	scope := "input:" + e.Instance
	sessionID := "input:" + e.Instance + ":" + e.ReplyTo.Conversation

	switch strings.TrimSpace(e.Content.Text) {
	case "stop":
		ref, err := i.Store.ConversationBySession(bot.ID, scope, sessionID)
		if err != nil {
			return Retry("store_unavailable"), err
		}
		if ref.ConversationID == "" {
			return Accept("", false), nil
		}
		taskID, err := i.Store.CancelActiveTurn(ref.ConversationID)
		if err != nil {
			return Retry("cancel_failed"), err
		}
		ack := Accept(taskID, false)
		ack.Reply = &CommandReply{Text: "Stopped."}
		if taskID == "" {
			ack.Reply.Text = "Nothing to stop."
		}
		return ack, nil

	case "new":
		if err := i.Store.ResetConversation(bot.ID, scope, sessionID); err != nil {
			return Retry("store_unavailable"), err
		}
		ack := Accept("", false)
		ack.Reply = &CommandReply{Text: "Started a new conversation."}
		return ack, nil

	case "models":
		// The list belongs to the instance, not to whatever is currently selected.
		// Building it from the resolved target made it drift: after switching to
		// another bot, that bot became the head of the list AND was still in the
		// contacts, so it appeared twice and the bot the instance actually belongs
		// to disappeared -- leaving no way back.
		//
		// The target only decides which entry is marked active.
		own, err := i.Store.GetBot(inst.BotID)
		if err != nil {
			return Retry("store_unavailable"), err
		}
		choices := []CommandChoice{}
		seen := map[string]bool{}
		add := func(b store.Bot) {
			if b.Alias == "" || seen[b.Alias] || !b.Enabled {
				return
			}
			seen[b.Alias] = true
			choices = append(choices, CommandChoice{ID: b.Alias, Label: b.Name})
		}
		add(own)
		runnable, err := i.Store.ListContacts(inst.BotID)
		if err != nil {
			return Retry("store_unavailable"), err
		}
		for _, contact := range runnable {
			other, cerr := i.Store.GetBot(contact.Target)
			if cerr != nil {
				continue
			}
			add(other)
		}
		ack := Accept("", false)
		ack.Reply = &CommandReply{Text: "Which bot should answer here?", Choices: choices, Active: bot.Alias}
		return ack, nil
	}
	return i.reject(e, "unknown_command", fmt.Errorf("%w: %q", ErrInvalidCommand, e.Content.Text))
}

// admitTurn admits one user turn in an input conversation.
//
// AdmitConversationTask requires the full completed transcript plus one new user
// turn, so the earlier turns are replayed from the store. That is what makes a
// conversation continuous: the same session id keeps resolving to the same
// conversation, and the agent sees the messages that came before.
//
// A conversation whose previous turn has not settled yet comes back as
// ErrConflict. The caller treats that as retryable, so a fast second message
// queues behind the first instead of overwriting its history.
func (i *Intake) admitTurn(scope string, bot store.Bot, sessionID, key string, rendered []byte) (store.Task, bool, error) {
	var fields struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(rendered, &fields) != nil {
		return store.Task{}, false, fmt.Errorf("conversation turn: %w", store.ErrInvalid)
	}

	var messages []chatinput.Message
	previous, err := i.Store.ConversationBySession(bot.ID, scope, sessionID)
	if err != nil {
		return store.Task{}, false, err
	}
	if previous.ConversationID != "" {
		if messages, err = i.Store.ConversationMessages(previous.ConversationID); err != nil {
			return store.Task{}, false, err
		}
	}
	messages = append(messages, chatinput.Message{Role: "user", Content: fields.Text})

	// The model field is not decoration: chatinput.Parse requires it to equal the
	// bot's alias exactly, and admission rejects the turn otherwise.
	chat, err := json.Marshal(chatinput.Input{Model: bot.Alias, Messages: messages})
	if err != nil {
		return store.Task{}, false, err
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(rendered, &payload) != nil {
		return store.Task{}, false, fmt.Errorf("conversation turn: %w", store.ErrInvalid)
	}
	payload["chat"] = chat
	body, err := json.Marshal(payload)
	if err != nil {
		return store.Task{}, false, err
	}
	return i.Store.AdmitConversationTask(bot.ID, scope, key, sessionID, body)
}

// resolveBot finds the recipient: the event's target if it named one, otherwise
// the instance's configured bot.
//
// A target may be an id or an alias. Resolution says only that the bot exists; it
// says nothing about whether this instance may reach it. authorizeTarget is the
// gate, and the two are separate so an error message can tell an operator which
// of the two failed.
func (i *Intake) resolveBot(inst Instance, target string) (store.Bot, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return i.Store.GetBot(inst.BotID)
	}
	if bot, err := i.Store.GetBot(target); err == nil {
		return bot, nil
	}
	if bot, err := i.Store.BotByAlias(target); err == nil {
		return bot, nil
	}
	return store.Bot{}, fmt.Errorf("%w: %s", ErrUnknownTarget, target)
}

// OutcomeFor builds the delivery outcome for a settled task.
//
// Only a completed task carries model output. Every other state reports a stable
// code, because an adapter forwards this into a system a human reads and an
// agent's partial reasoning must not leak there. needs_attention is included even
// though it is not terminal: an upstream waiting on a reply would otherwise hang
// forever, which is a worse failure than an honest "it stopped".
func OutcomeFor(state string, result json.RawMessage) Outcome {
	switch state {
	case "completed":
		var payload struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(result, &payload)
		return Outcome{State: state, Text: payload.Text}
	case "failed":
		return Outcome{State: state, Code: resultCode(result, "failed")}
	case "cancelled":
		return Outcome{State: state, Code: resultCode(result, "cancelled")}
	case "needs_attention":
		return Outcome{State: state, Code: resultCode(result, "execution_uncertain"), Uncertain: true}
	default:
		// Not settled yet; the pump must not deliver a running task.
		return Outcome{}
	}
}

// resultCode extracts a stable code from a task result body, falling back when
// the body is not the expected shape.
func resultCode(result json.RawMessage, fallback string) string {
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(result, &payload); err == nil {
		if payload.Code != "" {
			return payload.Code
		}
		if payload.Message != "" && len(payload.Message) <= 200 {
			return payload.Message
		}
	}
	return fallback
}
