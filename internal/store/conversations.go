package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"tresorbot/internal/chatinput"
)

const maxConversationSessionID = 256

// NormalizeConversationKey turns a client's conversation identity into a key Sun
// can store and compare.
//
// A conversation key is only ever used to tell two conversations apart and to
// look up a runtime pin; the identity itself never needs to be read back. The
// client's identity can be arbitrarily long (Tresor's fallback is the JSON of
// the opening message, which passes 256 bytes after a sentence or two of
// Chinese) and can contain anything the client sent, so it is hashed rather than
// stored raw. That also stops a user's own words landing in keys and headers.
//
// The transformation is idempotent: a 64-character lowercase hex value is
// treated as an already normalised key and returned unchanged. Sun echoes its
// normalised key back through Tresor, which hands it back on tool calls, and
// hashing that again would produce a different key and silently lose the pin.
func NormalizeConversationKey(raw string) string {
	key := strings.TrimSpace(raw)
	if key == "" {
		return ""
	}
	if isConversationKeyHash(key) {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func isConversationKeyHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ConversationRef names the conversation a (bot, scope, session) resolves to.
//
// Empty means the session has no conversation yet, which is not an error: it is
// the first turn.
type ConversationRef struct {
	ConversationID string
	TaskID         string
	State          string
}

// ConversationBySession finds the conversation a session continues.
//
// The caller needs the previous task's state as well as its id: a conversation
// whose last turn has not settled cannot be extended, because
// AdmitConversationTask requires the complete transcript plus one new turn.
func (s *Store) ConversationBySession(botID, scope, sessionID string) (ConversationRef, error) {
	sessionID = NormalizeConversationKey(sessionID)
	var ref ConversationRef
	var taskID sql.NullString
	err := s.db.QueryRow(`SELECT id, COALESCE(task_id,'') FROM conversations WHERE bot_id=? AND scope=? AND session_id=?`, botID, scope, sessionID).Scan(&ref.ConversationID, &taskID)
	if err == sql.ErrNoRows {
		return ConversationRef{}, nil
	}
	if err != nil {
		return ConversationRef{}, err
	}
	ref.TaskID = taskID.String
	if ref.TaskID == "" {
		return ref, nil
	}
	task, err := s.GetTask(ref.TaskID)
	if err != nil {
		return ConversationRef{}, err
	}
	ref.State = task.State
	return ref, nil
}

// ResetConversation ends a session's conversation so the next turn starts a new
// one. The rows are kept: the old transcript is still evidence of what happened,
// and deleting it would make a /new indistinguishable from data loss.
func (s *Store) ResetConversation(botID, scope, sessionID string) error {
	sessionID = NormalizeConversationKey(sessionID)
	_, err := s.db.Exec(`UPDATE conversations SET session_id = session_id || ':closed:' || id WHERE bot_id=? AND scope=? AND session_id=?`, botID, scope, sessionID)
	return err
}

// ConversationTombstone marks a conversation the owner deleted.
//
// It works like deleting a branch in git: Position is the task-queue position
// at the moment of deletion. Every task at or before that position belongs to
// the deleted branch and stays gone; a task admitted later (position above the
// fence) is a new commit and revives the conversation. Comparing positions
// rather than wall-clock times keeps two devices with skewed clocks in
// agreement, because task admission is already a single total order.
//
// A conversation has two identities a client may sync by: the conversation id
// in the task payload and the hashed session id the client chatted under. Both
// are reported so either grouping matches.
type ConversationTombstone struct {
	Key       string `json:"key"`
	Session   string `json:"session_id,omitempty"`
	Position  int64  `json:"position"`
	DeletedAt string `json:"deleted_at,omitempty"`
}

// conversationKeyFor resolves a client-supplied key to the conversation row.
//
// A client names a conversation two ways: by the conversation id the task
// payload carries (how a synced conversation is listed), or by the hashed
// session id it chatted under (how a conversation that only exists locally is
// named). Either resolves to the row, whose id is the identity a sync groups
// tasks by, so the tombstone is stored under that id and every device's sync
// recognises it.
func (s *Store) conversationKeyFor(raw string) (key, session string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	var id, sessionID string
	err := s.db.QueryRow(`SELECT id, session_id FROM conversations WHERE id=? LIMIT 1`, trimmed).Scan(&id, &sessionID)
	if err == sql.ErrNoRows {
		err = s.db.QueryRow(`SELECT id, session_id FROM conversations WHERE session_id=? ORDER BY rowid DESC LIMIT 1`, NormalizeConversationKey(trimmed)).Scan(&id, &sessionID)
	}
	if err != nil {
		return NormalizeConversationKey(trimmed), ""
	}
	return id, sessionID
}

// DeleteConversation records that the owner deleted a conversation from their
// client.
//
// Sun has no owner-facing transcript store: a conversation is rebuilt from the
// tasks that carried it, so a deletion has to leave a durable mark or the next
// sync (on this device or another) would re-import the deleted messages. The
// mark records the admission position at the moment of deletion, so the
// transcript is not brought back by the next sync of the very same tasks.
//
// Deleting something that is already gone is a no-op rather than an error, so
// two devices deleting the same conversation can race without either failing.
func (s *Store) DeleteConversation(rawKey string) error {
	_, err := s.DeleteConversationKey(rawKey)
	return err
}

// DeleteConversationKey records the deletion and reports the identity Sun
// stored it under, which is the conversation id a sync groups tasks by.
func (s *Store) DeleteConversationKey(rawKey string) (string, error) {
	key, _ := s.conversationKeyFor(rawKey)
	if key == "" || len(key) > maxConversationSessionID {
		return "", ErrInvalid
	}
	var position int64
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(position),0) FROM task_order`).Scan(&position); err != nil {
		return "", err
	}
	if _, err := s.db.Exec(`INSERT INTO deleted_conversations(conversation_key,position) VALUES(?,?) ON CONFLICT(conversation_key) DO UPDATE SET deleted_at=CURRENT_TIMESTAMP, position=MAX(deleted_conversations.position,excluded.position)`, key, position); err != nil {
		return "", err
	}
	return key, nil
}

// ConversationTombstones lists the conversations the owner deleted, newest
// first. A sync uses the fence to subtract exactly the deleted history from
// the task list it imports.
func (s *Store) ConversationTombstones() ([]ConversationTombstone, error) {
	rows, err := s.db.Query(`SELECT d.conversation_key, COALESCE(c.session_id,''), d.position, d.deleted_at FROM deleted_conversations d LEFT JOIN conversations c ON c.id=d.conversation_key ORDER BY d.deleted_at DESC, d.conversation_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ConversationTombstone{}
	for rows.Next() {
		var t ConversationTombstone
		if err = rows.Scan(&t.Key, &t.Session, &t.Position, &t.DeletedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeletedConversations lists the keys of the deleted conversations, newest
// first.
func (s *Store) DeletedConversations() ([]string, error) {
	tombstones, err := s.ConversationTombstones()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(tombstones))
	for _, t := range tombstones {
		out = append(out, t.Key)
	}
	return out, nil
}

// CancelActiveTurn cancels the task a conversation is currently waiting on.
//
// Returns the cancelled task id, or "" when nothing was running. "Nothing to
// stop" is not an error: a user pressing /stop twice, or after the answer has
// already arrived, should be told so rather than shown a failure.
func (s *Store) CancelActiveTurn(conversationID string) (string, error) {
	var taskID string
	err := s.db.QueryRow(`SELECT COALESCE(task_id,'') FROM conversations WHERE id=?`, conversationID).Scan(&taskID)
	if err == sql.ErrNoRows || (err == nil && taskID == "") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	task, err := s.GetTask(taskID)
	if err != nil {
		return "", err
	}
	switch task.State {
	case "completed", "failed", "cancelled":
		// Already settled; nothing to stop.
		return "", nil
	}
	// A turn Sun is answering itself has no runner to tell. CancelTask exists to
	// send a remote machine a stop request and leave the task in "cancelling"
	// until that machine reports back; for a local turn nothing would ever
	// report, so the task would sit in cancelling forever and every later
	// message in the conversation would be refused as an unsettled turn. Stop it
	// outright instead.
	if task.AssignmentID == "" {
		if err := s.stopLocalTask(taskID); err != nil {
			return "", err
		}
		return taskID, nil
	}
	if err := s.CancelTask(taskID); err != nil {
		return "", err
	}
	return taskID, nil
}

// stopLocalTask ends a turn Sun is running itself.
//
// It is deliberately allowed to move straight to cancelled, skipping the
// cancelling state, because there is no remote side that could acknowledge the
// request. The result records why, so the delivery pump can tell the person the
// answer was stopped rather than leaving them waiting for one.
func (s *Store) stopLocalTask(taskID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t, err := getTask(tx, taskID)
	if err != nil {
		return err
	}
	if terminal(t.State) {
		return nil
	}
	result := []byte(`{"code":"stopped","message":"Stopped at the owner's request."}`)
	if _, err = tx.Exec(`UPDATE tasks SET state='cancelled',cancel_requested=1,result=?,updated_at=CURRENT_TIMESTAMP WHERE id=? AND state NOT IN('completed','failed','cancelled')`, result, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

// ConversationMessages replays a conversation's settled transcript.
//
// The transcript is not stored as its own list: each task carries the full input
// it was admitted with, and the settled result is the assistant's reply. Reading
// the newest task's input therefore yields every earlier turn, and appending that
// task's result completes it. This keeps one source of truth instead of a second
// copy that could drift from the tasks themselves.
func (s *Store) ConversationMessages(conversationID string) ([]chatinput.Message, error) {
	var input, result []byte
	err := s.db.QueryRow(`SELECT t.input, COALESCE(t.result,'') FROM conversations c JOIN tasks t ON t.id=c.task_id WHERE c.id=?`, conversationID).Scan(&input, &result)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var payload struct {
		Chat chatinput.Input `json:"chat"`
	}
	if json.Unmarshal(input, &payload) != nil {
		return nil, ErrInvalid
	}
	messages := append([]chatinput.Message(nil), payload.Chat.Messages...)
	var settled struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(result, &settled) == nil && settled.Text != "" {
		messages = append(messages, chatinput.Message{Role: "assistant", Content: settled.Text})
	}
	return messages, nil
}

// AdmitConversationTask preserves a structured, bot-and-binding-scoped transcript.
// Continuations must supply the full completed transcript plus one new user turn.
func (s *Store) AdmitConversationTask(botID, scope, key, sessionID string, input []byte) (Task, bool, error) {
	sessionID = NormalizeConversationKey(sessionID)
	if botID == "" || scope == "" || len(scope) > 256 || len(key) > 256 || len(sessionID) > maxConversationSessionID || !utf8.ValidString(sessionID) || strings.TrimSpace(sessionID) != sessionID || strings.ContainsAny(sessionID, "\r\n\x00") {
		return Task{}, false, ErrInvalid
	}
	canonical, err := canonicalJSON(input)
	if err != nil {
		return Task{}, false, err
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(canonical, &payload) != nil || payload == nil {
		return Task{}, false, ErrInvalid
	}
	// Generated authority is never accepted from callers or included in request hashes.
	delete(payload, "session_id")
	delete(payload, "conversation_id")
	canonical, _ = json.Marshal(payload)
	hashInput, _ := json.Marshal(struct {
		Input   json.RawMessage
		Session string
	}{canonical, sessionID})
	hash := requestHash(botID, hashInput)
	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, false, err
	}
	defer tx.Rollback()
	if key != "" {
		var oldHash, id string
		err = tx.QueryRow(`SELECT hash,task_id FROM request_keys WHERE scope=? AND key=?`, scope, key).Scan(&oldHash, &id)
		if err == nil {
			if oldHash != hash {
				return Task{}, false, ErrConflict
			}
			t, e := getTask(tx, id)
			return t, false, e
		}
		if err != sql.ErrNoRows {
			return Task{}, false, err
		}
	}
	bot, err := scanBot(tx.QueryRow(`SELECT `+botColumns+` FROM bots WHERE id=? AND deleted=0`, botID))
	if err != nil {
		return Task{}, false, err
	}
	if !bot.Enabled {
		return Task{}, false, ErrDisabled
	}
	chat, err := chatinput.Parse(payload["chat"], bot.Alias)
	if err != nil {
		return Task{}, false, ErrInvalid
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	// A conversation may have elected a runtime for itself. Resolving that here
	// means one place applies it, so the snapshot the Earth reads, the
	// target_runner_id the dispatcher honours, and the instructions the agent is
	// given all agree without any caller knowing the pin exists.
	admitted, target, err := s.pinnedBot(tx, bot, sessionID)
	if err != nil {
		return Task{}, false, err
	}
	var conversationID, previousTask string
	var previousInput []byte
	err = tx.QueryRow(`SELECT id,last_input,COALESCE(task_id,'') FROM conversations WHERE bot_id=? AND scope=? AND session_id=?`, botID, scope, sessionID).Scan(&conversationID, &previousInput, &previousTask)
	if err == nil {
		previous, err := getTask(tx, previousTask)
		if err != nil {
			return Task{}, false, err
		}
		// A turn is only in the way while it can still produce an answer. A
		// cancelled turn cannot: nothing will ever append to the transcript for it,
		// so treating it as busy rejected every later message in the conversation
		// for good. CancelRequested is not consulted separately for that reason --
		// a cancelled task is terminal, and a turn that was asked to stop but is
		// still running is caught by the state check.
		if previous.State != "completed" && previous.State != "cancelled" && previous.State != "failed" {
			// Still running: the caller should retry rather than drop the message.
			return Task{}, false, ErrConversationBusy
		}
		if previous.CancelRequested && previous.State == "completed" {
			// The owner stopped it, but the model answered anyway before the stop
			// arrived. The answer is in the transcript, so the next turn can build
			// on it; there is nothing to wait for.
			previous.CancelRequested = false
		}
		// A changed bot must not silently reuse another execution context. The
		// comparison is against the admitted view, not the bare row: a pinned
		// conversation's adapter, runner and instructions all come from the pin,
		// so comparing the row instead would reject every second turn of it.
		if !sameExecutionContext(previous.Snapshot, admitted) {
			return Task{}, false, ErrConflict
		}
		var old struct {
			Chat chatinput.Input `json:"chat"`
		}
		if json.Unmarshal(previousInput, &old) != nil {
			return Task{}, false, ErrConflict
		}
		// Only a completed turn contributed an assistant message. A cancelled or
		// failed one produced nothing to replay, so appending an empty assistant
		// turn would make the transcript permanently unreadable: every later
		// message would fail the prefix check and the conversation could never
		// continue. The user's own text is still in old.Chat.Messages, which is
		// what keeps their earlier words in context.
		var result struct {
			Text string `json:"text"`
		}
		answered := previous.State == "completed" && json.Unmarshal(previous.Result, &result) == nil && result.Text != ""
		// The transcript the client sends is not the authority on what the
		// conversation contains: the stored turn is. A client cannot be counted
		// on to carry an answer it may never have received (a phone whose socket
		// dropped mid-turn, an app that failed before rendering it) and it
		// rewrites its own system prompt whenever it likes (Cherry Studio adds
		// "## Answer Retry" to it). Comparing what the person asked instead of
		// every byte lets the stored answer be restored into the history rather
		// than refusing the next message for good.
		var storedDialogue, incomingDialogue, incomingSystem []chatinput.Message
		for _, m := range old.Chat.Messages {
			if m.Role != "system" && m.Role != "developer" {
				storedDialogue = append(storedDialogue, m)
			}
		}
		for _, m := range chat.Messages {
			if m.Role == "system" || m.Role == "developer" {
				incomingSystem = append(incomingSystem, m)
				continue
			}
			incomingDialogue = append(incomingDialogue, m)
		}
		storedUsers, incomingUsers := userTurns(storedDialogue), userTurns(incomingDialogue)
		// The identical request again, already answered: hand back the admitted
		// task so a client whose connection dropped can replay the answer it
		// already has instead of the work being done twice. Re-running a turn
		// whose effects are already out in the world is the one thing this must
		// not do, and the transcript alone cannot tell a lost answer from a
		// deliberate repeat.
		if answered && reflect.DeepEqual(chat.Messages, old.Chat.Messages) {
			t, e := getTask(tx, previous.ID)
			return t, false, e
		}
		// Everything else is either the next turn or the same question asked
		// again. The next turn is the ordinary case: the stored dialogue, its
		// answer restored when the client's copy lacks it, plus the new user
		// message.
		var transcript []chatinput.Message
		switch {
		case reflect.DeepEqual(incomingUsers, storedUsers):
			// The same questions, asked again: a retry of a turn that produced
			// nothing, or a regenerate whose prompt changed. The turn is admitted
			// over the stored dialogue, whose last message is the question, so the
			// model sees one continuous conversation.
			transcript = storedDialogue
		case len(incomingUsers) == len(storedUsers)+1 &&
			reflect.DeepEqual(incomingUsers[:len(storedUsers)], storedUsers) &&
			incomingDialogue[len(incomingDialogue)-1].Role == "user":
			transcript = append([]chatinput.Message(nil), storedDialogue...)
			if answered {
				transcript = append(transcript, chatinput.Message{Role: "assistant", Content: result.Text})
			}
			transcript = append(transcript, incomingDialogue[len(incomingDialogue)-1])
		default:
			return Task{}, false, ErrConflict
		}
		if len(transcript) == 0 || transcript[len(transcript)-1].Role != "user" {
			return Task{}, false, ErrInvalid
		}
		rebuilt := append(append([]chatinput.Message(nil), incomingSystem...), transcript...)
		chatJSON, err := json.Marshal(chatinput.Input{Model: chat.Model, Messages: rebuilt, Stream: chat.Stream})
		if err != nil {
			return Task{}, false, err
		}
		payload["chat"] = chatJSON
	} else if err == sql.ErrNoRows {
		conversationID = uuid.NewString()
		if _, err = tx.Exec(`INSERT INTO conversations(id,bot_id,scope,session_id,last_input,task_id) VALUES(?,?,?,?,?,NULL)`, conversationID, botID, scope, sessionID, canonical); err != nil {
			return Task{}, false, err
		}
	} else {
		return Task{}, false, err
	}
	payload["session_id"], _ = json.Marshal(sessionID)
	payload["conversation_id"], _ = json.Marshal(conversationID)
	canonical, _ = json.Marshal(payload)
	if !validJSON(canonical) {
		return Task{}, false, ErrInvalid
	}
	// A conversation may have elected a runtime for itself. The pin is applied
	// here, at the one place every turn is admitted, so it reaches the snapshot
	// the Earth reads and the target_runner_id the dispatcher honours without
	// any caller having to know it exists.
	task := Task{ID: uuid.NewString(), BotID: botID, State: "queued", Input: canonical, Snapshot: snapshot(admitted), TargetRunnerID: target}
	if _, err = tx.Exec(`INSERT INTO tasks(id,bot_id,input,snapshot,state,target_runner_id) VALUES(?,?,?,?,?,NULLIF(?,''))`, task.ID, task.BotID, task.Input, task.Snapshot, task.State, task.TargetRunnerID); err != nil {
		return Task{}, false, err
	}
	if _, err = tx.Exec(`UPDATE conversations SET last_input=?,task_id=? WHERE id=?`, canonical, task.ID, conversationID); err != nil {
		return Task{}, false, err
	}
	if key != "" {
		if _, err = tx.Exec(`INSERT INTO request_keys VALUES(?,?,?,?)`, scope, key, hash, task.ID); err != nil {
			return Task{}, false, err
		}
	}
	task, err = getTask(tx, task.ID)
	if err != nil {
		return Task{}, false, err
	}
	return task, true, tx.Commit()
}

func requestHash(botID string, canonical []byte) string {
	sum := sha256.Sum256(append(append([]byte(botID), 0), canonical...))
	return hex.EncodeToString(sum[:])
}

// RecordConversationTurn appends a finished chat turn to the record.
//
// Sun's own turns are admitted before they run and settled afterwards, because
// the queue is what gives them an execution. A turn the client already had
// answered elsewhere (a direct-chat reply that reached it without passing
// through Sun) has no execution to settle: it is history the moment it arrives.
// Insisting on AdmitConversationTask here would be wrong twice over -- its
// idempotency key refuses the same words twice (a retry, a regeneration, a
// truncated branch re-sent), and a queued turn would wait for a worker that is
// never going to pick it up.
//
// So the row is written already completed, straight into the task that a chat
// listing reads, along with the conversation pointer that makes it the newest
// turn of that conversation. It never takes the active slot (a completed task
// is not in the one_bot_slot predicate), never dispatches, and never writes
// task_events: there was no runner and no assignment.
func (s *Store) RecordConversationTurn(botID, key string, input, result []byte) (Task, error) {
	if botID == "" || strings.TrimSpace(key) == "" || len(key) > maxConversationSessionID || !utf8.ValidString(key) || strings.TrimSpace(key) != key || strings.ContainsAny(key, "\r\n\x00") {
		return Task{}, ErrInvalid
	}
	canonical, err := canonicalJSON(input)
	if err != nil {
		return Task{}, err
	}
	if !isChatTurn(canonical) {
		return Task{}, ErrInvalid
	}
	canonicalResult, err := canonicalJSON(result)
	if err != nil {
		return Task{}, err
	}
	b, err := scanBot(s.db.QueryRow(`SELECT `+botColumns+` FROM bots WHERE id=? AND deleted=0`, botID))
	if err != nil {
		return Task{}, err
	}
	if !b.Enabled {
		return Task{}, ErrDisabled
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()
	conversationID, storedSession, err := conversationIDFor(tx, botID, key, canonical)
	if err != nil {
		return Task{}, err
	}
	// Sun owns the grouping keys, not the client: they are written here for the
	// same reason AdmitConversationTask writes them, so every turn of one
	// conversation names the same branch and a sync cannot split it.
	var payload map[string]json.RawMessage
	if err = json.Unmarshal(canonical, &payload); err != nil || payload == nil {
		return Task{}, ErrInvalid
	}
	payload["session_id"], _ = json.Marshal(storedSession)
	payload["conversation_id"], _ = json.Marshal(conversationID)
	if canonical, err = json.Marshal(payload); err != nil {
		return Task{}, err
	}
	task := Task{ID: uuid.NewString(), BotID: botID, State: "completed", Input: canonical, Snapshot: snapshot(b), Result: canonicalResult}
	if _, err = tx.Exec(`INSERT INTO tasks(id,bot_id,input,snapshot,state,result) VALUES(?,?,?,?,?,?)`, task.ID, task.BotID, task.Input, task.Snapshot, task.State, task.Result); err != nil {
		return Task{}, err
	}
	if _, err = tx.Exec(`UPDATE conversations SET last_input=?,task_id=? WHERE id=?`, canonical, task.ID, conversationID); err != nil {
		return Task{}, err
	}
	task, err = getTask(tx, task.ID)
	if err != nil {
		return Task{}, err
	}
	return task, tx.Commit()
}

// conversationIDFor finds the conversation row a reported turn belongs to, or
// opens one, and reports the session id that names it.
//
// Identity is matched loosely on purpose: a client may know the conversation by
// its row id, by the session id it was opened under, or by the hash Sun echoed
// back to it, and any of those name the same history. The lookup deliberately
// spans every scope, because a scope is only a binding id and the two paths a
// turn can arrive through do not share one -- keying on scope would split one
// conversation into two branches.
func conversationIDFor(tx *sql.Tx, botID, key string, canonical []byte) (string, string, error) {
	// The key is checked against the row id before anything is normalised: a
	// conversation row id is a uuid, and hashing it would name a different
	// branch than the one the client is continuing.
	var id, session string
	err := tx.QueryRow(`SELECT id, session_id FROM conversations WHERE bot_id=? AND id=? LIMIT 1`, botID, key).Scan(&id, &session)
	if err == nil {
		return id, session, updateConversationInput(tx, id, canonical)
	}
	if err != sql.ErrNoRows {
		return "", "", err
	}
	hashed := NormalizeConversationKey(key)
	err = tx.QueryRow(`SELECT id, session_id FROM conversations WHERE bot_id=? AND session_id=? ORDER BY rowid DESC LIMIT 1`, botID, hashed).Scan(&id, &session)
	if err == nil {
		return id, session, updateConversationInput(tx, id, canonical)
	}
	if err != sql.ErrNoRows {
		return "", "", err
	}
	id = uuid.NewString()
	_, err = tx.Exec(`INSERT INTO conversations(id,bot_id,scope,session_id,last_input) VALUES(?,?,?,?,?)`, id, botID, reportedConversationScope, hashed, canonical)
	return id, hashed, err
}

// reportedConversationScope marks a conversation row that exists only because a
// client reported turns Sun did not run. The scope is never matched on lookup
// and never used for admission: it is a label for where the row came from.
const reportedConversationScope = "reported"

func updateConversationInput(tx *sql.Tx, conversationID string, canonical []byte) error {
	_, err := tx.Exec(`UPDATE conversations SET last_input=? WHERE id=?`, canonical, conversationID)
	return err
}

// userTurns are the messages a client's own words produced, in order.
//
// They are the part of a transcript a client cannot invent or forget: a client
// re-sends what the user typed, and whether it also holds the assistant's reply
// depends on whether that reply ever reached it. Comparing these rather than the
// whole transcript is what lets an answer the client never received be restored
// from the record instead of refusing its next message for good.
func userTurns(messages []chatinput.Message) []chatinput.Message {
	var out []chatinput.Message
	for _, m := range messages {
		if m.Role == "user" {
			out = append(out, m)
		}
	}
	return out
}
