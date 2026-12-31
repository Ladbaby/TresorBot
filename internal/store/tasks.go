package store

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"tresorbot/internal/contracts"
)

// RoomScopePrefix is what a room's identity looks like in the idempotency
// ledger and in tasks.room: `channel:<channel id>:<topic id>`. Keeping the
// prefix as a constant is what lets the migration, the admission guard and the
// listing agree on which turns belong to a room.
const RoomScopePrefix = "channel:"

type Task struct {
	ID, BotID, State        string
	Input, Snapshot, Result []byte
	AssignmentID            string
	Epoch                   int64
	CancelRequested         bool
	ParentID, RootID        string
	QueueOrder              int64
	// TargetRunnerID optionally pins where the task runs (SendToEarth). Empty
	// means the bot's configured default runner decides, as before.
	TargetRunnerID string
	// Room names the shared room a turn belongs to — a group-chat topic. A room
	// turn is not a turn of any one owner-and-bot conversation, so the owner's
	// task listing leaves it out; the room's own endpoints are where it is read.
	// Empty for everything else.
	Room string
	// Async marks delegated work the sender does not wait for. It is not a column:
	// the fact lives in the dependency ledger, and this field is filled in on read
	// so callers can tell a fire-and-forget child from one being waited on.
	Async bool
	// Summary, BotName and UpdatedAt are read-time context for the owner
	// dashboard, not handled columns: Summary is the request in one line,
	// BotName is how the running bot is labelled, and UpdatedAt is when the
	// work last changed. Listing and lookup reads populate them.
	Summary        string
	BotName        string
	UpdatedAt      string
	AcknowledgedAt string
	DismissedAt    string
}
type Assignment struct {
	ID, TaskID, RunnerID, ExecutionID string
	Epoch                             int64
}
type Report struct {
	AssignmentID, RunnerID string
	Epoch                  int64
	EventID                string
	Sequence               int64
	Kind                   string
	Payload                json.RawMessage
}

// maxTaskJSONBytes bounds any stored task payload. It is large enough for a
// conversation carrying images (base64 inflates the bytes by a third) and small
// enough that a hostile request cannot fill the database.
const maxTaskJSONBytes = 16 << 20

func validJSON(b []byte) bool { return len(b) <= maxTaskJSONBytes && json.Valid(b) }

// canonicalJSON normalizes object ordering/whitespace without rounding numbers.
func canonicalJSON(b []byte) ([]byte, error) {
	if !validJSON(b) {
		return nil, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}
func (s *Store) AdmitTask(botID, scope, key string, input []byte) (Task, bool, error) {
	return s.admitTask(botID, scope, key, input, "")
}

// AdmitRoomTask admits one turn of a shared room — a group-chat topic, where
// the transcript belongs to the room and every member bot reads the same
// messages.
//
// It is AdmitTask with one fact added to the row: which room. Without it a
// group turn is indistinguishable from a direct chat turn, and a client that
// rebuilds conversations from listed tasks imports each group answer as a
// private conversation with whichever bot answered.
//
// [room] doubles as the idempotency scope, so re-admitting a turn (a retried
// round, a restarted runner) still resolves to the task it created.
func (s *Store) AdmitRoomTask(botID, room, key string, input []byte) (Task, bool, error) {
	if !strings.HasPrefix(room, RoomScopePrefix) {
		return Task{}, false, ErrInvalid
	}
	return s.admitTask(botID, room, key, input, room)
}

func (s *Store) admitTask(botID, scope, key string, input []byte, room string) (Task, bool, error) {
	canonical, err := canonicalJSON(input)
	if err != nil {
		return Task{}, false, err
	}
	if len(scope) > 256 || len(key) > 256 || (key != "" && scope == "") {
		return Task{}, false, ErrInvalid
	}
	sum := sha256.Sum256(append(append([]byte(botID), 0), canonical...))
	hash := hex.EncodeToString(sum[:])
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
			t, err := getTask(tx, id)
			return t, false, err
		}
		if err != sql.ErrNoRows {
			return Task{}, false, err
		}
	}
	b, err := scanBot(tx.QueryRow(`SELECT `+botColumns+` FROM bots WHERE id=? AND deleted=0`, botID))
	if err != nil {
		return Task{}, false, err
	}
	if !b.Enabled {
		return Task{}, false, ErrDisabled
	}
	t := Task{ID: uuid.NewString(), BotID: botID, State: "queued", Input: canonical, Snapshot: snapshot(b), Room: room}
	if _, err = tx.Exec(`INSERT INTO tasks(id,bot_id,input,snapshot,state,room) VALUES(?,?,?,?,?,?)`, t.ID, t.BotID, t.Input, t.Snapshot, t.State, room); err != nil {
		return t, false, err
	}
	if key != "" {
		if _, err = tx.Exec(`INSERT INTO request_keys VALUES(?,?,?,?)`, scope, key, hash, t.ID); err != nil {
			return t, false, err
		}
	}
	t, err = getTask(tx, t.ID)
	if err != nil {
		return t, false, err
	}
	return t, true, tx.Commit()
}

type querier interface{ QueryRow(string, ...any) *sql.Row }

func getTask(q querier, id string) (Task, error) {
	var t Task
	err := q.QueryRow(`SELECT id,bot_id,state,input,snapshot,result,COALESCE(current_assignment,''),epoch,cancel_requested,COALESCE(target_runner_id,''),COALESCE(room,''),
		COALESCE((SELECT async FROM task_dependencies d WHERE d.child_id=tasks.id),0) FROM tasks WHERE id=?`, id).Scan(&t.ID, &t.BotID, &t.State, &t.Input, &t.Snapshot, &t.Result, &t.AssignmentID, &t.Epoch, &t.CancelRequested, &t.TargetRunnerID, &t.Room, &t.Async)
	if err == sql.ErrNoRows {
		err = ErrNotFound
	}
	if err == nil {
		err = q.QueryRow(`SELECT COALESCE(parent_id,''),COALESCE(root_id,id),(SELECT position FROM task_order WHERE task_id=tasks.id) FROM tasks WHERE id=?`, id).Scan(&t.ParentID, &t.RootID, &t.QueueOrder)
	}
	return t, err
}
func (s *Store) GetTask(id string) (Task, error) {
	t, err := getTask(s.db, id)
	if err != nil {
		return t, err
	}
	return t, s.describe(&t)
}

// RunningChild is a delegated child whose live execution a steer can reach.
type RunningChild struct {
	Child   Task
	Parent  Task
	Runner  string
	Adapter string
}

// RunningDelegatedChild resolves a child task and the live execution it is
// running in, so a caller can tell an authorized steer from a stale id.
//
// The runner and adapter come from the pool's own view of the world: the runner
// is the one the current assignment was made on, the adapter the snapshot was
// frozen with (or the bot row, for a child that has not been claimed yet). A
// child that is queued has no assignment, and steering it is refused by the
// caller because there is no session to reach yet.
func (s *Store) RunningDelegatedChild(childID string) (RunningChild, error) {
	child, err := s.GetTask(childID)
	if err != nil {
		return RunningChild{}, err
	}
	if child.ParentID == "" {
		return RunningChild{}, ErrNotFound
	}
	parent, err := s.GetTask(child.ParentID)
	if err != nil {
		return RunningChild{}, err
	}
	running := RunningChild{Child: child, Parent: parent}
	if child.AssignmentID != "" {
		if err = s.db.QueryRow(`SELECT runner_id FROM assignments WHERE id=?`, child.AssignmentID).Scan(&running.Runner); err != nil {
			return RunningChild{}, err
		}
	}
	var admitted Bot
	if json.Unmarshal(child.Snapshot, &admitted) == nil {
		running.Adapter = admitted.Adapter
	}
	return running, nil
}

// IsDelegatedChild reports whether the task was admitted as somebody's
// delegated child, which is the only kind of task a steer may address.
func (s *Store) IsDelegatedChild(childID string) (bool, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM task_dependencies WHERE child_id=?`, childID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) ClaimTask(id, runner string) (Assignment, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Assignment{}, err
	}
	defer tx.Rollback()
	a, err := claimTask(tx, id, runner)
	if err != nil {
		return a, err
	}
	return a, tx.Commit()
}
func claimTask(tx *sql.Tx, id, runner string) (Assignment, error) {
	t, err := getTask(tx, id)
	if err != nil {
		return Assignment{}, err
	}
	if t.AssignmentID != "" {
		var a Assignment
		err = tx.QueryRow(`SELECT id,task_id,runner_id,execution_id,epoch FROM assignments WHERE id=?`, t.AssignmentID).Scan(&a.ID, &a.TaskID, &a.RunnerID, &a.ExecutionID, &a.Epoch)
		if err != nil {
			return a, err
		}
		if a.RunnerID == runner && (t.State == "dispatching" || t.State == "running") {
			var revoked bool
			if err = tx.QueryRow(`SELECT revoked FROM runners WHERE id=?`, runner).Scan(&revoked); err != nil {
				return a, err
			}
			if revoked {
				return a, ErrDisabled
			}
			return a, nil
		}
		return a, ErrConflict
	}
	if t.State != "queued" {
		return Assignment{}, ErrInvalid
	}
	// Delegated work is authorized by a contact edge, and the parent must still
	// exist -- but it need not still be waiting. A sender that asked for an answer
	// later has already finished its own turn, and a child gated on that turn could
	// never run. Requiring only that the parent is not terminal keeps abandoned work
	// from being executed while letting an async sender move on.
	if t.ParentID != "" {
		var allowed int
		if err = tx.QueryRow(`SELECT COUNT(*) FROM contacts c JOIN tasks p ON p.bot_id=c.sender WHERE p.id=? AND c.target=? AND p.state NOT IN('failed','cancelled')`, t.ParentID, t.BotID).Scan(&allowed); err != nil {
			return Assignment{}, err
		}
		if allowed != 1 {
			return Assignment{}, ErrDisabled
		}
	}
	// Per-bot FIFO applies within a lane, not across both: chat turns are
	// answered by Sun's local worker when chat is on, while cron ticks, webhooks
	// and other non-chat work run on an Earth. Taking one lane's queue position
	// from the other would let a queued chat turn block an Earth task forever
	// (and vice versa), so each lane only waits on earlier queued work of its
	// own shape. Two chat turns in one conversation remain strictly ordered.
	var earlier int
	earlierQuery := `SELECT COUNT(*) FROM tasks t JOIN task_order o ON o.task_id=t.id WHERE t.bot_id=? AND t.state='queued' AND o.position<?`
	if isChatTurn(t.Input) {
		earlierQuery += ` AND ` + chatTurnShapeSQL
	} else {
		earlierQuery += ` AND NOT (` + chatTurnShapeSQL + `)`
	}
	if err = tx.QueryRow(earlierQuery, t.BotID, t.QueueOrder).Scan(&earlier); err != nil {
		return Assignment{}, err
	}
	if earlier > 0 {
		return Assignment{}, ErrConflict
	}
	var enabled, revoked bool
	err = tx.QueryRow(`SELECT b.enabled,r.revoked FROM bots b JOIN runners r ON r.id=? WHERE b.id=? AND b.deleted=0`, runner, t.BotID).Scan(&enabled, &revoked)
	if err == sql.ErrNoRows {
		return Assignment{}, ErrNotFound
	}
	if err != nil {
		return Assignment{}, err
	}
	if !enabled || revoked {
		return Assignment{}, ErrDisabled
	}
	var admitted Bot
	if err = json.Unmarshal(t.Snapshot, &admitted); err != nil {
		return Assignment{}, ErrInvalid
	}
	// A per-task target runner (SendToEarth) overrides the bot's default; a
	// pinned target must be honored exactly, never silently rerouted.
	if t.TargetRunnerID != "" {
		if t.TargetRunnerID != runner {
			return Assignment{}, ErrConflict
		}
	} else {
		configured := admitted.RunnerID
		if configured != "" && configured != runner {
			return Assignment{}, ErrConflict
		}
	}
	var active int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM tasks WHERE bot_id=? AND direct_parent=0 AND state IN('dispatching','running','waiting_child','cancelling','needs_attention')`, t.BotID).Scan(&active); err != nil {
		return Assignment{}, err
	}
	var limit int
	if err = tx.QueryRow(`SELECT max_concurrency FROM bots WHERE id=?`, t.BotID).Scan(&limit); err != nil {
		return Assignment{}, err
	}
	if limit < 1 {
		limit = 1
	}
	if active >= limit {
		return Assignment{}, ErrConflict
	}
	// A bot has no agent runtime of its own by default, but work that reached an
	// Earth needs one to run at all. The Earth's own default adapter is the
	// fallback, and it is written into the snapshot so the executor sees the same
	// adapter this decision was made with.
	if admitted.Adapter == "" {
		if err = tx.QueryRow(`SELECT COALESCE(default_adapter,'') FROM runners WHERE id=?`, runner).Scan(&admitted.Adapter); err != nil {
			return Assignment{}, err
		}
		if admitted.Adapter == "" {
			// Nothing can run this task, now or later, until an operator sets a
			// default adapter on an Earth or gives the bot one. The caller fails it
			// rather than leaving it queued: the dispatcher stops at the first error,
			// so one unrunnable task would wedge every later turn of the bot.
			return Assignment{}, ErrAdapterRequired
		}
		snapshot, e := json.Marshal(admitted)
		if e != nil {
			return Assignment{}, e
		}
		if _, err = tx.Exec(`UPDATE tasks SET snapshot=? WHERE id=?`, string(snapshot), id); err != nil {
			return Assignment{}, err
		}
	}
	if admitted.Workspace == "" {
		if err = tx.QueryRow(`SELECT default_workspace FROM runners WHERE id=?`, runner).Scan(&admitted.Workspace); err != nil {
			return Assignment{}, err
		}
		if admitted.Workspace == "" {
			return Assignment{}, ErrWorkspaceRequired
		}
		snapshot, e := json.Marshal(admitted)
		if e != nil {
			return Assignment{}, e
		}
		if _, err = tx.Exec(`UPDATE tasks SET snapshot=? WHERE id=?`, string(snapshot), id); err != nil {
			return Assignment{}, err
		}
	}
	a := Assignment{uuid.NewString(), t.ID, runner, uuid.NewString(), t.Epoch + 1}
	if _, err = tx.Exec(`INSERT INTO assignments(id,task_id,runner_id,execution_id,epoch) VALUES(?,?,?,?,?)`, a.ID, a.TaskID, a.RunnerID, a.ExecutionID, a.Epoch); err != nil {
		return a, err
	}
	if _, err = tx.Exec(`UPDATE tasks SET state='dispatching',current_assignment=?,epoch=? WHERE id=?`, a.ID, a.Epoch, id); err != nil {
		return a, err
	}
	return a, nil
}
// failUnrunnable settles a task that no Earth can run because neither the bot
// nor the Earth names an agent. It runs inside the claim transaction and reports
// whether the verdict could be recorded: the caller commits it, so the task is
// closed with a message an operator can act on instead of staying queued.
func (s *Store) failUnrunnable(tx *sql.Tx, taskID, runnerID string) error {
	var alias string
	if err := tx.QueryRow(`SELECT b.alias FROM tasks t JOIN bots b ON b.id=t.bot_id WHERE t.id=?`, taskID).Scan(&alias); err != nil {
		return err
	}
	runnerName := runnerID
	var name string
	if err := tx.QueryRow(`SELECT name FROM runners WHERE id=?`, runnerID).Scan(&name); err == nil && name != "" {
		runnerName = name
	}
	message := alias + " has no agent runtime and Earth " + runnerName + " has no default adapter. Give the bot an agent adapter, or set default_adapter on that Earth, then send the message again."
	body, err := json.Marshal(map[string]string{"code": "no_agent_runtime", "message": message})
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE tasks SET state='failed',result=? WHERE id=? AND state='queued'`, string(body), taskID)
	return err
}

func reportTask(tx *sql.Tx, r Report) (Task, error) {
	var taskID string
	err := tx.QueryRow(`SELECT task_id FROM assignments WHERE id=? AND runner_id=? AND epoch=?`, r.AssignmentID, r.RunnerID, r.Epoch).Scan(&taskID)
	if err == sql.ErrNoRows {
		return Task{}, ErrConflict
	}
	if err != nil {
		return Task{}, err
	}
	t, err := getTask(tx, taskID)
	if err != nil {
		return t, err
	}
	if t.AssignmentID != r.AssignmentID || t.Epoch != r.Epoch {
		return t, ErrConflict
	}
	return t, nil
}
func (s *Store) Accept(a Assignment) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t, err := reportTask(tx, Report{AssignmentID: a.ID, RunnerID: a.RunnerID, Epoch: a.Epoch})
	if err != nil {
		return err
	}
	var accepted bool
	if err = tx.QueryRow(`SELECT accepted FROM assignments WHERE id=?`, a.ID).Scan(&accepted); err != nil {
		return err
	}
	if accepted {
		return nil
	}
	if t.State != "dispatching" && t.State != "cancelling" {
		return ErrInvalid
	}
	if _, err = tx.Exec(`UPDATE assignments SET accepted=1 WHERE id=?`, a.ID); err != nil {
		return err
	}
	if t.State == "dispatching" {
		if _, err = tx.Exec(`UPDATE tasks SET state='running' WHERE id=?`, t.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AcceptRecord applies a positive runner acknowledgment without starting another assignment.
func (s *Store) AcceptRecord(record contracts.Accepted) error {
	if err := record.Validate(); err != nil || !record.Accepted {
		return ErrInvalid
	}
	return s.Accept(Assignment{ID: record.AssignmentID, RunnerID: record.RunnerID, Epoch: record.Epoch})
}

// AppendRunnerEvent validates the shared wire representation before persistence.
func (s *Store) AppendRunnerEvent(record contracts.Event) error {
	if err := record.Validate(); err != nil || record.Sequence > uint64(1<<63-1) || record.Kind == "terminal" {
		return ErrInvalid
	}
	return s.RecordEvent(Report{AssignmentID: record.AssignmentID, RunnerID: record.RunnerID, Epoch: record.Epoch, EventID: record.EventID, Sequence: int64(record.Sequence), Kind: record.Kind, Payload: record.Payload})
}

// RecordTerminal adapts a validated runner terminal record to the durable event log.
// A stable message ID is also the terminal event ID; sequence is supplied by the runner journal.
func (s *Store) RecordTerminal(record contracts.Terminal, sequence int64) error {
	if err := record.Validate(); err != nil {
		return ErrInvalid
	}
	result := record.Result
	if record.Error != nil {
		result, _ = json.Marshal(record.Error)
	}
	if len(result) == 0 {
		result = json.RawMessage(`null`)
	}
	payload, err := json.Marshal(struct {
		State  contracts.TaskState `json:"state"`
		Result json.RawMessage     `json:"result"`
	}{record.State, result})
	if err != nil {
		return ErrInvalid
	}
	return s.RecordEvent(Report{AssignmentID: record.AssignmentID, RunnerID: record.RunnerID, Epoch: record.Epoch, EventID: record.ID, Sequence: sequence, Kind: "terminal", Payload: payload})
}

// RecordEvent enforces contiguous sequence numbers and stable event identity.
// terminal kind uses payload {"state":"completed|failed|cancelled","result":...}.
func (s *Store) RecordEvent(r Report) error {
	if _, err := uuid.Parse(r.EventID); err != nil || r.Sequence < 1 || r.Kind == "" {
		return ErrInvalid
	}
	payload, err := canonicalJSON(r.Payload)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t, err := reportTask(tx, r)
	if err != nil {
		return err
	}
	var oldAssignment, oldKind string
	var oldSeq int64
	var oldPayload []byte
	err = tx.QueryRow(`SELECT assignment_id,sequence,kind,payload FROM task_events WHERE id=?`, r.EventID).Scan(&oldAssignment, &oldSeq, &oldKind, &oldPayload)
	if err == nil {
		if oldAssignment == r.AssignmentID && oldSeq == r.Sequence && oldKind == r.Kind && bytes.Equal(oldPayload, payload) {
			return nil
		}
		return ErrConflict
	}
	if err != sql.ErrNoRows {
		return err
	}
	if terminal(t.State) {
		return ErrConflict
	}
	var last int64
	if err = tx.QueryRow(`SELECT COALESCE(MAX(sequence),0) FROM task_events WHERE assignment_id=?`, r.AssignmentID).Scan(&last); err != nil {
		return err
	}
	if r.Sequence != last+1 {
		return ErrConflict
	}
	if r.Kind == "execution_uncertain" {
		var uncertainty struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(payload, &uncertainty) != nil || uncertainty.Reason != "executor_failed_after_start" || !bytes.Equal(payload, []byte(`{"reason":"executor_failed_after_start"}`)) {
			return ErrInvalid
		}
		if t.State != "running" && t.State != "waiting_child" && t.State != "cancelling" && t.State != "needs_attention" {
			return ErrInvalid
		}
		if t.State != "needs_attention" {
			if _, err = tx.Exec(`UPDATE tasks SET state='needs_attention' WHERE id=?`, t.ID); err != nil {
				return err
			}
		}
	} else if r.Kind == "terminal" {
		var children int
		if err = tx.QueryRow(`SELECT COUNT(*) FROM tasks WHERE parent_id=? AND state NOT IN('completed','failed','cancelled')`, t.ID).Scan(&children); err != nil {
			return err
		}
		if children > 0 {
			return ErrConflict
		}
		var outcome struct {
			State  string          `json:"state"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(payload, &outcome) != nil || !terminal(outcome.State) || !validJSON(outcome.Result) {
			return ErrInvalid
		}
		if !contracts.ValidTransition(contracts.TaskState(t.State), contracts.TaskState(outcome.State)) {
			return ErrInvalid
		}
		if outcome.State == "completed" && (t.CancelRequested || (t.State != "running" && t.State != "needs_attention")) {
			return ErrConflict
		}
		if outcome.State == "cancelled" && !t.CancelRequested {
			return ErrConflict
		}
		if t.State == "cancelling" && outcome.State != "cancelled" && outcome.State != "failed" {
			return ErrConflict
		}
		if _, err = tx.Exec(`UPDATE tasks SET state=?,result=? WHERE id=?`, outcome.State, []byte(outcome.Result), t.ID); err != nil {
			return err
		}
		if _, err = tx.Exec(`UPDATE assignments SET terminal_state=?,terminal_result=? WHERE id=?`, outcome.State, []byte(outcome.Result), r.AssignmentID); err != nil {
			return err
		}
		if t.ParentID != "" {
			// Once the last child is terminal the parent returns to running so the
			// next delegation can attach (a direct-chat execution delegates many
			// times per parent). Stale direct parents are completed at startup by
			// RecoverDirectParents; one_bot_slot excludes them, so lingering is safe.
			if _, err = tx.Exec(`UPDATE tasks SET state='running' WHERE id=? AND state='waiting_child' AND NOT EXISTS(SELECT 1 FROM tasks WHERE parent_id=? AND state NOT IN('completed','failed','cancelled'))`, t.ParentID, t.ParentID); err != nil {
				return err
			}
		}
	} else if t.State != "running" && t.State != "waiting_child" && t.State != "cancelling" && t.State != "needs_attention" {
		return ErrInvalid
	}
	if _, err = tx.Exec(`INSERT INTO task_events VALUES(?,?,?,?,?,?,?)`, r.EventID, t.ID, r.AssignmentID, r.Epoch, r.Sequence, r.Kind, payload); err != nil {
		return err
	}
	return tx.Commit()
}
func terminal(state string) bool {
	return contracts.TaskState(state).IsTerminal()
}
func (s *Store) CancelTask(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	t, err := getTask(tx, id)
	if err != nil {
		return err
	}
	if terminal(t.State) {
		return nil
	}
	_, err = tx.Exec(`WITH RECURSIVE owned(id) AS (SELECT ? UNION ALL SELECT t.id FROM tasks t JOIN owned o ON t.parent_id=o.id) UPDATE tasks SET state=CASE WHEN state='queued' THEN 'cancelled' WHEN state='needs_attention' THEN 'needs_attention' ELSE 'cancelling' END,cancel_requested=1 WHERE id IN(SELECT id FROM owned) AND state NOT IN('completed','failed','cancelled')`, id)
	if err != nil {
		return err
	}
	if t.ParentID != "" {
		if _, err = tx.Exec(`UPDATE tasks SET state='running' WHERE id=? AND state='waiting_child' AND NOT EXISTS(SELECT 1 FROM tasks WHERE parent_id=? AND state NOT IN('completed','failed','cancelled'))`, t.ParentID, t.ParentID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetTaskState only controls waiting/reconciliation boundaries; runner terminal reports settle work.
func (s *Store) SetTaskState(id, from, to string) error {
	allowed := (from == "running" && to == "waiting_child") || (from == "waiting_child" && to == "running") || ((from == "dispatching" || from == "running" || from == "waiting_child" || from == "cancelling") && to == "needs_attention")
	if !allowed {
		return ErrInvalid
	}
	r, err := s.db.Exec(`UPDATE tasks SET state=? WHERE id=? AND state=? AND (?<>'running' OR NOT EXISTS(SELECT 1 FROM tasks children WHERE children.parent_id=tasks.id AND children.state NOT IN('completed','failed','cancelled')))`, to, id, from, to)
	if err != nil {
		return err
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return ErrConflict
	}
	return nil
}

// ListEvents returns persisted reports in assignment epoch/sequence order.
// Owner subscriptions use their own durable cursor through ReadOwnerEvents.
func (s *Store) ListEvents(taskID string) ([]Report, error) {
	if _, err := s.GetTask(taskID); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT e.assignment_id,a.runner_id,e.epoch,e.id,e.sequence,e.kind,e.payload FROM task_events e JOIN assignments a ON a.id=e.assignment_id WHERE e.task_id=? ORDER BY e.epoch,e.sequence`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reports := []Report{}
	for rows.Next() {
		var r Report
		if err = rows.Scan(&r.AssignmentID, &r.RunnerID, &r.Epoch, &r.EventID, &r.Sequence, &r.Kind, &r.Payload); err != nil {
			return nil, err
		}
		reports = append(reports, r)
	}
	return reports, rows.Err()
}

func (s *Store) EventCount(task string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM task_events WHERE task_id=?`, task).Scan(&n)
	return n, err
}
