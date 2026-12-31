package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
)

var schemaV2 = []string{
	`ALTER TABLE tasks ADD COLUMN parent_id TEXT REFERENCES tasks(id)`,
	`ALTER TABLE tasks ADD COLUMN root_id TEXT`,
	`UPDATE tasks SET root_id=id`,
	`CREATE TABLE task_order(position INTEGER PRIMARY KEY AUTOINCREMENT,task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id))`,
	`INSERT INTO task_order(task_id) SELECT id FROM tasks ORDER BY created_at,rowid`,
	`CREATE TABLE task_dependencies(parent_id TEXT NOT NULL REFERENCES tasks(id),child_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),operation_id TEXT NOT NULL,hash TEXT NOT NULL,PRIMARY KEY(parent_id,operation_id))`,
	`CREATE TABLE owner_events(cursor INTEGER PRIMARY KEY AUTOINCREMENT,task_id TEXT NOT NULL REFERENCES tasks(id),kind TEXT NOT NULL,payload TEXT NOT NULL)`,
	`CREATE TRIGGER task_admitted AFTER INSERT ON tasks BEGIN INSERT INTO task_order(task_id) VALUES(NEW.id); UPDATE tasks SET root_id=COALESCE(NEW.root_id,NEW.id) WHERE id=NEW.id; INSERT INTO owner_events(task_id,kind,payload) VALUES(NEW.id,'admitted',json_object('state',NEW.state)); END`,
	`CREATE TRIGGER task_changed AFTER UPDATE OF state,result,cancel_requested ON tasks WHEN OLD.state<>NEW.state OR OLD.cancel_requested<>NEW.cancel_requested OR OLD.result IS NOT NEW.result BEGIN INSERT INTO owner_events(task_id,kind,payload) VALUES(NEW.id,'state',json_object('state',NEW.state,'cancel_requested',NEW.cancel_requested)); END`,
	`CREATE TRIGGER task_progress AFTER INSERT ON task_events BEGIN INSERT INTO owner_events(task_id,kind,payload) VALUES(NEW.task_id,'progress',json_object('epoch',NEW.epoch,'sequence',NEW.sequence)); END`,
}

type Runner struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Revoked          bool   `json:"revoked"`
	DefaultWorkspace string `json:"default_workspace,omitempty"`
	Platform         string `json:"platform,omitempty"`
	// DefaultAdapter is what this Earth runs when a bot elected no agent runtime
	// of its own, as reported at hello. Empty means it offers no fallback.
	DefaultAdapter string `json:"default_adapter,omitempty"`
}

func (s *Store) ListRunners() ([]Runner, error) {
	rows, e := s.db.Query(`SELECT id,name,revoked,default_workspace,platform,COALESCE(default_adapter,'') FROM runners ORDER BY name,id`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Runner{}
	for rows.Next() {
		var r Runner
		if e = rows.Scan(&r.ID, &r.Name, &r.Revoked, &r.DefaultWorkspace, &r.Platform, &r.DefaultAdapter); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListTasks lists recent work for a bot (or all bots when botID is empty).
func (s *Store) ListTasks(botID string, limit, offset int) ([]Task, error) {
	return s.ListTasksFiltered(TaskFilter{BotID: botID, Limit: limit, Offset: offset})
}

type OwnerEvent struct {
	Cursor  int64           `json:"cursor"`
	TaskID  string          `json:"task_id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

func (s *Store) ReadOwnerEvents(after int64, taskID string, limit int) ([]OwnerEvent, error) {
	if after < 0 || limit < 1 || limit > 500 {
		return nil, ErrInvalid
	}
	rows, e := s.db.Query(`SELECT cursor,task_id,kind,payload FROM owner_events WHERE cursor>? AND (?='' OR task_id=?) ORDER BY cursor LIMIT ?`, after, taskID, taskID, limit)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []OwnerEvent{}
	for rows.Next() {
		var v OwnerEvent
		var payload string
		if e = rows.Scan(&v.Cursor, &v.TaskID, &v.Kind, &payload); e != nil {
			return nil, e
		}
		v.Payload = json.RawMessage(payload)
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) RecoverActiveTasks() error {
	// Synthetic direct-chat parents are bookkeeping, not Earth executions: keep
	// them in place so their queued children stay claimable (claimTask requires
	// the parent in 'waiting_child'). Only real tasks are surfaced as uncertain.
	_, e := s.db.Exec(`UPDATE tasks SET state='needs_attention' WHERE direct_parent=0 AND state IN('dispatching','running','waiting_child','cancelling')`)
	return e
}
func (s *Store) RetryTask(id string) (Task, error) {
	t, e := s.GetTask(id)
	if e != nil {
		return Task{}, e
	}
	if !terminal(t.State) {
		return Task{}, ErrConflict
	}
	// A room's turn retries as a room's turn: admitting it without the room would
	// drop a group chat's answer into the owner's own task list, which is the
	// confusion the room column exists to prevent.
	if t.Room != "" {
		n, _, e := s.AdmitRoomTask(t.BotID, t.Room, "", t.Input)
		return n, e
	}
	n, _, e := s.AdmitTask(t.BotID, "owner", "", t.Input)
	return n, e
}

// AcknowledgeTask records that the owner has seen a stopped task without
// changing the outcome it already reached. The task stays visible so an
// interruption that may have left changes behind is not silently lost.
func (s *Store) AcknowledgeTask(id string) error {
	return s.markTask(id, "acknowledged_at", true)
}

// DismissTask takes a stopped task out of the attention view. It does not
// rewrite the terminal state or the result: those remain the record of what
// happened, including whether side effects were left behind.
func (s *Store) DismissTask(id string) error {
	return s.markTask(id, "dismissed_at", false)
}

func (s *Store) markTask(id, column string, onlyUnacknowledged bool) error {
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	t, e := getTask(tx, id)
	if e != nil {
		return e
	}
	// Only stopped work can be acknowledged or dismissed; live work is handled
	// by cancel, and finished work is not an exception.
	if t.State != "failed" && t.State != "needs_attention" && t.State != "cancelling" {
		return ErrConflict
	}
	// column is a fixed identifier chosen by the callers above, never input.
	q := `UPDATE tasks SET ` + column + `=CURRENT_TIMESTAMP WHERE id=?`
	if onlyUnacknowledged {
		q += ` AND acknowledged_at IS NULL`
	}
	if _, e = tx.Exec(q, id); e != nil {
		return e
	}
	return tx.Commit()
}

func (s *Store) AbandonTask(id string, confirmed bool) error {
	if !confirmed {
		return ErrInvalid
	}
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	t, e := getTask(tx, id)
	if e != nil {
		return e
	}
	if t.State != "needs_attention" {
		return ErrConflict
	}
	var children int
	if e = tx.QueryRow(`SELECT COUNT(*) FROM tasks WHERE parent_id=? AND state NOT IN('completed','failed','cancelled')`, id).Scan(&children); e != nil {
		return e
	}
	if children > 0 {
		return ErrConflict
	}
	_, e = tx.Exec(`UPDATE tasks SET state='failed',result=? WHERE id=?`, []byte(`{"code":"owner_abandoned","message":"Owner confirmed execution stopped; prior side effects may remain."}`), id)
	if e != nil {
		return e
	}
	if t.AssignmentID != "" {
		if _, e = tx.Exec(`UPDATE assignments SET terminal_state='failed',terminal_result=(SELECT result FROM tasks WHERE id=?) WHERE id=?`, id, t.AssignmentID); e != nil {
			return e
		}
	}
	if t.ParentID != "" {
		if _, e = tx.Exec(`UPDATE tasks SET state='running' WHERE id=? AND state='waiting_child' AND NOT EXISTS(SELECT 1 FROM tasks WHERE parent_id=? AND state NOT IN('completed','failed','cancelled'))`, t.ParentID, t.ParentID); e != nil {
			return e
		}
	}
	return tx.Commit()
}

// ClaimNext only claims durable work; a transport must actually send the assignment.
func (s *Store) ClaimNext(botID, runnerID string) (Assignment, error) {
	return s.claimNext(botID, runnerID, false)
}

// ClaimNextNonChat claims the oldest queued task for a bot that is NOT a chat
// turn Sun answers itself.
//
// A bot whose chat Sun answers locally can still receive non-chat work: a cron
// tick, a webhook event, a delegated child. That work needs an Earth and its
// tools, so it must stay dispatchable. Skipping the whole bot left it queued
// forever while local chat tried to answer it and failed it as an
// unreadable_turn.
func (s *Store) ClaimNextNonChat(botID, runnerID string) (Assignment, error) {
	return s.claimNext(botID, runnerID, true)
}

func (s *Store) claimNext(botID, runnerID string, nonChatOnly bool) (Assignment, error) {
	tx, e := s.db.Begin()
	if e != nil {
		return Assignment{}, e
	}
	defer tx.Rollback()
	query := `SELECT t.id FROM tasks t JOIN task_order o ON o.task_id=t.id WHERE t.bot_id=? AND t.state='queued'`
	if nonChatOnly {
		query += ` AND NOT (` + chatTurnShapeSQL + `)`
	}
	query += ` ORDER BY o.position LIMIT 1`
	var id string
	e = tx.QueryRow(query, botID).Scan(&id)
	if e == sql.ErrNoRows {
		return Assignment{}, ErrNotFound
	}
	if e != nil {
		return Assignment{}, e
	}
	a, e := claimTask(tx, id, runnerID)
	if errors.Is(e, ErrAdapterRequired) {
		// The task can never run, so it is failed with an actionable message rather
		// than left queued. The transaction is kept: rolling back would put the
		// task back and the dispatcher stops at the first error, wedging every
		// later turn of the bot.
		if ferr := s.failUnrunnable(tx, id, runnerID); ferr != nil {
			return Assignment{}, ferr
		}
		if cerr := tx.Commit(); cerr != nil {
			return Assignment{}, cerr
		}
		return Assignment{}, ErrNotFound
	}
	if e != nil {
		return a, e
	}
	return a, tx.Commit()
}

// ClaimNextForRunner claims the oldest queued task eligible for runnerID: a
// task pinned to runnerID (SendToEarth) or an unpinned task (any bot, including
// runner-less bots like the Worker). claimTask rejects wrong-runner pins and
// enforces per-bot FIFO, so ineligible candidates are skipped without breaking
// ordering. Returns ErrNotFound when nothing is claimable.
func (s *Store) ClaimNextForRunner(runnerID string, localBots ...string) (Assignment, error) {
	if runnerID == "" {
		return Assignment{}, ErrInvalid
	}
	tx, e := s.db.Begin()
	if e != nil {
		return Assignment{}, e
	}
	defer tx.Rollback()
	// A bot whose chat Sun answers itself is only withheld from its chat turns
	// here. Without this, its queued chat turn matches "target_runner_id IS NULL"
	// and an Earth claims it, producing a second, contradictory answer to a
	// message Sun is already answering. The withheld set is narrow on purpose:
	// a scheduled tick, a webhook event or any other non-chat task of the same
	// bot is Earth work. Excluding every task of a local bot left cron and
	// webhook work queued forever while local chat claimed it and failed it as
	// an unreadable turn. A task pinned to this runner is never withheld:
	// pinning is an explicit request for this machine.
	query := `SELECT t.id FROM tasks t JOIN task_order o ON o.task_id=t.id
		WHERE t.state='queued' AND (t.target_runner_id=? OR t.target_runner_id IS NULL)`
	args := []any{runnerID}
	if len(localBots) > 0 {
		placeholders := "?" + strings.Repeat(",?", len(localBots)-1)
		// Only top-level, unpinned CHAT turns are withheld from runners. Delegated
		// children are work the sender asked an Earth to do, and are routinely
		// unpinned because an unpinned child follows the bot's default runner. The
		// chat-shape predicate is what keeps cron/webhook events dispatchable:
		// they belong to the bot too, but Sun's local chat cannot run them.
		query += ` AND NOT (t.target_runner_id IS NULL AND COALESCE(t.parent_id,'')='' AND t.bot_id IN (` + placeholders + `) AND ` + chatTurnShapeSQL + `)`
		for _, id := range localBots {
			args = append(args, id)
		}
	}
	query += ` ORDER BY o.position`
	rows, e := tx.Query(query, args...)
	if e != nil {
		return Assignment{}, e
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return Assignment{}, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return Assignment{}, e
	}
	for _, id := range ids {
		a, err := claimTask(tx, id, runnerID)
		if err == nil {
			return a, tx.Commit()
		}
		if errors.Is(err, ErrAdapterRequired) {
			// Failed with an actionable message; keep going so one unrunnable task
			// does not hide the work behind it.
			if ferr := s.failUnrunnable(tx, id, runnerID); ferr != nil {
				return Assignment{}, ferr
			}
			continue
		}
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrDisabled) {
			continue
		}
		return Assignment{}, err
	}
	return Assignment{}, ErrNotFound
}

// AdmitChild records child identity before any dispatch and checks the complete wait graph.
// ChildAdmissionFence authorizes the parent scope, and TargetRunner optionally
// pins where the child runs (SendToEarth). The child may never be the sender.
type ChildAdmissionFence struct {
	RunnerID                  string
	AssignmentID, ExecutionID string
	Epoch                     int64
}

// ChildOptions carries the per-invocation runner target without changing the
// replay hash of the delegated input.
type ChildOptions struct {
	TargetRunnerID string
	// Async marks work the sender does not wait for. The sender's turn ends
	// immediately and its answer arrives later as a separate message, so the child
	// is not tied to a live parent turn: it is claimable once admitted, exactly as
	// a fire-and-forget job would be. This mirrors how a spawn-and-yield caller
	// behaves elsewhere -- the requester is not held open, and the child is not
	// gated on it.
	Async bool
}

func (s *Store) AdmitChild(parentID, targetID, operationID string, input []byte, opts ChildOptions, fences ...ChildAdmissionFence) (Task, error) {
	canonical, e := canonicalJSON(input)
	if e != nil || operationID == "" || len(operationID) > 256 {
		return Task{}, ErrInvalid
	}
	tx, e := s.db.Begin()
	if e != nil {
		return Task{}, e
	}
	defer tx.Rollback()
	if len(fences) > 1 {
		return Task{}, ErrInvalid
	}
	if len(fences) == 1 {
		f := fences[0]
		parent, err := getTask(tx, parentID)
		if err != nil {
			return Task{}, err
		}
		if parent.AssignmentID != f.AssignmentID || parent.Epoch != f.Epoch || parent.CancelRequested || (parent.State != "running" && parent.State != "waiting_child") {
			return Task{}, ErrConflict
		}
		var active int
		if f.RunnerID != "" {
			err = tx.QueryRow(`SELECT COUNT(*) FROM assignments a JOIN runners r ON r.id=a.runner_id JOIN bots b ON b.id=? WHERE a.id=? AND a.runner_id=? AND a.epoch=? AND r.revoked=0 AND b.enabled=1 AND b.deleted=0`, parent.BotID, f.AssignmentID, f.RunnerID, f.Epoch).Scan(&active)
		} else {
			err = tx.QueryRow(`SELECT COUNT(*) FROM gateway_executions g JOIN bots b ON b.id=g.bot_id WHERE g.execution_id=? AND g.assignment_id=? AND g.task_id=? AND g.epoch=? AND g.state='active' AND b.enabled=1 AND b.deleted=0`, f.ExecutionID, f.AssignmentID, parentID, f.Epoch).Scan(&active)
		}
		if err != nil {
			return Task{}, err
		}
		if active != 1 {
			return Task{}, ErrConflict
		}
	}
	hash := string(canonical) + "\x00" + targetID
	var oldID, oldHash string
	e = tx.QueryRow(`SELECT child_id,hash FROM task_dependencies WHERE parent_id=? AND operation_id=?`, parentID, operationID).Scan(&oldID, &oldHash)
	if e == nil {
		if hash != oldHash {
			return Task{}, ErrConflict
		}
		parent, err := getTask(tx, parentID)
		if err != nil {
			return Task{}, err
		}
		if parent.CancelRequested || terminal(parent.State) {
			return Task{}, ErrConflict
		}
		return getTask(tx, oldID)
	}
	if e != sql.ErrNoRows {
		return Task{}, e
	}
	parent, e := getTask(tx, parentID)
	if e != nil {
		return Task{}, e
	}
	if parent.CancelRequested {
		return Task{}, ErrConflict
	}
	// A waiting sender must still be live, because it is about to block on this
	// child. An async sender has already answered and ended its turn, so requiring
	// a live parent would make the very hand-off it asked for impossible.
	if !opts.Async && parent.State != "running" && parent.State != "waiting_child" {
		return Task{}, ErrConflict
	}
	var allowed int
	if e = tx.QueryRow(`SELECT COUNT(*) FROM contacts WHERE sender=? AND target=?`, parent.BotID, targetID).Scan(&allowed); e != nil {
		return Task{}, e
	}
	if allowed != 1 || parent.BotID == targetID {
		return Task{}, ErrInvalid
	}
	b, e := scanBot(tx.QueryRow(`SELECT `+botColumns+` FROM bots WHERE id=? AND deleted=0`, targetID))
	if e != nil {
		return Task{}, e
	}
	if !b.Enabled {
		return Task{}, ErrDisabled
	}
	if parent.BotID == targetID {
		// A bot can never delegate to itself; reject even a forged self-target.
		return Task{}, ErrInvalid
	}
	if opts.TargetRunnerID != "" {
		// The chosen Earth must exist and be usable, or the delegation is refused.
		var usable bool
		if e = tx.QueryRow(`SELECT COUNT(*) FROM runners WHERE id=? AND revoked=0`, opts.TargetRunnerID).Scan(&usable); e != nil {
			return Task{}, e
		}
		if !usable {
			return Task{}, ErrNotFound
		}
	}
	child := Task{ID: uuid.NewString(), BotID: targetID, State: "queued", Input: canonical, Snapshot: snapshot(b), ParentID: parent.ID, RootID: parent.RootID, TargetRunnerID: opts.TargetRunnerID}
	if _, e = tx.Exec(`INSERT INTO tasks(id,bot_id,input,snapshot,state,parent_id,root_id,target_runner_id) VALUES(?,?,?,?,?,?,?,NULLIF(?,''))`, child.ID, child.BotID, child.Input, child.Snapshot, child.State, child.ParentID, child.RootID, child.TargetRunnerID); e != nil {
		return Task{}, e
	}
	if _, e = tx.Exec(`INSERT INTO task_dependencies(parent_id,child_id,operation_id,hash,async) VALUES(?,?,?,?,?)`, parent.ID, child.ID, operationID, hash, opts.Async); e != nil {
		return Task{}, e
	}
	// Only a sender that is waiting needs to be marked as such. An async sender has
	// already moved on, so leaving it running keeps its own answer flowing and stops
	// the child from being gated on a turn that will never wait for it.
	if !opts.Async {
		if _, e = tx.Exec(`UPDATE tasks SET state='waiting_child' WHERE id=?`, parent.ID); e != nil {
			return Task{}, e
		}
	}
	cycle, e := hasWaitCycle(tx)
	if e != nil {
		return Task{}, e
	}
	if cycle {
		return Task{}, ErrConflict
	}
	if e = tx.Commit(); e != nil {
		return Task{}, e
	}
	return s.GetTask(child.ID)
}
func hasWaitCycle(tx *sql.Tx) (bool, error) {
	rows, e := tx.Query(`SELECT p.id,c.id FROM task_dependencies d JOIN tasks p ON p.id=d.parent_id JOIN tasks c ON c.id=d.child_id WHERE p.state NOT IN('completed','failed','cancelled') AND c.state NOT IN('completed','failed','cancelled') UNION SELECT q.id,b.id FROM tasks q JOIN task_order qo ON qo.task_id=q.id JOIN tasks b ON b.bot_id=q.bot_id AND b.id<>q.id JOIN task_order bo ON bo.task_id=b.id WHERE q.state='queued' AND (b.state IN('dispatching','running','waiting_child','cancelling','needs_attention') OR (b.state='queued' AND bo.position<qo.position))`)
	if e != nil {
		return false, e
	}
	defer rows.Close()
	edges := map[string][]string{}
	for rows.Next() {
		var a, b string
		if e = rows.Scan(&a, &b); e != nil {
			return false, e
		}
		edges[a] = append(edges[a], b)
	}
	if e = rows.Err(); e != nil {
		return false, e
	}
	color := map[string]int{}
	var visit func(string) bool
	visit = func(n string) bool {
		if color[n] == 1 {
			return true
		}
		if color[n] == 2 {
			return false
		}
		color[n] = 1
		for _, v := range edges[n] {
			if visit(v) {
				return true
			}
		}
		color[n] = 2
		return false
	}
	for n := range edges {
		if visit(n) {
			return true, nil
		}
	}
	return false, nil
}
