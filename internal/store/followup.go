package store

// Follow-ups close the gap between a delegated answer and the conversation that
// asked for it.
//
// Delegation used to be purely synchronous: the sender's turn held an HTTP
// request open until the child settled, so the answer existed only as that
// response body. When the child outlived the request -- a long file read, a slow
// machine, a restart -- the work still finished but its answer had nowhere to go.
// A settled child now becomes a new turn for the same conversation, and this
// table records that the hand-off happened so a repeated settle cannot answer
// twice.

import "time"

// maxFollowUpAge bounds how old a child may be and still be answered. After an
// outage the queue can hold work from days ago; sending those answers would
// interrupt the owner with replies to questions they have moved on from. The
// window is generous enough to survive an overnight restart.
const maxFollowUpAge = 24 * time.Hour

// SettledChild is a delegated child whose answer has not yet been handed back to
// the conversation that requested it.
type SettledChild struct {
	ParentID   string
	ChildID    string
	State      string
	Result     []byte
	SettledAt  string
	ParentStop bool
}

// SettledChildrenAwaitingFollowUp lists children that finished without their
// answer reaching the requester.
//
// Only children are considered: a row in task_dependencies is what makes a task
// a child, and a child's answer belongs to its parent's conversation. The parent
// is returned too, because that is where the conversation and the reply route
// live, and a cancelled parent is reported rather than filtered out so the caller
// can mark it handled instead of re-examining it on every pass.
func (s *Store) SettledChildrenAwaitingFollowUp(limit int) ([]SettledChild, error) {
	if limit <= 0 || limit > 200 {
		return nil, ErrInvalid
	}
	rows, err := s.db.Query(`
		SELECT d.parent_id, c.id, c.state, COALESCE(c.result,'null'), COALESCE(c.updated_at,''), p.state, p.cancel_requested
		FROM task_dependencies d
		JOIN tasks c ON c.id = d.child_id
		JOIN tasks p ON p.id = d.parent_id
		WHERE c.state IN ('completed','failed','cancelled','needs_attention')
		  AND NOT EXISTS(SELECT 1 FROM delegation_followups f WHERE f.child_id = d.child_id)
		ORDER BY c.updated_at
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SettledChild{}
	for rows.Next() {
		var c SettledChild
		var parentState string
		var parentCancelled bool
		if err = rows.Scan(&c.ParentID, &c.ChildID, &c.State, &c.Result, &c.SettledAt, &parentState, &parentCancelled); err != nil {
			return nil, err
		}
		// A stopped turn is either already cancelled or still being stopped: a live
		// turn moves to "cancelling" and only becomes "cancelled" when whatever was
		// running acknowledges. Treating only the terminal name as a stop would let
		// an answer slip out during the gap and read as the stop having failed.
		c.ParentStop = parentCancelled || parentState == "cancelled"
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkDelegationFollowUp records that a child's answer has been handed to its
// conversation, or deliberately dropped. It is idempotent because two passes can
// race on the same child: both may see it unmarked, and only one injection is
// wanted.
func (s *Store) MarkDelegationFollowUp(childID string) error {
	if childID == "" {
		return ErrInvalid
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO delegation_followups(child_id) VALUES(?)`, childID)
	return err
}

// StaleFollowUp reports whether a child settled too long ago to answer now.
func (c SettledChild) Stale(now time.Time) bool {
	at, err := time.Parse("2006-01-02 15:04:05", c.SettledAt)
	if err != nil {
		// An unparseable timestamp is not a reason to withhold an answer that was
		// genuinely produced; the age bound is a courtesy, not a safety rule.
		return false
	}
	return now.Sub(at.UTC()) > maxFollowUpAge
}
