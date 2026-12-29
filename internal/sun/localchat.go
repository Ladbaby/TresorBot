package sun

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"tresorbot/internal/chatinput"
	"tresorbot/internal/directchat"
	"tresorbot/internal/store"
)

// localChat answers chat turns by calling the model directly.
//
// The distinction this worker exists to make: a chat message needs a
// conversation, not a machine. Before it, every message was dispatched to an
// Earth, so a user who chose bot/personal in the dashboard was answered by
// whatever Pi agent that bot happened to pin -- the bot had no say. Now Sun
// behaves like a chat client: it sends the transcript under the bot's alias and
// stores whatever comes back.
//
// Tools and memory are not attached yet. That is deliberate: the first thing
// worth getting right is that the bot the user picked is the bot that answers.
// Turning this on with tools already attached would make a routing change and a
// new capability land at once, and a failure would not say which one broke.
type localChat struct {
	store  *store.Store
	client *directchat.Client
	logf   func(format string, args ...any)

	wake chan struct{}
	done chan struct{}
	stop context.CancelFunc
	once sync.Once

	// mu guards inflight, which bounds how many answers are being produced at
	// once. Tresor may be a single local model; flooding it with every queued
	// turn makes each answer slower without increasing throughput.
	mu       sync.Mutex
	inflight int
}

// localChatConcurrency is how many chat turns Sun will have outstanding. One
// conversation is already serialised by the task queue; this bounds across
// conversations so a burst cannot stampede the model.
const localChatConcurrency = 4

func newLocalChat(s *store.Store, client *directchat.Client, logf func(string, ...any)) *localChat {
	if logf == nil {
		logf = log.Printf
	}
	ctx, stop := context.WithCancel(context.Background())
	l := &localChat{store: s, client: client, logf: logf, wake: make(chan struct{}, 1), done: make(chan struct{}), stop: stop}
	go l.run(ctx)
	return l
}

// Wake nudges the worker after admission.
func (l *localChat) Wake() {
	if l == nil {
		return
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *localChat) Close() {
	if l == nil {
		return
	}
	l.once.Do(l.stop)
	<-l.done
}

func (l *localChat) run(ctx context.Context) {
	defer close(l.done)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		case <-tick.C:
			// A periodic sweep, not a poll for work: a turn admitted while the
			// worker was busy, or one whose Wake was coalesced, would otherwise
			// wait for the next unrelated event.
		}
		l.drain(ctx)
	}
}

// drain claims and answers eligible turns until none remain or the worker is
// saturated.
func (l *localChat) drain(ctx context.Context) {
	if l == nil || l.client == nil {
		return
	}
	bots, err := l.store.ListBots()
	if err != nil {
		return
	}
	for _, bot := range bots {
		if ctx.Err() != nil {
			return
		}
		if !bot.Enabled {
			continue
		}
		for {
			if ctx.Err() != nil {
				return
			}
			l.mu.Lock()
			if l.inflight >= localChatConcurrency {
				l.mu.Unlock()
				return
			}
			l.mu.Unlock()

			tasks, err := l.store.QueuedLocalTasks(bot.ID, 1)
			if err != nil || len(tasks) == 0 {
				break
			}
			task, err := l.store.ClaimLocal(tasks[0].ID)
			if err != nil {
				// Someone else took it, or it is not eligible. Try the next bot
				// rather than spinning on this one.
				break
			}
			l.mu.Lock()
			l.inflight++
			l.mu.Unlock()
			go func(bot store.Bot, task store.Task) {
				defer func() {
					l.mu.Lock()
					l.inflight--
					l.mu.Unlock()
					l.Wake()
				}()
				l.answer(ctx, bot, task)
			}(bot, task)
		}
	}
}

// answer produces one reply and stores it.
func (l *localChat) answer(ctx context.Context, bot store.Bot, task store.Task) {
	messages, err := chatMessages(task.Input)
	if err != nil {
		l.settle(task, "failed", map[string]any{"code": "unreadable_turn", "message": "the message could not be read"})
		return
	}
	reply, err := l.client.Chat(ctx, bot.Alias, messages, conversationKeyForTask(task))
	if err != nil {
		// A model that is down or a bad alias is worth retrying: the transcript is
		// durable, so a retry costs one call and no lost context. Only a cancelled
		// context is final, and that path does not reach here.
		l.logf("chat for %s failed: %v", bot.Alias, err)
		l.settle(task, "failed", map[string]any{"code": "chat_failed", "message": err.Error()})
		return
	}
	// The answer may have taken a while. If /stop landed meanwhile the task is
	// already cancelled, and SettleLocal refuses to overwrite that -- so this is
	// not an error, it is the expected race, and logging it would be noise on
	// every stop.
	result := map[string]any{
		"text":     reply.Text,
		"model":    reply.Model,
		"provider": "Tresor",
	}
	// The model's own reasoning, when it emitted one, is stored with the turn so
	// a client shows the real thinking instead of a placeholder. Absent when the
	// model exposes none.
	if strings.TrimSpace(reply.Reasoning) != "" {
		result["reasoning"] = reply.Reasoning
	}
	l.settle(task, "completed", result)
}

func (l *localChat) settle(task store.Task, state string, result map[string]any) {
	raw, err := json.Marshal(result)
	if err != nil {
		return
	}
	if err = l.store.SettleLocal(task.ID, state, raw); err != nil && !errors.Is(err, store.ErrNotClaimable) {
		l.logf("could not record the answer to %s: %v", task.ID, err)
	}
}

// chatMessages reads the transcript a conversation turn carries.
//
// The chat array is written by intake and is the same shape an Earth receives,
// so this is reading the canonical turn rather than inventing a second format.
func chatMessages(input json.RawMessage) ([]directchat.Message, error) {
	var payload struct {
		Chat struct {
			Messages []chatinput.Message `json:"messages"`
		} `json:"chat"`
	}
	if err := json.Unmarshal(input, &payload); err != nil {
		return nil, err
	}
	if len(payload.Chat.Messages) == 0 {
		return nil, errors.New("the turn has no messages")
	}
	out := make([]directchat.Message, 0, len(payload.Chat.Messages))
	for _, m := range payload.Chat.Messages {
		role := strings.TrimSpace(m.Role)
		if role == "" {
			continue
		}
		out = append(out, directchat.Message{Role: role, Content: m.Content, Images: m.Images})
	}
	if len(out) == 0 {
		return nil, errors.New("the turn has no usable messages")
	}
	return out, nil
}
