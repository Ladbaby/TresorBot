package store

// A delegated result for a direct conversation waits here until the client's
// next request.
//
// An environment conversation can be given a new turn from the server side: the
// transcript lives in the database and the adapter can push a message out. A
// direct conversation (a chat client reaching Sun through Tresor) has neither.
// The client owns the transcript and sends it whole on every request, so the
// only moment a result can be shown to the bot is the next request, and the
// only way is to put it into the prompt that request produces. These rows are
// that queue. They are one-shot: once a decision has carried a row, the row is
// marked delivered and never appears again.

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// Bounds on what one request may carry. A burst of finished children must not
// silently inflate every later prompt, so a pass takes at most this many rows
// and stops at the byte budget; the rest wait for the following turn.
const (
	maxPendingFollowUpCount = 8
	maxPendingFollowUpBytes = 32 << 10
)

// PendingFollowUp is one delegated result waiting for its conversation's next turn.
type PendingFollowUp struct {
	ID      string
	ChildID string
	Text    string
}

// AddPendingFollowUp queues a result for the conversation it belongs to.
//
// It is idempotent per child: a redelivered settle cannot queue the same answer
// twice, and the unique child_id makes two races collapse to one row.
func (s *Store) AddPendingFollowUp(botID, conversationKey, childID, text string) error {
	botID = strings.TrimSpace(botID)
	conversationKey = NormalizeConversationKey(conversationKey)
	childID = strings.TrimSpace(childID)
	if botID == "" || conversationKey == "" || childID == "" || strings.TrimSpace(text) == "" || len(text) > maxPendingFollowUpBytes || strings.ContainsRune(text, 0) {
		return ErrInvalid
	}
	id := pendingFollowUpID(botID, conversationKey, childID)
	_, err := s.db.Exec(`INSERT OR IGNORE INTO pending_followups(id,bot_id,conversation_key,child_id,text) VALUES(?,?,?,?,?)`, id, botID, conversationKey, childID, text)
	return err
}

// pendingFollowUpID derives a stable row identity from the child, so a repeated
// settle maps onto one row without a random id that would look like a new one.
func pendingFollowUpID(botID, conversationKey, childID string) string {
	sum := sha256.Sum256([]byte(botID + "\x00" + conversationKey + "\x00" + childID))
	return hex.EncodeToString(sum[:])
}

// ConversationKeyForTask returns the conversation a task belongs to, as stored
// in its input, or "" when it has none.
//
// The follow-up pump needs it to find where a delegated result belongs: an
// environment turn has a ledger row with a reply route, a direct conversation
// has only this key on its parent task.
func ConversationKeyForTask(task Task) string {
	return parentConversationKey(task.Input)
}

// TakePendingFollowUps returns the undelivered results for one conversation,
// oldest first, bounded in count and total bytes.
//
// Rows older than maxFollowUpAge are skipped rather than returned: after an
// outage a queued answer for a conversation the person has long moved past
// would interrupt them for nothing. Skipped rows are not deleted here — the
// caller marks what it delivers, and an expired row simply never matches again
// until the conversation's own cleanup drops it.
func (s *Store) TakePendingFollowUps(botID, conversationKey string) ([]PendingFollowUp, error) {
	conversationKey = NormalizeConversationKey(conversationKey)
	if botID == "" || conversationKey == "" {
		return nil, ErrInvalid
	}
	cutoff := time.Now().UTC().Add(-maxFollowUpAge).Format("2006-01-02 15:04:05")
	rows, err := s.db.Query(`SELECT id,child_id,text FROM pending_followups WHERE bot_id=? AND conversation_key=? AND delivered_at IS NULL AND created_at>=? ORDER BY created_at,id LIMIT ?`, botID, conversationKey, cutoff, maxPendingFollowUpCount)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PendingFollowUp{}
	total := 0
	for rows.Next() {
		var p PendingFollowUp
		if err := rows.Scan(&p.ID, &p.ChildID, &p.Text); err != nil {
			return nil, err
		}
		if total+len(p.Text) > maxPendingFollowUpBytes {
			// Stop at the first row that would exceed the budget rather than
			// skipping it: order is oldest first, so the next turn takes it.
			break
		}
		total += len(p.Text)
		out = append(out, p)
	}
	return out, rows.Err()
}

// MarkPendingFollowUpsDelivered records that the given rows have been placed in
// a decision. Idempotent: a row delivered twice by a racing pass stays delivered.
func (s *Store) MarkPendingFollowUpsDelivered(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	for _, id := range ids {
		if _, err = tx.Exec(`UPDATE pending_followups SET delivered_at=? WHERE id=? AND delivered_at IS NULL`, now, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
