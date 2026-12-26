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
		expected := append([]chatinput.Message(nil), old.Chat.Messages...)
		if answered {
			expected = append(expected, chatinput.Message{Role: "assistant", Content: result.Text})
		}
		if len(chat.Messages) != len(expected)+1 || !reflect.DeepEqual(chat.Messages[:len(expected)], expected) || chat.Messages[len(expected)].Role != "user" {
			return Task{}, false, ErrConflict
		}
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
