// Package channels answers the members of a channel topic.
//
// A channel is a group of bots; a topic is a group chat inside it. When the
// owner posts a message, every member bot answers it in roster order. The
// answers go through the same task pipeline as an ordinary chat turn
// (store.AdmitTask with a chat transcript), so a bot is answered by Sun's local
// chat worker or by an Earth exactly as it would be in a one-to-one chat -- the
// channel only decides who is asked and what they are shown.
//
// The transcript is shared: each bot reads the whole topic, owner and other
// bots alike, each line tagged with its author. That is what makes the second
// bot able to react to the first bot's answer in the same round.
package channels

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"tresorbot/internal/chatinput"
	"tresorbot/internal/store"
)

// maxRoundDuration bounds one round. A member's turn can take minutes
// (delegation, a real task on an Earth), so this is deliberately generous; it
// exists only so a wedged task cannot hold the room forever.
const maxRoundDuration = 30 * time.Minute

// roundPollInterval is how often a running member task is polled. The round
// runner waits synchronously for each member so the next one sees its answer.
const roundPollInterval = 150 * time.Millisecond

// transcriptLimits keeps a rebuilt prompt inside chatinput's caps. The values
// mirror chatinput's own bounds; a transcript that violates one is refused at
// admission, which would fail an answer for a reason the owner cannot see.
const (
	maxTranscriptMessages = 80
	maxTranscriptText     = 28 * 1024
	maxTranscriptTotal    = 200 * 1024
)

// Options configures the round worker.
type Options struct {
	Store *store.Store
	// Wake nudges whatever answers chat turns (the dispatcher and Sun's local
	// chat worker). Without it the runner still works, one sweep per tick.
	Wake func()
	Logf func(format string, args ...any)
}

// Service runs channel rounds. It is safe to call from request handlers.
type Service struct {
	store *store.Store
	wake  func()
	logf  func(format string, args ...any)

	mu     sync.Mutex
	closed bool
	ctx    context.Context
	stop   context.CancelFunc
	chWake chan struct{}
	done   chan struct{}
	once   sync.Once

	// wg tracks the round goroutines so Close waits for an in-flight member
	// before the store is closed under it.
	wg sync.WaitGroup
}

// Open starts the round worker. Rounds left in flight by a previous process are
// failed first, so nobody is asked twice and the room is told what happened.
func Open(o Options) (*Service, error) {
	if o.Store == nil {
		return nil, errors.New("channels need a store")
	}
	if err := o.Store.InitChannelSchema(); err != nil {
		return nil, err
	}
	if err := o.Store.FailStaleRounds(); err != nil {
		return nil, err
	}
	logf := o.Logf
	if logf == nil {
		logf = log.Printf
	}
	ctx, stop := context.WithCancel(context.Background())
	s := &Service{store: o.Store, wake: o.Wake, logf: logf, ctx: ctx, stop: stop, chWake: make(chan struct{}, 1), done: make(chan struct{})}
	go s.run()
	return s, nil
}

// Close stops the worker and waits for an in-flight member to finish. A round
// interrupted this way stays incomplete in the database and is failed by the
// next Open, with a note in the room.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.once.Do(s.stop)
	<-s.done
	// Rounds already claimed get a chance to settle; the deadline keeps a
	// wedged model from holding shutdown forever.
	settled := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(settled)
	}()
	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		s.logf("channels: gave up waiting for in-flight rounds to stop")
	}
}

// Wake nudges the worker after a round is enqueued.
func (s *Service) Wake() {
	if s == nil {
		return
	}
	select {
	case s.chWake <- struct{}{}:
	default:
	}
}

// roundLivenessWindow is how long a round may go without any sign of progress
// before the watchdog settles it. It is deliberately wider than
// maxRoundDuration: a live round stamps updated_at only when it claims or
// advances a member, so one slow member can leave it untouched for the whole
// per-member deadline, and a tighter window would kill rounds that are fine.
const roundLivenessWindow = 40 * time.Minute

// watchdogInterval is how often the liveness sweep runs.
const watchdogInterval = 30 * time.Second

func (s *Service) run() {
	defer close(s.done)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	// The sweep runs on its own clock: a round wedged by a process that died
	// would otherwise keep its topic reporting "still answering" until the next
	// restart, and every client would spin forever.
	watch := time.NewTicker(watchdogInterval)
	defer watch.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.chWake:
		case <-tick.C:
		case <-watch.C:
			if err := s.store.FailStaleRoundsOlderThan(roundLivenessWindow); err != nil {
				s.logf("channels: stale round sweep failed: %v", err)
			}
			continue
		}
		s.drain()
	}
}

// drain claims and runs one round at a time. Rounds are sequential on purpose:
// the next round for a topic must not overtake the previous one, and a member's
// answer in a later round has to see the earlier round's answers.
func (s *Service) drain() {
	// A round can be lost between the read and the claim — another worker took
	// it, or it settled — so a few retries are expected. A persistent claim
	// failure is not: spinning here would keep this goroutine away from the
	// ticker forever, and no round would ever be claimed again.
	const maxClaimLosses = 5
	claimLosses := 0
	for {
		if s.ctx.Err() != nil {
			return
		}
		round, err := s.store.NextQueuedRound()
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				s.logf("channels: no round to read: %v", err)
			}
			return
		}
		claimed, err := s.store.ClaimRound(round.ID)
		if err != nil {
			claimLosses++
			if claimLosses >= maxClaimLosses {
				s.logf("channels: gave up claiming rounds after %d losses: %v", claimLosses, err)
				return
			}
			// Someone else took it, or it settled: try the next one.
			continue
		}
		claimLosses = 0
		// Each round runs in its own goroutine so a slow answer in one topic
		// does not hold up the others. Within a topic only one round is ever
		// claimable at a time (NextQueuedRound skips a topic with a running
		// round), which is what keeps the answers in order.
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.runRound(claimed)
		}()
	}
}

// runRound asks every remaining member of the roster for an answer, in order.
func (s *Service) runRound(round store.ChannelRound) {
	topic, err := s.topicFor(round.TopicID)
	if err != nil {
		s.logf("channels: round %s has no topic: %v", round.ID, err)
		_ = s.store.FinishRound(round.ID, "failed")
		return
	}
	channel, err := s.store.GetChannel(topic.ChannelID)
	if err != nil {
		s.logf("channels: round %s has no channel: %v", round.ID, err)
		_ = s.store.FinishRound(round.ID, "failed")
		return
	}
	members := channel.MemberIDs
	if round.MemberIndex >= len(members) {
		_ = s.store.FinishRound(round.ID, "completed")
		return
	}
	// Names are resolved once so a system prompt and a browse line can name the
	// other bots without a lookup per message.
	names := map[string]string{}
	for _, id := range members {
		bot, err := s.store.GetBot(id)
		if err != nil {
			continue
		}
		names[id] = displayName(bot)
	}
	// An @mention narrows the round to the named members; with none, everyone
	// answers. A target that is no longer on the roster is ignored rather than
	// blocking the round: the roster can change between the message and the
	// turn, and the room still owes an answer to whoever was actually asked.
	targets := map[string]bool{}
	for _, id := range round.Targets {
		targets[id] = true
	}
	for i := round.MemberIndex; i < len(members); i++ {
		if s.ctx.Err() != nil {
			// Shutting down mid-round. Leaving the row running would make every
			// client of this topic report "still answering" until the next start,
			// so settle it here and tell the room what happened.
			s.abandonRound(round, topic, "This round was interrupted before every member had answered.")
			return
		}
		if len(targets) > 0 && !targets[members[i]] {
			_ = s.store.SetRoundMemberIndex(round.ID, i+1)
			continue
		}
		bot, err := s.store.GetBot(members[i])
		if err != nil || !bot.Enabled || strings.TrimSpace(bot.Alias) == "" {
			// A disabled or deleted member is simply not asked. The room must not
			// spend a task on a bot that cannot answer, and the roster may keep a
			// paused bot while the owner sorts it out.
			_ = s.store.SetRoundMemberIndex(round.ID, i+1)
			continue
		}
		if bot.IsWorker() {
			// The built-in Worker only runs tasks other bots delegate to it; it is
			// not a room member and has no way to answer a chat turn. A roster that
			// still names one must not spend a member's whole deadline waiting for
			// an answer that will never come.
			_ = s.store.SetRoundMemberIndex(round.ID, i+1)
			continue
		}
		s.answer(round, channel, topic, bot, names)
		if err := s.store.SetRoundMemberIndex(round.ID, i+1); err != nil {
			s.logf("channels: could not advance round %s: %v", round.ID, err)
		}
	}
	if err := s.store.FinishRound(round.ID, "completed"); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.logf("channels: could not finish round %s: %v", round.ID, err)
	}
}

// abandonRound settles a round this process will not finish and leaves a note
// in the room, so nobody is left waiting on an answer that is not coming.
func (s *Service) abandonRound(round store.ChannelRound, topic store.ChannelTopic, note string) {
	if err := s.store.FinishRound(round.ID, "failed"); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.logf("channels: could not settle round %s: %v", round.ID, err)
	}
	if _, err := s.store.AppendChannelMessage(store.ChannelMessage{
		TopicID: topic.ID, AuthorKind: "note", AuthorName: "Sun",
		Content: note, RoundID: round.ID,
	}); err != nil {
		s.logf("channels: could not note the interrupted round in %s: %v", topic.ID, err)
	}
}

// answer asks one bot and records what it said.
func (s *Service) answer(round store.ChannelRound, channel store.Channel, topic store.ChannelTopic, bot store.Bot, names map[string]string) {
	history, err := s.history(topic.ID)
	if err != nil {
		s.logf("channels: could not read topic %s: %v", topic.ID, err)
		s.recordReply(topic.ID, round.ID, bot, "", "this bot's turn could not be prepared: "+err.Error())
		return
	}
	messages := buildTranscript(bot, channel, topic, names, history)
	chat, err := json.Marshal(chatinput.Input{Model: bot.Alias, Messages: messages})
	if err != nil {
		s.recordReply(topic.ID, round.ID, bot, "", "this bot's turn could not be prepared: "+err.Error())
		return
	}
	body, err := json.Marshal(map[string]json.RawMessage{"chat": chat})
	if err != nil {
		s.recordReply(topic.ID, round.ID, bot, "", "this bot's turn could not be prepared: "+err.Error())
		return
	}
	// AdmitRoomTask, not AdmitTask or AdmitConversationTask: a topic is a shared
	// room, so there is no per-bot transcript to validate a prefix against, and
	// the turn is not a turn of any one owner-and-bot conversation. Admitting it
	// as an ordinary task made it indistinguishable from a direct chat turn, and
	// a client that rebuilds transcripts from the task list imported every group
	// answer as a private conversation with the bot that wrote it.
	//
	// The task still gets the bot's snapshot (instructions, adapter, runner),
	// which an Earth uses, and Sun's local chat worker answers it exactly as it
	// answers any other chat turn.
	task, _, err := s.store.AdmitRoomTask(bot.ID, channelRoom(channel.ID, topic.ID), round.ID+":"+bot.ID, body)
	if err != nil {
		s.recordReply(topic.ID, round.ID, bot, "", "could not start this bot's turn: "+err.Error())
		return
	}
	if s.wake != nil {
		s.wake()
	}
	state, text, failure := s.wait(task.ID)
	if state == "completed" {
		s.recordReply(topic.ID, round.ID, bot, text, "")
		return
	}
	s.recordReply(topic.ID, round.ID, bot, "", failure)
}

// wait polls a member's task until it settles.
func (s *Service) wait(taskID string) (state, text, failure string) {
	deadline := time.Now().Add(maxRoundDuration)
	ticker := time.NewTicker(roundPollInterval)
	defer ticker.Stop()
	failed := false
	for {
		t, err := s.store.GetTask(taskID)
		if err != nil {
			if !failed {
				failed = true
				s.logf("channels: lost task %s: %v", taskID, err)
			}
			return "failed", "", "the answer could not be read"
		}
		switch t.State {
		case "completed":
			var result struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(t.Result, &result) != nil || strings.TrimSpace(result.Text) == "" {
				return "failed", "", "the bot returned an empty answer"
			}
			return "completed", result.Text, ""
		case "failed", "cancelled", "needs_attention":
			return t.State, "", failureMessage(t.State, t.Result)
		}
		if time.Now().After(deadline) {
			return "failed", "", "the bot took too long to answer"
		}
		select {
		case <-s.ctx.Done():
			return "failed", "", "stopped before this bot answered"
		case <-ticker.C:
		}
	}
}

// failureMessage reads what went wrong out of a settled task's result.
func failureMessage(state string, result json.RawMessage) string {
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(result, &payload) == nil {
		if strings.TrimSpace(payload.Message) != "" {
			return payload.Message
		}
		if strings.TrimSpace(payload.Error) != "" {
			return payload.Error
		}
		if strings.TrimSpace(payload.Code) != "" {
			return payload.Code
		}
	}
	switch state {
	case "cancelled":
		return "the answer was cancelled"
	case "needs_attention":
		return "the task needs attention before it can answer"
	default:
		return "the bot could not answer"
	}
}

func (s *Service) recordReply(topicID, roundID string, bot store.Bot, text, failure string) {
	msg := store.ChannelMessage{
		TopicID: topicID, AuthorKind: "bot", AuthorBotID: bot.ID, AuthorName: displayName(bot),
		Content: text, Error: failure, RoundID: roundID,
	}
	if strings.TrimSpace(text) == "" {
		// The transcript requires content; an error bubble still needs a body to
		// show, and the client renders the error text in place of it.
		msg.Content = failure
		if msg.Content == "" {
			msg.Content = "no answer"
		}
	}
	if _, err := s.store.AppendChannelMessage(msg); err != nil {
		s.logf("channels: could not record a reply in %s: %v", topicID, err)
	}
}

// topicFor resolves the topic a round belongs to. ChannelTopic carries the
// channel id, so a round whose topic was deleted is reported rather than run.
func (s *Service) topicFor(topicID string) (store.ChannelTopic, error) {
	if topicID == "" {
		return store.ChannelTopic{}, errors.New("round has no topic")
	}
	return s.store.TopicByID(topicID)
}

// history reads the shared transcript a bot is shown.
func (s *Service) history(topicID string) ([]store.ChannelMessage, error) {
	all, err := s.store.ListChannelMessages(topicID, 0, 500)
	if err != nil {
		return nil, err
	}
	return all, nil
}

// channelRoom names the room a topic's turns belong to, in the same shape the
// store's room column and idempotency scope use. One place spells it so the
// migration's backfill, the admission guard and the listing cannot drift.
func channelRoom(channelID, topicID string) string {
	return store.RoomScopePrefix + channelID + ":" + topicID
}

func displayName(bot store.Bot) string {
	if strings.TrimSpace(bot.Name) != "" {
		return bot.Name
	}
	return bot.Alias
}

// buildTranscript turns the shared room transcript into one bot's prompt.
//
// Every message is attributed: the bot's own are its assistant turns, everyone
// else's (the owner and the other bots) are user turns prefixed with who said
// it. The newest messages are kept and the oldest dropped when the transcript
// is longer than chatinput allows, so the bot always sees the message it is
// supposed to answer.
func buildTranscript(bot store.Bot, channel store.Channel, topic store.ChannelTopic, names map[string]string, history []store.ChannelMessage) []chatinput.Message {
	others := []string{}
	for _, id := range channel.MemberIDs {
		if id == bot.ID {
			continue
		}
		if name := strings.TrimSpace(names[id]); name != "" {
			others = append(others, name)
		}
	}
	var system strings.Builder
	system.WriteString("You are ")
	system.WriteString(displayName(bot))
	system.WriteString(", a member of the group chat channel \"")
	system.WriteString(channel.Name)
	system.WriteString("\" in the topic \"")
	system.WriteString(topic.Title)
	system.WriteString("\".")
	if len(others) > 0 {
		system.WriteString(" Other members: ")
		system.WriteString(strings.Join(others, ", "))
		system.WriteString(".")
	}
	system.WriteString(" The messages below are shared with the whole group, each line prefixed with its author's name. Reply as yourself, to the group, without prefixing your name.")

	out := []chatinput.Message{{Role: "system", Content: truncateText(system.String(), maxTranscriptText)}}
	total := len(out[0].Content)
	// Walk newest first so the most recent messages are the ones kept.
	batch := make([]chatinput.Message, 0, len(history))
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		text := strings.TrimSpace(m.Content)
		if text == "" {
			continue
		}
		own := m.AuthorKind == "bot" && m.AuthorBotID == bot.ID
		var msg chatinput.Message
		if own {
			msg = chatinput.Message{Role: "assistant", Content: truncateText(text, maxTranscriptText)}
		} else {
			author := strings.TrimSpace(m.AuthorName)
			if author == "" {
				switch m.AuthorKind {
				case "owner":
					author = "Owner"
				case "bot":
					author = "Bot"
				default:
					author = "Sun"
				}
			}
			msg = chatinput.Message{Role: "user", Content: truncateText("["+author+"]: "+text, maxTranscriptText)}
		}
		if len(batch) >= maxTranscriptMessages-2 {
			break
		}
		if total+len(msg.Content) > maxTranscriptTotal {
			break
		}
		total += len(msg.Content)
		batch = append(batch, msg)
	}
	// A prompt that ends on an assistant turn would ask the model to continue
	// its own sentence instead of answering. If the newest kept message is this
	// bot's own (a retry, or a roster change mid-round), a short user nudge puts
	// the question last.
	if len(batch) > 0 {
		for i, j := 0, len(batch)-1; i < j; i, j = i+1, j-1 {
			batch[i], batch[j] = batch[j], batch[i]
		}
	}
	if len(batch) == 0 || batch[len(batch)-1].Role != "user" {
		batch = append(batch, chatinput.Message{Role: "user", Content: "Please answer the conversation above."})
	}
	return append(out, batch...)
}

func truncateText(text string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}
	const ellipsis = "…"
	if limit <= len(ellipsis) {
		return text[:limit]
	}
	cut := limit - len(ellipsis)
	// Do not split a UTF-8 rune: back up to the previous rune boundary.
	for cut > 0 && (text[cut]&0xC0) == 0x80 {
		cut--
	}
	return text[:cut] + ellipsis
}
