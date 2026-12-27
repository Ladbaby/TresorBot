package sun

// The follow-up pump hands a settled child's answer back to the conversation that
// asked for it.
//
// Before this existed, delegation was answered entirely by the sender's own turn:
// the tool call blocked until the recipient settled, so the result lived only as
// an HTTP response body. Anything slower than that connection was lost even
// though the work had finished -- a long file read, a slow machine, a restart.
// The wait is now bounded, and this pump closes the loop for everything that
// outlived it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"tresorbot/internal/environments"
	"tresorbot/internal/store"
)

// followUpBatch bounds one pass. A backlog is drained over several passes rather
// than in a single burst that would admit a hundred turns at once and bury the
// user in notifications.
const followUpBatch = 10

type followUpPump struct {
	store  *store.Store
	intake *environments.Intake
	logf   func(string, ...any)
	// direct queues a result whose parent is a direct conversation rather than an
	// environment turn. Nil means this process cannot reach those conversations
	// (no environments configured), in which case a direct parent is reported as
	// having no conversation exactly as before.
	direct   func(botID, conversationKey, childID, text string) error
	wake     chan struct{}
	done     chan struct{}
	stop     context.CancelFunc
	once     sync.Once
	inflight sync.Mutex
}

// newFollowUpPump builds the pump. intake may be nil in a deployment with no
// environments: a delegated result for a direct conversation is then still
// queued for the next request, which is the only route such a conversation has.
func newFollowUpPump(s *store.Store, intake *environments.Intake, logf func(string, ...any)) *followUpPump {
	if logf == nil {
		logf = log.Printf
	}
	if s == nil {
		return nil
	}
	ctx, stop := context.WithCancel(context.Background())
	p := &followUpPump{store: s, intake: intake, logf: logf, direct: s.AddPendingFollowUp, wake: make(chan struct{}, 1), done: make(chan struct{}), stop: stop}
	go p.run(ctx)
	return p
}

// Wake nudges the pump after a task settles.
func (p *followUpPump) Wake() {
	if p == nil {
		return
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *followUpPump) Close() {
	if p == nil {
		return
	}
	p.once.Do(p.stop)
	<-p.done
}

func (p *followUpPump) run(ctx context.Context) {
	defer close(p.done)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
		case <-tick.C:
			// A sweep as well as a nudge: a settle that arrived while this pass was
			// running, or a conversation that was busy last time, would otherwise
			// wait for an unrelated event.
		}
		p.drain(ctx)
	}
}

func (p *followUpPump) drain(ctx context.Context) {
	p.inflight.Lock()
	defer p.inflight.Unlock()
	for {
		if ctx.Err() != nil {
			return
		}
		children, err := p.store.SettledChildrenAwaitingFollowUp(followUpBatch)
		if err != nil {
			p.logf("follow-up: could not list settled children: %v", err)
			return
		}
		if len(children) == 0 {
			return
		}
		progressed := false
		for _, c := range children {
			if ctx.Err() != nil {
				return
			}
			done, err := p.deliver(c)
			if err != nil {
				// A hard failure is logged and left unmarked so a transient cause can
				// recover; a permanent one is bounded by the age check.
				p.logf("follow-up for child %s: %v", shortID(c.ChildID), err)
				continue
			}
			if done {
				progressed = true
			}
		}
		if !progressed {
			// Nothing moved, so another pass right now would repeat the same work.
			return
		}
	}
}

// deliver turns one settled child into a follow-up turn. It reports whether the
// child is finished with (answered or deliberately dropped) so the caller can
// stop looping.
func (p *followUpPump) deliver(c store.SettledChild) (bool, error) {
	// A stopped turn must not contradict the stop. The user asked for it to end,
	// and a late "here is the answer" would read as the stop having failed.
	if c.ParentStop {
		return true, p.mark(c.ChildID, "parent was stopped")
	}
	now := time.Now()
	if c.Stale(now) {
		return true, p.mark(c.ChildID, "result was too old to deliver")
	}

	parent, err := p.store.GetTask(c.ParentID)
	if err != nil {
		return false, fmt.Errorf("load parent: %w", err)
	}
	child, err := p.store.GetTask(c.ChildID)
	if err != nil {
		return false, fmt.Errorf("load child: %w", err)
	}

	// The instance and the chat come from the parent's own ledger row: that is the
	// only record of where the question was asked.
	event, ok, err := p.store.EnvironmentEventForTask(c.ParentID)
	if err != nil {
		return false, fmt.Errorf("load parent event: %w", err)
	}
	if !ok {
		// A direct conversation (a chat client reaching Sun through Tresor) has no
		// ledger row and no server-side turn to append. Its transcript belongs to
		// the client, which sends it whole on the next request, so the result waits
		// in the pending queue and is injected into that request before the
		// person's own message.
		key := store.ConversationKeyForTask(parent)
		if key == "" || p.direct == nil {
			return true, p.mark(c.ChildID, "parent has no conversation")
		}
		text := followUpText(parent, child)
		if text == "" {
			return true, p.mark(c.ChildID, "child produced nothing to report")
		}
		if err := p.direct(parent.BotID, key, c.ChildID, text); err != nil {
			return false, fmt.Errorf("queue follow-up: %w", err)
		}
		if err := p.mark(c.ChildID, "queued for direct chat"); err != nil {
			return false, err
		}
		p.logf("follow-up: queued result of child %s for the next turn of bot %s", shortID(c.ChildID), parent.BotID)
		return true, nil
	}
	var route environments.Route
	if event.ReplyTo != "" {
		if err := json.Unmarshal([]byte(event.ReplyTo), &route); err != nil {
			return false, fmt.Errorf("parent reply route: %w", err)
		}
	}
	if route.Conversation == "" || p.intake == nil {
		return true, p.mark(c.ChildID, "parent has no conversation")
	}

	text := followUpText(parent, child)
	if text == "" {
		return true, p.mark(c.ChildID, "child produced nothing to report")
	}

	_, created, err := p.intake.AdmitFollowUp(event.Instance, parent.BotID, route.Conversation, "followup:"+c.ChildID, text)
	if err != nil {
		if errors.Is(err, store.ErrConversationBusy) {
			// The user is mid-conversation. The answer waits for the next pass rather
			// than interrupting a turn in progress.
			return false, nil
		}
		if errors.Is(err, store.ErrConflict) {
			// This child was already injected under a different content hash, so the
			// hand-off has happened and repeating it would be wrong.
			return true, p.mark(c.ChildID, "already delivered")
		}
		return false, err
	}
	if !created {
		return true, p.mark(c.ChildID, "already delivered")
	}
	p.logf("follow-up: delivered result of child %s into bot %s", shortID(c.ChildID), parent.BotID)
	return true, nil
}

func (p *followUpPump) mark(childID, reason string) error {
	if err := p.store.MarkDelegationFollowUp(childID); err != nil {
		return fmt.Errorf("mark (%s): %w", reason, err)
	}
	return nil
}

// followUpText renders a settled child as the user-facing message body.
//
// It is written as something the user reads, not as a payload: the recipient's
// name says where the answer came from, and a failure is a sentence rather than a
// JSON error the user would have to interpret.
func followUpText(parent, child store.Task) string {
	name := strings.TrimSpace(child.BotName)
	if name == "" {
		name = "the other bot"
	}
	switch child.State {
	case "completed":
		var result struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(child.Result, &result) != nil {
			return ""
		}
		text := strings.TrimSpace(result.Text)
		if text == "" {
			// A completed child that produced no words: the recipient finished and
			// had nothing to say, which is a real outcome and worth one sentence
			// rather than silence the user would read as a lost answer.
			return fmt.Sprintf("%s finished the task you sent it, and had nothing to report.", name)
		}
		if len(text) > 8000 {
			text = text[:8000] + "\n\n[the rest was too long to include]"
		}
		return fmt.Sprintf("About the task you sent to %s:\n\n%s", name, text)
	case "failed":
		var failure struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(child.Result, &failure)
		detail := strings.TrimSpace(failure.Message)
		if detail == "" {
			detail = "it could not finish the task"
		}
		return fmt.Sprintf("%s could not finish the task you sent it: %s", name, detail)
	case "cancelled":
		return fmt.Sprintf("The task you sent to %s was stopped.", name)
	case "needs_attention":
		return fmt.Sprintf("%s lost contact while working on the task you sent it, so the outcome is unknown.", name)
	}
	return ""
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// childSettled reports whether a delegation tool result already carries the
// child's final outcome, so the sender must not be told the same thing a second
// time by the follow-up pump. A still-running child answers with "accepted",
// which is the one payload that leaves the follow-up owed.
func childSettled(payload any) bool {
	m, ok := payload.(map[string]any)
	if !ok {
		return false
	}
	switch m["status"] {
	case "completed", "failed", "cancelled", "needs_attention":
		return true
	}
	return false
}
