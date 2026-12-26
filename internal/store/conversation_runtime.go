package store

// A conversation's runtime pin.
//
// A bot is a conversation identity: by default its chat is answered by the model
// with the bot's memory and tools, and no agent runs anywhere. When the agent
// itself decides the work needs a real machine it pins THIS conversation to an
// Earth and an adapter, and every later turn of that conversation is dispatched
// there until the pin is cleared.
//
// The pin lives beside the conversation rather than on the bot row because a
// switch is expensive -- the transcript goes to a different runtime and the
// prompt cache is lost -- so it must not silently change what the owner's other
// conversations do.

import (
	"database/sql"
	"errors"
	"strings"
)

// MaxCompactedBytes bounds the handover text a switch may carry. It is replayed
// into every later system prompt of the conversation, so an unbounded value
// would quietly inflate every turn the model pays for.
const MaxCompactedBytes = 65536

// ConversationRuntime is what a conversation runs on.
//
// An empty RunnerID means "no agent runtime": the conversation is answered by the
// model. Compacted is the handover text left by whichever runtime ran before, and
// is empty when the conversation has never switched.
type ConversationRuntime struct {
	RunnerID  string
	Adapter   string
	Compacted string
}

// Pinned reports whether this conversation is dispatched to an agent at all.
func (c ConversationRuntime) Pinned() bool { return c.RunnerID != "" && c.Adapter != "" }

// GetConversationRuntime returns what a conversation runs on. A conversation
// that has never switched has no row; that is the ordinary case and returns a
// zero value with no error, because "no pin" is not a failure.
func (s *Store) GetConversationRuntime(botID, key string) (ConversationRuntime, error) {
	return conversationRuntime(s.db, botID, key)
}

// conversationRuntime reads a pin through any handle that can query, so the
// admission transaction and a plain read cannot drift apart.
func conversationRuntime(q interface {
	QueryRow(string, ...any) *sql.Row
}, botID, key string) (ConversationRuntime, error) {
	var rt ConversationRuntime
	key = NormalizeConversationKey(key)
	if botID == "" || key == "" || len(key) > maxConversationSessionID {
		return rt, ErrInvalid
	}
	err := q.QueryRow(`SELECT COALESCE(runner_id,''),adapter,compacted FROM conversation_runtimes WHERE bot_id=? AND conversation_key=?`, botID, key).Scan(&rt.RunnerID, &rt.Adapter, &rt.Compacted)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationRuntime{}, nil
	}
	return rt, err
}

// SetConversationRuntime pins a conversation to an Earth and an adapter, and
// closes the conversation that was open under the old runtime.
//
// The reset is part of the same transaction because the two must agree: a pin
// without a closed conversation leaves the previous turn's snapshot in place and
// the next message is refused as a changed execution context, while a closed
// conversation without a pin would silently drop the conversation with nothing
// to continue from. Closing it also mirrors /new, which is the behaviour a
// runtime switch needs: an adapter cannot resume another adapter's session,
// because the resume handle is adapter-owned and opaque.
//
// The adapter must be one the Earth advertises. A runner that has never reported
// its catalogue is treated as unknown rather than incompatible -- the same rule
// the owner-facing check applies -- because refusing there would break every
// deployment whose Earth has not reported one yet.
func (s *Store) SetConversationRuntime(botID, key, runnerID, adapter, compacted string) error {
	key = NormalizeConversationKey(key)
	if botID == "" || key == "" || len(key) > maxConversationSessionID || len(compacted) > MaxCompactedBytes {
		return ErrInvalid
	}
	if runnerID == "" || !ValidAdapterName(adapter) || strings.ContainsRune(compacted, 0) {
		return ErrInvalid
	}
	known, err := s.RunnerAdapters(runnerID)
	if err != nil {
		return err
	}
	if len(known) > 0 {
		offered := false
		for _, name := range known {
			if name == adapter {
				offered = true
				break
			}
		}
		if !offered {
			return ErrInvalid
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO conversation_runtimes(bot_id,conversation_key,runner_id,adapter,compacted) VALUES(?,?,?,?,?)
		ON CONFLICT(bot_id,conversation_key) DO UPDATE SET runner_id=excluded.runner_id,adapter=excluded.adapter,compacted=excluded.compacted,updated_at=CURRENT_TIMESTAMP`,
		botID, key, runnerID, adapter, compacted); err != nil {
		return err
	}
	if err = resetSessionsTx(tx, botID, key); err != nil {
		return err
	}
	return tx.Commit()
}

// resetSessionsTx closes every conversation a session id currently resolves to,
// so the next message opens a fresh one. It renames rather than deletes for the
// same reason ResetConversation does: the old transcript is still evidence of
// what happened.
func resetSessionsTx(tx *sql.Tx, botID, sessionID string) error {
	_, err := tx.Exec(`UPDATE conversations SET session_id = session_id || ':closed:' || id WHERE bot_id=? AND session_id=?`, botID, sessionID)
	return err
}

// ClearConversationRuntime returns a conversation to having no agent runtime.
//
// The row is kept, with no runner, because the handover text in it is still the
// only record of what the conversation did before the switch. Deleting the row
// made the next turn read as the conversation having lost its history. The
// conversation is closed for the same reason a pin closes it: the runtime that
// answers next is a different one.
func (s *Store) ClearConversationRuntime(botID, key, compacted string) error {
	key = NormalizeConversationKey(key)
	if botID == "" || key == "" || len(key) > maxConversationSessionID || len(compacted) > MaxCompactedBytes || strings.ContainsRune(compacted, 0) {
		return ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO conversation_runtimes(bot_id,conversation_key,runner_id,adapter,compacted) VALUES(?,?,NULL,'',?)
		ON CONFLICT(bot_id,conversation_key) DO UPDATE SET runner_id=NULL,adapter='',compacted=excluded.compacted,updated_at=CURRENT_TIMESTAMP`, botID, key, compacted); err != nil {
		return err
	}
	if err = resetSessionsTx(tx, botID, key); err != nil {
		return err
	}
	return tx.Commit()
}

// pinnedBot is the bot as this conversation's turn must run: a pinned
// conversation takes its adapter and runner from the pin, and carries the
// handover text the switch left into its instructions.
//
// It returns the bot to snapshot and the runner the task must be pinned to, or
// an empty runner when the conversation elected no runtime. A bot row that
// still names an adapter keeps it: an owner who configured one gets it, and the
// pin only overrides what the conversation itself chose.
func (s *Store) pinnedBot(tx *sql.Tx, bot Bot, conversationKey string) (Bot, string, error) {
	rt, err := conversationRuntime(tx, bot.ID, conversationKey)
	if err != nil {
		return bot, "", err
	}
	if rt.Compacted != "" {
		bot.Instructions = bot.Instructions + CompactionSection + rt.Compacted
	}
	if !rt.Pinned() {
		return bot, "", nil
	}
	bot.Adapter = rt.Adapter
	bot.RunnerID = rt.RunnerID
	return bot, rt.RunnerID, nil
}

// CompactionSection introduces handover text appended to a snapshot's
// instructions. A switch is the only place a conversation's runtime changes, so
// the only history the new runtime gets is what the old one wrote; it sits below
// the bot's own identity so the bot still knows who it is before it reads what
// happened.
//
// CompactionHeading is the same text without the leading blank line, for prompt
// builders that join parts themselves.
const (
	CompactionHeading = "Where this conversation got to before it moved to this runtime:\n"
	CompactionSection = "\n\n" + CompactionHeading
)

// RunnerDefaultAdapter is the adapter an Earth runs when the bot elected none.
func (s *Store) RunnerDefaultAdapter(id string) (string, error) {
	var adapter string
	err := s.db.QueryRow(`SELECT COALESCE(default_adapter,'') FROM runners WHERE id=?`, id).Scan(&adapter)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return adapter, err
}

// UpdateRunnerDefaultAdapter records the adapter the Earth reported as its own
// default. Empty clears it.
func (s *Store) UpdateRunnerDefaultAdapter(id, adapter string) error {
	if adapter != "" && !ValidAdapterName(adapter) {
		return ErrInvalid
	}
	r, err := s.db.Exec(`UPDATE runners SET default_adapter=? WHERE id=? AND revoked=0`, adapter, id)
	return changed(r, err)
}
