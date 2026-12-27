package store

import (
	"encoding/json"
	"errors"
	"time"
)

// chatTurnShapeSQL matches task inputs that carry a chat transcript: the shape
// conversation turns are admitted with (input, bridge chat). A scheduled tick,
// a webhook event without a reply route and a delegated child have only a text
// body, so they are NOT local chat work -- they need an Earth and its tools.
// Every claim path uses this predicate, so "a turn Sun can answer locally" has
// exactly one definition.
//
// It must evaluate to 0 or 1, never NULL: SQL's three-valued logic would drop
// non-chat rows from a NOT(...) filter and let them bypass the FIFO check.
// json_type and json_array_length both return NULL for a missing path, so the
// comparison is coalesced, and json_valid gates the call so one malformed row
// cannot break the whole query.
const chatTurnShapeSQL = `(CASE WHEN json_valid(t.input) THEN COALESCE(json_type(t.input,'$.chat.messages')='array' AND json_array_length(t.input,'$.chat.messages')>0, 0) ELSE 0 END)=1`

// isChatTurn mirrors chatTurnShapeSQL in Go for the guards that already hold
// the task row. The SQL predicate cannot be used on a single value without a
// query, and the two must agree: a disagreement would let one claim path hand
// a turn to the local worker that another withholds from an Earth.
func isChatTurn(input []byte) bool {
	var payload struct {
		Chat struct {
			Messages []json.RawMessage `json:"messages"`
		} `json:"chat"`
	}
	if json.Unmarshal(input, &payload) != nil {
		return false
	}
	return len(payload.Chat.Messages) > 0
}

// ErrNotClaimable reports that a task is not in a state Sun can execute itself.
// It is distinct from ErrNotFound so a caller can tell "this task is someone
// else's" from "no such task" without reading the row.
var ErrNotClaimable = errors.New("task is not claimable by Sun")

// ClaimLocal moves one queued task to running on Sun's behalf.
//
// A chat turn needs no Earth: Sun is the client, Tresor is the model. Claiming
// locally is what makes that possible without inventing a fake runner, which
// would show up in the dashboard as a machine that is down and would route tool
// calls through an authority that has no execution to attach them to.
//
// The transition is guarded by the same state machine as a real claim, so a task
// an Earth already took cannot be double-run. The bot's slot is respected too:
// the same per-bot concurrency limit applies, because a person sending two
// messages must not get two answers racing to the same conversation.
func (s *Store) ClaimLocal(taskID string) (Task, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, err
	}
	defer tx.Rollback()

	t, err := getTask(tx, taskID)
	if err != nil {
		return Task{}, err
	}
	if t.State != "queued" {
		return Task{}, ErrNotClaimable
	}
	if t.CancelRequested {
		return Task{}, ErrNotClaimable
	}
	// An explicit pin means an operator (or a SendToEarth turn) asked for a
	// specific machine. Sun answering it locally would silently defeat that.
	if t.TargetRunnerID != "" {
		return Task{}, ErrNotClaimable
	}
	// A delegated child is work the sender asked an Earth to do on its behalf. Its
	// input has no chat transcript, and answering it here would produce a failure
	// for work that is still running elsewhere.
	if t.ParentID != "" {
		return Task{}, ErrNotClaimable
	}
	// Only a chat transcript is something Sun can answer itself. A scheduled tick,
	// a webhook event or any other environment event carries a text body without
	// a chat array; handing it to the local worker failed it within a second as
	// "unreadable_turn" while the Earth it needed never saw it. Those stay queued
	// for the dispatcher.
	if !isChatTurn(t.Input) {
		return Task{}, ErrNotClaimable
	}
	// Per-bot FIFO among locally answered chat turns: an earlier queued chat turn
	// for this bot must not be overtaken, or two replies could arrive out of order
	// in one conversation. Non-chat work for the same bot belongs to an Earth and
	// must not block chat answers.
	var earlier int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM tasks t JOIN task_order o ON o.task_id=t.id
		WHERE t.bot_id=? AND t.state='queued' AND t.id<>?
		  AND COALESCE(t.target_runner_id,'')='' AND COALESCE(t.parent_id,'')=''
		  AND `+chatTurnShapeSQL+`
		  AND o.position < (SELECT position FROM task_order WHERE task_id=?)`,
		t.BotID, taskID, taskID).Scan(&earlier); err != nil {
		return Task{}, err
	}
	if earlier > 0 {
		return Task{}, ErrNotClaimable
	}
	if _, err = tx.Exec(`UPDATE tasks SET state='running',updated_at=? WHERE id=? AND state='queued'`, time.Now().UTC(), taskID); err != nil {
		return Task{}, err
	}
	t.State = "running"
	return t, tx.Commit()
}

// SettleLocal records the outcome of a task Sun ran itself.
//
// It is deliberately narrow: only a locally running task, only to a terminal
// state, and only once. The result is stored in the same shape an Earth reports
// so the delivery pump, the dashboard and the chat transcript cannot tell the
// difference between an answer from an Earth and an answer from Sun.
func (s *Store) SettleLocal(taskID, state string, result json.RawMessage) error {
	if taskID == "" || !terminal(state) || state == "cancelled" {
		// Cancellation is the owner's decision and goes through CancelTask, which
		// also has to tell a running Earth to stop. Settling as cancelled here
		// would leave that instruction unmade.
		return ErrInvalid
	}
	if len(result) == 0 || !validJSON(result) {
		return ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	t, err := getTask(tx, taskID)
	if err != nil {
		return err
	}
	if t.State != "running" {
		// Already settled, or cancelled while the model was thinking. Either way
		// the answer is stale and overwriting it would erase the real outcome.
		return ErrNotClaimable
	}
	now := time.Now().UTC()
	if _, err = tx.Exec(`UPDATE tasks SET state=?,result=?,updated_at=? WHERE id=? AND state='running'`, state, []byte(result), now, taskID); err != nil {
		return err
	}
	// No task_events row is written. That table is the runner report ledger: it
	// foreign-keys assignment_id to assignments, and every reader joins through a
	// runner (see ListEvents and the reconciliation queries). A turn Sun answered
	// has no runner, no assignment and no epoch report to make, so inventing one
	// would either require a fake runner row -- a machine that shows as down in the
	// dashboard -- or a schema change to a ledger that exists to prove what a
	// remote machine did. The task row is the record: state, result and updated_at
	// are what the pump, the dashboard and the transcript read.
	return tx.Commit()
}

// QueuedLocalTasks returns queued, unpinned chat turns for one bot, oldest first.
//
// The dispatch loop uses this to find chat turns Sun should answer itself. A
// task pinned to a runner is excluded: pinning is an explicit request for that
// machine. Only chat transcripts are eligible: a scheduled tick or a webhook
// event belongs to an Earth, and claiming it here failed it as an unreadable
// turn instead of letting the bot run it.
func (s *Store) QueuedLocalTasks(botID string, limit int) ([]Task, error) {
	if botID == "" || limit <= 0 || limit > 100 {
		return nil, ErrInvalid
	}
	// Delegated child work is excluded. A child task carries delegated_task input,
	// not a chat transcript, and it belongs to whichever Earth the sender chose --
	// often with no explicit pin, because an unpinned child is meant to follow the
	// bot's default runner. Without this filter Sun claimed the child itself,
	// found no chat array, and failed it within a second as "unreadable_turn"
	// while the real Earth task was still working. The sender then saw
	// child_failed for work that was in fact running, and the eventual answer had
	// nowhere to go.
	rows, err := s.db.Query(`SELECT t.id FROM tasks t JOIN task_order o ON o.task_id=t.id
		WHERE t.bot_id=? AND t.state='queued' AND COALESCE(t.target_runner_id,'')=''
		  AND COALESCE(t.parent_id,'')='' AND `+chatTurnShapeSQL+`
		ORDER BY o.position LIMIT ?`, botID, limit)
	if err != nil {
		return nil, err
	}
	// Collect the ids first, then close the cursor. Querying inside the loop
	// deadlocks the pool: the outer result set holds the only connection the
	// inner query needs.
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out := []Task{}
	for _, id := range ids {
		t, terr := getTask(s.db, id)
		if terr != nil {
			return nil, terr
		}
		out = append(out, t)
	}
	return out, nil
}
