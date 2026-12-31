package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"tresorbot/internal/contracts"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func botTest(t *testing.T, s *Store, alias string) Bot {
	t.Helper()
	// An adapter is named so this bot can be dispatched to an Earth. A bot with no
	// agent runtime is refused at claim time, which is the behaviour the
	// runtime-switch feature introduced.
	b, err := s.CreateBot(Bot{Alias: alias, Name: alias, Adapter: "pi", Enabled: true, Workspace: "workspace", Instructions: "original"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func TestBotsContactsAndSnapshots(t *testing.T) {
	s := openTest(t)
	a := botTest(t, s, "bot/a")
	b := botTest(t, s, "bot/b")
	must(t, s.ReplaceContacts(a.ID, []Contact{{b.ID, "research"}}))
	reverse, err := s.ListContacts(b.ID)
	must(t, err)
	if len(reverse) != 0 {
		t.Fatal("contact became reciprocal")
	}
	if !errors.Is(s.ReplaceContacts(a.ID, []Contact{{b.ID, "one"}, {b.ID, "two"}}), ErrInvalid) {
		t.Fatal("duplicate accepted")
	}
	if !errors.Is(s.ReplaceContacts(a.ID, []Contact{{uuid.NewString(), "bad"}}), ErrNotFound) {
		t.Fatal("missing accepted")
	}
	cs, err := s.ListContacts(a.ID)
	must(t, err)
	// Replacement is atomic: the failed duplicate/missing attempts above must
	// not have corrupted state. The explicit "research" contact survives, and
	// the always-present built-in Worker contact is preserved alongside it.
	research := 0
	for _, c := range cs {
		if c.Target == b.ID && c.Description == "research" {
			research++
		}
	}
	if research != 1 {
		t.Fatal("replacement not atomic", cs)
	}
	task, fresh, err := s.AdmitTask(a.ID, "owner", "key", []byte(`{"b":2,"a":1}`))
	must(t, err)
	if !fresh {
		t.Fatal("not new")
	}
	again, fresh, err := s.AdmitTask(a.ID, "owner", "key", []byte(`{ "a":1,"b":2 }`))
	must(t, err)
	if fresh || again.ID != task.ID {
		t.Fatal("not idempotent")
	}
	_, _, err = s.AdmitTask(a.ID, "owner", "key", []byte(`{"a":2}`))
	if !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	text := "changed"
	updated, err := s.UpdateBot(a.ID, a.Revision, BotPatch{Instructions: &text})
	must(t, err)
	if updated.Revision != 2 {
		t.Fatal(updated)
	}
	_, err = s.UpdateBot(a.ID, 1, BotPatch{})
	if !errors.Is(err, ErrConflict) {
		t.Fatal("revision accepted")
	}
	var original Bot
	must(t, json.Unmarshal(task.Snapshot, &original))
	if original.Instructions != "original" {
		t.Fatal("snapshot changed")
	}
	if !errors.Is(s.DeleteBot(a.ID), ErrConflict) {
		t.Fatal("deleted queued bot")
	}
	must(t, s.CancelTask(task.ID))
	must(t, s.DeleteBot(a.ID))
	if _, err = s.GetTask(task.ID); err != nil {
		t.Fatal("lost task", err)
	}
	if _, err = s.GetBot(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = s.CreateBot(Bot{Alias: a.Alias, Name: "reuse", Enabled: true}); err == nil {
		t.Fatal("reused retired identity")
	}
}

// fakeRunner drives the same durable assignment/report boundary future Earth will use.
type fakeRunner struct {
	s   *Store
	a   Assignment
	seq int64
}

func (f *fakeRunner) event(t *testing.T, kind, payload string) Report {
	t.Helper()
	f.seq++
	r := Report{f.a.ID, f.a.RunnerID, f.a.Epoch, uuid.NewString(), f.seq, kind, json.RawMessage(payload)}
	must(t, f.s.RecordEvent(r))
	return r
}
func TestFakeRunnerRecoveryAndDedup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(path)
	must(t, err)
	defer func() { s.Close() }()
	b := botTest(t, s, "bot/run")
	runner, err := s.CreateRunner("fake")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{"prompt":"hello"}`))
	must(t, err)
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	duplicate, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	if duplicate.ID != a.ID {
		t.Fatal("duplicate dispatch")
	}
	must(t, s.Accept(a))
	must(t, s.Accept(a))
	fake := fakeRunner{s: s, a: a}
	progress := fake.event(t, "progress", `{"text":"started"}`)
	must(t, s.RecordEvent(progress))
	gap := progress
	gap.EventID = uuid.NewString()
	gap.Sequence = 3
	if !errors.Is(s.RecordEvent(gap), ErrConflict) {
		t.Fatal("gap accepted")
	}
	stale := a
	stale.Epoch++
	if !errors.Is(s.Accept(stale), ErrConflict) {
		t.Fatal("stale accepted")
	}
	bad := progress
	bad.Payload = json.RawMessage(`{"text":"changed"}`)
	if !errors.Is(s.RecordEvent(bad), ErrConflict) {
		t.Fatal("conflicting duplicate")
	}
	must(t, s.SetTaskState(task.ID, "running", "needs_attention"))
	must(t, s.Close())
	s, err = Open(path)
	must(t, err)
	fake.s = s
	got, err := s.GetTask(task.ID)
	must(t, err)
	if got.State != "needs_attention" {
		t.Fatal(got)
	}
	if _, err = s.ClaimTask(task.ID, runner); !errors.Is(err, ErrConflict) {
		t.Fatal("uncertain restart retried")
	}
	terminal := fake.event(t, "terminal", `{"state":"completed","result":{"text":"done"}}`)
	must(t, s.RecordEvent(terminal))
	must(t, s.Close())
	s, err = Open(path)
	must(t, err)
	must(t, s.RecordEvent(terminal))
	got, err = s.GetTask(task.ID)
	must(t, err)
	if got.State != "completed" || string(got.Result) != `{"text":"done"}` {
		t.Fatal(got)
	}
	n, err := s.EventCount(task.ID)
	must(t, err)
	if n != 2 {
		t.Fatal(n)
	}
}
func TestConcurrentClaimsAcrossConnections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	must(t, err)
	defer s.Close()
	other, err := Open(path)
	must(t, err)
	defer other.Close()
	b := botTest(t, s, "bot/concurrent")
	runner, err := s.CreateRunner("fake")
	must(t, err)
	tasks := make([]Task, 2)
	for i := range tasks {
		tasks[i], _, err = s.AdmitTask(b.ID, "", "", []byte(`{}`))
		must(t, err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i, db := range []*Store{s, other} {
		wg.Add(1)
		go func(i int, db *Store) { defer wg.Done(); _, err := db.ClaimTask(tasks[i].ID, runner); errs <- err }(i, db)
	}
	wg.Wait()
	close(errs)
	wins := 0
	for err := range errs {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatal("slot claims", wins)
	}
}
func TestCancellationAndSlotRetention(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/cancel")
	runner, err := s.CreateRunner("runner")
	must(t, err)
	first, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	second, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	a, err := s.ClaimTask(first.ID, runner)
	must(t, err)
	must(t, s.CancelTask(first.ID))
	must(t, s.Accept(a))
	if _, err = s.ClaimTask(second.ID, runner); !errors.Is(err, ErrConflict) {
		t.Fatal("released cancellation slot")
	}
	fake := fakeRunner{s: s, a: a}
	fake.event(t, "terminal", `{"state":"cancelled","result":{"reason":"confirmed stopped"}}`)
	if _, err = s.ClaimTask(second.ID, runner); err != nil {
		t.Fatal("slot not released", err)
	}
	no := false
	_, err = s.UpdateBot(b.ID, b.Revision, BotPatch{Enabled: &no})
	must(t, err)
	if _, _, err = s.AdmitTask(b.ID, "", "", []byte(`{}`)); !errors.Is(err, ErrDisabled) {
		t.Fatal("disabled admitted")
	}
	got, err := s.GetTask(second.ID)
	must(t, err)
	if got.State != "dispatching" {
		t.Fatal("disable cancelled task")
	}
	if err = s.SetTaskState(second.ID, "dispatching", "completed"); !errors.Is(err, ErrInvalid) {
		t.Fatal("unconfirmed completion")
	}
}
func TestTerminalRollbackAndRunnerFencing(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/fencing")
	runner, err := s.CreateRunner("owner")
	must(t, err)
	other, err := s.CreateRunner("other")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	r := Report{AssignmentID: a.ID, RunnerID: other, Epoch: a.Epoch, EventID: uuid.NewString(), Sequence: 1, Kind: "terminal", Payload: json.RawMessage(`{"state":"completed","result":"bad"}`)}
	if !errors.Is(s.RecordEvent(r), ErrConflict) {
		t.Fatal("wrong runner accepted")
	}
	r.RunnerID = runner
	if err = s.RecordEvent(r); err == nil {
		t.Fatal("unaccepted success")
	}
	must(t, s.Accept(a))
	must(t, s.SetTaskState(task.ID, "running", "waiting_child"))
	if err = s.RecordEvent(r); err == nil {
		t.Fatal("waiting child completed")
	}
	must(t, s.SetTaskState(task.ID, "waiting_child", "running"))
	// Force event persistence to fail after task/assignment updates: both must roll back.
	_, err = s.db.Exec(`CREATE TRIGGER reject_terminal BEFORE INSERT ON task_events BEGIN SELECT RAISE(ABORT,'injected failure'); END`)
	must(t, err)
	if err = s.RecordEvent(r); err == nil {
		t.Fatal("injected write succeeded")
	}
	got, err := s.GetTask(task.ID)
	must(t, err)
	if got.State != "running" || len(got.Result) != 0 {
		t.Fatal("partial terminal write", got)
	}
	_, err = s.db.Exec(`DROP TRIGGER reject_terminal`)
	must(t, err)
	r.Payload = json.RawMessage(`{"state":"failed","result":{"code":"runner_exit"}}`)
	must(t, s.RecordEvent(r))
}

func TestRevocationDoesNotRedispatchOrLoseEvidence(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/revoke")
	runner, err := s.CreateRunner("runner")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	must(t, s.RevokeRunner(runner))
	if _, err = s.ClaimTask(task.ID, runner); !errors.Is(err, ErrDisabled) {
		t.Fatal("revoked redispatch", err)
	}
	// Persisting already-authenticated reconciliation evidence remains possible;
	// the future connection layer owns runner credential admission.
	must(t, s.CancelTask(task.ID))
	f := fakeRunner{s: s, a: a}
	f.event(t, "terminal", `{"state":"cancelled","result":"termination confirmed"}`)
}

func TestDispatchFailureAndRevokedRunner(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/start-failure")
	runner, err := s.CreateRunner("runner")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	f := fakeRunner{s: s, a: a}
	terminal := f.event(t, "terminal", `{"state":"failed","result":{"code":"start_failed"}}`)
	events, err := s.ListEvents(task.ID)
	must(t, err)
	if len(events) != 1 || events[0].EventID != terminal.EventID {
		t.Fatal(events)
	}
	must(t, s.RevokeRunner(runner))
	next, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	if _, err = s.ClaimTask(next.ID, runner); !errors.Is(err, ErrDisabled) {
		t.Fatal("revoked runner claimed", err)
	}
}

func TestClaimUsesAdmittedRunnerSnapshot(t *testing.T) {
	s := openTest(t)
	first, err := s.CreateRunner("first")
	must(t, err)
	second, err := s.CreateRunner("second")
	must(t, err)
	b, err := s.CreateBot(Bot{Alias: "bot/pinned", Name: "Pinned", RunnerID: first, Workspace: t.TempDir(), Adapter: "pi", Enabled: true})
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	_, err = s.UpdateBot(b.ID, b.Revision, BotPatch{RunnerID: &second})
	must(t, err)
	if _, err = s.ClaimTask(task.ID, second); !errors.Is(err, ErrConflict) {
		t.Fatal("queued config changed", err)
	}
	if _, err = s.ClaimTask(task.ID, first); err != nil {
		t.Fatal(err)
	}
}

func TestCRUDValidationAndNoKeyAdmission(t *testing.T) {
	s := openTest(t)
	if _, err := s.CreateBot(Bot{Alias: "bad alias", Name: "bad"}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	b := botTest(t, s, "bot/crud")
	list, err := s.ListBots()
	must(t, err)
	if len(list) != 1 || list[0].ID != b.ID {
		t.Fatal(list)
	}
	clear := ""
	no := false
	b, err = s.UpdateBot(b.ID, b.Revision, BotPatch{Instructions: &clear, SharedWrite: &no})
	must(t, err)
	if b.Instructions != "" {
		t.Fatal("explicit clear failed")
	}
	if !errors.Is(s.ReplaceContacts(b.ID, []Contact{{b.ID, "self"}}), ErrInvalid) {
		t.Fatal("self contact")
	}
	a, _, err := s.AdmitTask(b.ID, "", "", []byte(`{"x":1}`))
	must(t, err)
	c, _, err := s.AdmitTask(b.ID, "", "", []byte(`{"x":1}`))
	must(t, err)
	if a.ID == c.ID {
		t.Fatal("unkeyed requests deduplicated")
	}
	if _, _, err = s.AdmitTask(b.ID, "", "", []byte(`{} trailing`)); !errors.Is(err, ErrInvalid) {
		t.Fatal("bad JSON accepted")
	}
	must(t, s.CancelTask(a.ID))
	must(t, s.CancelTask(c.ID))
	must(t, s.DeleteBot(b.ID))
	list, err = s.ListBots()
	must(t, err)
	if len(list) != 0 {
		t.Fatal(list)
	}
}

func TestExecutionUncertainRetainsAssignmentUntilAuthoritativeTerminal(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/uncertain")
	runner, err := s.CreateRunner("runner")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	must(t, s.Accept(a))
	event := Report{AssignmentID: a.ID, RunnerID: runner, Epoch: a.Epoch, EventID: uuid.NewString(), Sequence: 1, Kind: "execution_uncertain", Payload: json.RawMessage(`{"reason":"executor_failed_after_start"}`)}
	must(t, s.RecordEvent(event))
	must(t, s.RecordEvent(event))
	got, err := s.GetTask(task.ID)
	must(t, err)
	if got.State != "needs_attention" || got.AssignmentID != a.ID {
		t.Fatal(got)
	}
	if _, err = s.ClaimTask(task.ID, runner); !errors.Is(err, ErrConflict) {
		t.Fatal("uncertain task released bot slot", err)
	}
	stale := event
	stale.Epoch++
	if err = s.RecordEvent(stale); !errors.Is(err, ErrConflict) {
		t.Fatal("stale uncertainty accepted", err)
	}
	must(t, s.CancelTask(task.ID))
	got, err = s.GetTask(task.ID)
	must(t, err)
	if got.State != "needs_attention" || !got.CancelRequested {
		t.Fatal("cancellation state not preserved", got)
	}
	terminal := contracts.Terminal{RunnerRecord: contracts.RunnerRecord{Version: 1, Type: "terminal", ID: uuid.NewString(), RunnerID: runner, AssignmentID: a.ID, Epoch: a.Epoch}, State: contracts.Failed, Error: &contracts.Error{Code: "execution_failed", Message: "execution ended"}}
	must(t, s.RecordTerminal(terminal, 2))
	got, err = s.GetTask(task.ID)
	must(t, err)
	if got.State != "failed" {
		t.Fatal("authoritative terminal did not settle uncertain task", got)
	}
}

func TestExecutionUncertainRejectsMalformedPayload(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/uncertain-payload")
	runner, err := s.CreateRunner("runner")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	must(t, s.Accept(a))
	r := Report{AssignmentID: a.ID, RunnerID: runner, Epoch: a.Epoch, EventID: uuid.NewString(), Sequence: 1, Kind: "execution_uncertain", Payload: json.RawMessage(`{"reason":"unsafe"}`)}
	if err = s.RecordEvent(r); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestTypedProgressAndAcceptance(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/progress")
	runner, err := s.CreateRunner("runner")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	header := contracts.RunnerRecord{Version: 1, Type: "accepted", ID: uuid.NewString(), RunnerID: runner, AssignmentID: a.ID, Epoch: a.Epoch}
	must(t, s.AcceptRecord(contracts.Accepted{RunnerRecord: header, Accepted: true}))
	header.Type = "event"
	header.ID = uuid.NewString()
	event := contracts.Event{RunnerRecord: header, Sequence: 1, EventID: uuid.NewString(), Kind: "progress", Payload: json.RawMessage(`{"text":"working"}`)}
	must(t, s.AppendRunnerEvent(event))
	must(t, s.AppendRunnerEvent(event))
	event.Kind = "terminal"
	if err = s.AppendRunnerEvent(event); !errors.Is(err, ErrInvalid) {
		t.Fatal("terminal bypass", err)
	}
}

func TestTypedTerminalContractPersistsFailure(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/wire")
	runner, err := s.CreateRunner("runner")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "", "", []byte(`{}`))
	must(t, err)
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	record := contracts.Terminal{RunnerRecord: contracts.RunnerRecord{Version: 1, Type: "terminal", ID: uuid.NewString(), RunnerID: runner, AssignmentID: a.ID, Epoch: a.Epoch}, State: contracts.Failed, Error: &contracts.Error{Code: "start_failed", Message: "process unavailable"}}
	must(t, s.RecordTerminal(record, 1))
	must(t, s.RecordTerminal(record, 1))
	got, err := s.GetTask(task.ID)
	must(t, err)
	var domain contracts.Error
	must(t, json.Unmarshal(got.Result, &domain))
	if domain.Code != "start_failed" || got.State != "failed" {
		t.Fatal(got)
	}
}

func TestInputBounds(t *testing.T) {
	s := openTest(t)
	b := botTest(t, s, "bot/bounds")
	oversized := strings.Repeat("x", 65537)
	if _, err := s.UpdateBot(b.ID, b.Revision, BotPatch{Instructions: &oversized}); !errors.Is(err, ErrInvalid) {
		t.Fatal("instructions bound", err)
	}
	if err := s.ReplaceContacts(b.ID, make([]Contact, 257)); !errors.Is(err, ErrInvalid) {
		t.Fatal("contacts bound", err)
	}
	if _, _, err := s.AdmitTask(b.ID, "", "", []byte(`"`+strings.Repeat("x", 16<<20)+`"`)); !errors.Is(err, ErrInvalid) {
		t.Fatal("input bound", err)
	}
}

func TestRestartAtAdmissionDispatchCancellationBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boundaries.db")
	s, err := Open(path)
	must(t, err)
	defer func() { s.Close() }()
	b := botTest(t, s, "bot/boundary")
	runner, err := s.CreateRunner("runner")
	must(t, err)
	task, _, err := s.AdmitTask(b.ID, "owner", "stable", []byte(`{"prompt":"work"}`))
	must(t, err)
	reopen := func() { must(t, s.Close()); s, err = Open(path); must(t, err) }
	reopen()
	got, err := s.GetTask(task.ID)
	must(t, err)
	if got.State != "queued" {
		t.Fatal(got)
	}
	again, fresh, err := s.AdmitTask(b.ID, "owner", "stable", task.Input)
	must(t, err)
	if fresh || again.ID != task.ID {
		t.Fatal("lost admission identity")
	}
	a, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	reopen()
	duplicate, err := s.ClaimTask(task.ID, runner)
	must(t, err)
	if duplicate.ID != a.ID {
		t.Fatal("lost dispatch identity")
	}
	must(t, s.CancelTask(task.ID))
	reopen()
	got, err = s.GetTask(task.ID)
	must(t, err)
	if got.State != "cancelling" || !got.CancelRequested {
		t.Fatal("lost cancellation", got)
	}
	f := fakeRunner{s: s, a: a}
	f.event(t, "terminal", `{"state":"cancelled","result":"stopped"}`)
	again, fresh, err = s.AdmitTask(b.ID, "owner", "stable", task.Input)
	must(t, err)
	if fresh || again.ID != task.ID || again.State != "cancelled" {
		t.Fatal("retry must return retained outcome, not repeat work")
	}
}

func TestConcurrentOptimisticUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "updates.db")
	s, err := Open(path)
	must(t, err)
	defer s.Close()
	other, err := Open(path)
	must(t, err)
	defer other.Close()
	b := botTest(t, s, "bot/update")
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i, db := range []*Store{s, other} {
		wg.Add(1)
		go func(i int, db *Store) {
			defer wg.Done()
			name := []string{"one", "two"}[i]
			_, err := db.UpdateBot(b.ID, b.Revision, BotPatch{Name: &name})
			results <- err
		}(i, db)
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatal("lost revision guard", wins)
	}
}

func TestMigrationAndForeignKeys(t *testing.T) {
	s := openTest(t)
	must(t, s.migrate())
	_, err := s.db.Exec(`INSERT INTO contacts VALUES('missing','other','')`)
	if err == nil {
		t.Fatal("foreign keys off")
	}
	var version int
	must(t, s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version))
	if version != supportedSchema {
		t.Fatal(version)
	}
	_, err = s.db.Exec(`INSERT INTO schema_migrations VALUES(99)`)
	must(t, err)
	if err = s.migrate(); err == nil {
		t.Fatal("future schema accepted")
	}
}

func TestRecordConversationTurnIsHistoryWithoutAnExecution(t *testing.T) {
	s := openTest(t)
	bot := botTest(t, s, "helper")
	input := []byte(`{"chat":{"model":"helper","messages":[{"role":"user","content":"hi"}],"stream":false}}`)
	result := []byte(`{"text":"hello there","reasoning":"thought","model":"helper","provider":"Tresor"}`)

	// A reported turn is history at once: no queue slot, no runner, no events.
	first, err := s.RecordConversationTurn(bot.ID, "client-session", input, result)
	must(t, err)
	if first.State != "completed" {
		t.Fatalf("state = %q, want completed", first.State)
	}
	if !isChatTurn(first.Input) {
		t.Fatal("reported turn is not a chat task")
	}
	var events int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM owner_events WHERE task_id=? AND kind='progress'`, first.ID).Scan(&events))
	if events != 0 {
		t.Fatalf("reported turn wrote %d progress events", events)
	}
	var conversationID, sessionID string
	must(t, s.db.QueryRow(`SELECT json_extract(input,'$.conversation_id'),json_extract(input,'$.session_id') FROM tasks WHERE id=?`, first.ID).Scan(&conversationID, &sessionID))
	if conversationID == "" || sessionID != NormalizeConversationKey("client-session") {
		t.Fatalf("conversation=%q session=%q", conversationID, sessionID)
	}

	// The same words again are a new turn, not a conflict: a regeneration or
	// a truncated branch re-sent must be accepted.
	second, err := s.RecordConversationTurn(bot.ID, "client-session",
		[]byte(`{"chat":{"model":"helper","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello there"},{"role":"user","content":"hi"}],"stream":false}}`),
		result)
	must(t, err)
	if second.ID == first.ID || second.State != "completed" {
		t.Fatalf("second turn id=%q state=%q", second.ID, second.State)
	}
	var secondConversation string
	must(t, s.db.QueryRow(`SELECT json_extract(input,'$.conversation_id') FROM tasks WHERE id=?`, second.ID).Scan(&secondConversation))
	if secondConversation != conversationID {
		t.Fatalf("second turn opened conversation %q, want %q", secondConversation, conversationID)
	}

	// Both turns are in the owner's chat listing: a sync sees the conversation.
	tasks, err := s.ListTasks(bot.ID, 50, 0)
	must(t, err)
	seen := 0
	for _, task := range tasks {
		if task.ID == first.ID || task.ID == second.ID {
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("listed %d of 2 reported turns", seen)
	}

	// Reporting under the conversation id itself continues the same branch,
	// not a second one.
	third, err := s.RecordConversationTurn(bot.ID, conversationID, input, result)
	must(t, err)
	var thirdConversation string
	must(t, s.db.QueryRow(`SELECT json_extract(input,'$.conversation_id') FROM tasks WHERE id=?`, third.ID).Scan(&thirdConversation))
	if thirdConversation != conversationID {
		t.Fatalf("third turn opened conversation %q, want %q", thirdConversation, conversationID)
	}
	// ...and it did not take the single active slot, so the bot can still run.
	var active int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE bot_id=? AND state IN('dispatching','running','waiting_child','cancelling','needs_attention')`, bot.ID).Scan(&active))
	if active != 0 {
		t.Fatalf("reported turns occupy %d active slots", active)
	}
}

func TestRecordConversationTurnRejectsNonChatInput(t *testing.T) {
	s := openTest(t)
	bot := botTest(t, s, "helper")
	if _, err := s.RecordConversationTurn(bot.ID, "client-session",
		[]byte(`{"text":"not a chat"}`), []byte(`{"text":"x"}`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("non-chat input: %v", err)
	}
	if _, err := s.RecordConversationTurn(bot.ID, "client-session",
		[]byte(`{"chat":{"messages":[{"role":"user","content":"hi"}]}}`), []byte(`not json`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid result: %v", err)
	}
}

func TestDeleteConversationFencesItsBranch(t *testing.T) {
	s := openTest(t)
	bot := botTest(t, s, "helper")
	firstInput := []byte(`{"chat":{"model":"helper","messages":[{"role":"user","content":"hi"}],"stream":false}}`)
	secondInput := []byte(`{"chat":{"model":"helper","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"again"}],"stream":false}}`)

	first, admitted, err := s.AdmitConversationTask(bot.ID, "test", "", "client-session", firstInput)
	must(t, err)
	if !admitted {
		t.Fatal("first turn not admitted")
	}
	// Settle the turn so the conversation accepts a second one.
	if _, err = s.db.Exec(`UPDATE tasks SET state='completed', result='{"text":"hello"}' WHERE id=?`, first.ID); err != nil {
		t.Fatal(err)
	}
	second, _, err := s.AdmitConversationTask(bot.ID, "test", "", "client-session", secondInput)
	must(t, err)
	var conversationID string
	must(t, s.db.QueryRow(`SELECT json_extract(input,'$.conversation_id') FROM tasks WHERE id=?`, second.ID).Scan(&conversationID))

	// Deleting by the hashed session id resolves to the conversation id a sync
	// groups tasks by, and fences the branch at the tip around at the time.
	key, err := s.DeleteConversationKey(NormalizeConversationKey("client-session"))
	must(t, err)
	if key != conversationID {
		t.Fatalf("tombstone keyed %q, want conversation id %q", key, conversationID)
	}
	tombstones, err := s.ConversationTombstones()
	must(t, err)
	if len(tombstones) != 1 {
		t.Fatalf("want 1 tombstone, got %+v", tombstones)
	}
	if tombstones[0].Position != second.QueueOrder {
		t.Fatalf("fence = %d, want branch tip %d", tombstones[0].Position, second.QueueOrder)
	}
	if tombstones[0].Session != NormalizeConversationKey("client-session") {
		t.Fatalf("tombstone session = %q", tombstones[0].Session)
	}
}

func TestMatchBotAliasToleratesOptionalBotPrefix(t *testing.T) {
	s := openTest(t)
	bare, err := s.CreateBot(Bot{Alias: "murasame", Name: "Murasame", Enabled: true})
	must(t, err)
	prefixed, err := s.CreateBot(Bot{Alias: "bot/personal", Name: "Personal", Enabled: true})
	must(t, err)

	// Either spelling resolves the bot, so a gateway that forwards the other one
	// still reaches it instead of passing the request through with no tools.
	for _, requested := range []string{"murasame", "bot/murasame"} {
		got, err := s.BotByAliasOrSpelling(requested)
		must(t, err)
		if got.ID != bare.ID {
			t.Fatalf("requested %q resolved %q, want murasame", requested, got.Alias)
		}
	}
	for _, requested := range []string{"bot/personal", "personal"} {
		got, err := s.BotByAliasOrSpelling(requested)
		must(t, err)
		if got.ID != prefixed.ID {
			t.Fatalf("requested %q resolved %q, want bot/personal", requested, got.Alias)
		}
	}
	if _, err = s.BotByAliasOrSpelling("helper"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown model: %v", err)
	}
}

func TestMatchBotAliasPrefersExactAndReportsAmbiguity(t *testing.T) {
	bots := []Bot{{ID: "1", Alias: "bot/x"}, {ID: "2", Alias: "x"}}
	got, count := MatchBotAlias(bots, "bot/x")
	if count != 1 || got.ID != "1" {
		t.Fatalf("exact spelling: %+v count=%d", got, count)
	}
	got, count = MatchBotAlias(bots, "x")
	if count != 1 || got.ID != "2" {
		t.Fatalf("bare spelling: %+v count=%d", got, count)
	}
	// Two bots can only both match when neither is the requested spelling.
	loose := []Bot{{ID: "1", Alias: "bot/x"}, {ID: "2", Alias: "bot/x2"}}
	if _, count = MatchBotAlias(loose, "x"); count != 1 {
		t.Fatalf("expected one match, got %d", count)
	}
	if _, count = MatchBotAlias([]Bot{{ID: "1", Alias: "bot/x"}, {ID: "2", Alias: "x"}}, ""); count != 0 {
		t.Fatalf("empty request matched %d bots", count)
	}
}

// openChannelTest opens a store with the channel-side tables and one channel
// holding two ordinary bots.
func openChannelTest(t *testing.T) (channelFixture, *Store) {
	t.Helper()
	s := openTest(t)
	must(t, s.InitChannelSchema())
	reader, err := s.CreateBot(Bot{Alias: "bot/reader", Name: "Reader", Adapter: "pi", Enabled: true})
	must(t, err)
	writer, err := s.CreateBot(Bot{Alias: "bot/writer", Name: "Writer", Adapter: "pi", Enabled: true})
	must(t, err)
	channel, err := s.CreateChannel("Room", "", []string{reader.ID, writer.ID})
	must(t, err)
	return channelFixture{channel: channel, reader: reader, writer: writer}, s
}

type channelFixture struct {
	channel Channel
	reader  Bot
	writer  Bot
}

// backdateRound pretends a round has shown no sign of life since when, which is
// exactly what a liveness sweep sees: updated_at is stamped on a claim and on
// every member advance, so silence is what distinguishes a dead round.
func (s *Store) backdateRound(id, when string) error {
	_, err := s.db.Exec(`UPDATE channel_rounds SET created_at=?,updated_at=? WHERE id=?`, when, when, id)
	return err
}

func TestChannelRostersRefuseTheBuiltInWorker(t *testing.T) {
	fixture, s := openChannelTest(t)
	workerID, err := s.EnsureWorker()
	must(t, err)

	// The Worker exists to run tasks other bots delegate to it. It has no
	// memory and no routable alias of its own, so it cannot be asked to speak
	// in a room and must not be accepted onto a roster.
	if _, err = s.CreateChannel("With worker", "", []string{fixture.reader.ID, workerID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("CreateChannel accepted the Worker: %v", err)
	}
	if _, err = s.SetChannelMembers(fixture.channel.ID, []string{workerID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("SetChannelMembers accepted the Worker: %v", err)
	}
	// The rejection is atomic: a roster that names the Worker stays as it was.
	kept, err := s.GetChannel(fixture.channel.ID)
	must(t, err)
	if len(kept.MemberIDs) != 2 {
		t.Fatalf("rejected roster edit changed the members: %v", kept.MemberIDs)
	}
	// Ordinary bots still work, so the failure is about the Worker and not
	// about the roster path in general.
	if _, err = s.SetChannelMembers(fixture.channel.ID, []string{fixture.reader.ID, fixture.writer.ID}); err != nil {
		t.Fatalf("ordinary roster rejected: %v", err)
	}
}

func TestStaleRoundSweepsOnlyQuietRunningRounds(t *testing.T) {
	fixture, s := openChannelTest(t)
	topic, err := s.CreateTopic(fixture.channel.ID, "General")
	must(t, err)

	// One round has been claimed and never advanced: the worker that took it is
	// gone, and nothing else would settle it.
	wedged, err := s.EnqueueRound(topic.ID)
	must(t, err)
	_, err = s.ClaimRound(wedged.ID)
	must(t, err)
	must(t, s.backdateRound(wedged.ID, "2020-01-01T00:00:00Z"))

	// A round behind it is only queued — it waits its turn behind the topic's
	// running round, which can legitimately take a long time. Even an old one
	// must not be swept: it is nobody's job to claim it yet.
	queued, err := s.EnqueueRound(topic.ID)
	must(t, err)
	must(t, s.backdateRound(queued.ID, "2020-01-01T00:00:00Z"))

	// A freshly claimed round on another topic is mid-answer, with a slow
	// member still working. Silence is normal here, so the sweep must leave it.
	elsewhere, err := s.CreateTopic(fixture.channel.ID, "Other")
	must(t, err)
	live, err := s.EnqueueRound(elsewhere.ID)
	must(t, err)
	_, err = s.ClaimRound(live.ID)
	must(t, err)

	must(t, s.FailStaleRoundsOlderThan(40*time.Minute))

	rounds, err := s.ListRounds(topic.ID)
	must(t, err)
	if len(rounds) != 2 {
		t.Fatalf("expected both rounds, got %d", len(rounds))
	}
	if rounds[0].ID != wedged.ID || rounds[0].State != "failed" {
		t.Fatalf("quiet running round not settled: %+v", rounds[0])
	}
	if rounds[1].ID != queued.ID || rounds[1].State != "queued" {
		t.Fatalf("queued round was swept: %+v", rounds[1])
	}
	liveRounds, err := s.ListRounds(elsewhere.ID)
	must(t, err)
	if len(liveRounds) != 1 || liveRounds[0].State != "running" {
		t.Fatalf("a live round was cut off: %+v", liveRounds)
	}

	// The room is told, so the owner is not left waiting on an answer that is
	// not coming, and the topic stays active only because of the round that
	// really is still owed an answer.
	messages, err := s.ListChannelMessages(topic.ID, 0, 100)
	must(t, err)
	if len(messages) != 1 || messages[0].AuthorKind != "note" || messages[0].RoundID != wedged.ID {
		t.Fatalf("no note for the settled round: %+v", messages)
	}
	active, err := s.ActiveRoundForTopic(topic.ID)
	must(t, err)
	if !active {
		t.Fatal("the still-queued round should keep the topic active")
	}

	// Settling the wedge frees the topic, so the round behind it can be claimed
	// — that is the whole recovery.
	next, err := s.NextQueuedRound()
	must(t, err)
	if next.ID != queued.ID {
		t.Fatalf("the round behind the wedge was not freed: got %s, want %s", next.ID, queued.ID)
	}

	// A second sweep finds nothing new: settled rounds are not re-noted.
	must(t, s.FailStaleRoundsOlderThan(40*time.Minute))
	messages, err = s.ListChannelMessages(topic.ID, 0, 100)
	must(t, err)
	if len(messages) != 1 {
		t.Fatalf("settled round noted twice: %+v", messages)
	}
}

func TestFailStaleRoundsRejectsANonPositiveWindow(t *testing.T) {
	_, s := openChannelTest(t)
	if err := s.FailStaleRoundsOlderThan(0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("zero window accepted: %v", err)
	}
	if err := s.FailStaleRoundsOlderThan(-1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative window accepted: %v", err)
	}
}

func TestRoomTurnsAreNotOwnerTasks(t *testing.T) {
	fixture, s := openChannelTest(t)
	topic, err := s.CreateTopic(fixture.channel.ID, "General")
	must(t, err)
	room := RoomScopePrefix + fixture.channel.ID + ":" + topic.ID

	chat := []byte(`{"chat":{"model":"bot/reader","messages":[{"role":"user","content":"what do you think?"}]}}`)
	round, err := s.EnqueueRound(topic.ID)
	must(t, err)
	// A member's answer to a group message: room work, admitted idempotently
	// under the round so a retried round does not answer twice.
	member, _, err := s.AdmitRoomTask(fixture.reader.ID, room, round.ID+":"+fixture.reader.ID, chat)
	must(t, err)
	private, _, err := s.AdmitTask(fixture.reader.ID, "owner", "", chat)
	must(t, err)

	// The owner's listing is the list a client rebuilds one-to-one conversations
	// from. A room's answer must not be in it — it is a line of a group transcript
	// that has its own endpoints.
	tasks, err := s.ListTasks(fixture.reader.ID, 50, 0)
	must(t, err)
	if len(tasks) != 1 || tasks[0].ID != private.ID {
		t.Fatalf("owner listing carried room work: %+v", tasks)
	}
	if tasks[0].Room != "" {
		t.Fatalf("a private turn reported a room: %q", tasks[0].Room)
	}

	// The room does have its own listing, which is what its transcript reads.
	turns, err := s.ListTasksFiltered(TaskFilter{Room: room, BotID: fixture.reader.ID})
	must(t, err)
	if len(turns) != 1 || turns[0].ID != member.ID {
		t.Fatalf("room listing missed the member's turn: %+v", turns)
	}
	if turns[0].Room != room {
		t.Fatalf("room turn reads as %q", turns[0].Room)
	}

	// Attention is the owner's to-do list; a stalled round is read in the room.
	attention, err := s.ListTasksFiltered(TaskFilter{BotID: fixture.reader.ID, States: AttentionStates})
	must(t, err)
	for _, task := range attention {
		if task.ID == member.ID {
			t.Fatalf("a room turn asked for the owner's attention: %+v", task)
		}
	}

	// A retry of a room turn is still a room turn. Admitting it without the room
	// would drop a group answer into the owner's own work.
	if _, err = s.db.Exec(`UPDATE tasks SET state='completed', result='{"text":"the first member answers"}' WHERE id=?`, member.ID); err != nil {
		t.Fatal(err)
	}
	retried, err := s.RetryTask(member.ID)
	must(t, err)
	if retried.ID == member.ID {
		t.Fatal("a room turn retried in place")
	}
	if retried.Room != room {
		t.Fatalf("room turn retried as %q", retried.Room)
	}
	tasks, err = s.ListTasks(fixture.reader.ID, 50, 0)
	must(t, err)
	for _, task := range tasks {
		if task.ID == retried.ID {
			t.Fatalf("the retry leaked into the owner listing: %+v", task)
		}
	}

	// A room identity that is not a room is a mistake worth refusing: the prefix
	// is the one spelling of a room, and a typo would hide work from every
	// listing at once.
	if _, _, err = s.AdmitRoomTask(fixture.reader.ID, "not-a-room", "k", chat); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a room outside the room namespace accepted: %v", err)
	}
}

func TestRoomColumnNamesRoomTurnsAdmittedBeforeItExisted(t *testing.T) {
	// Group-chat answers were recorded under `channel:<id>:<topic>` in the
	// idempotency ledger and nowhere else, so the ledger is the only trace they
	// left. Without naming them, an upgrade leaves every room answer from before
	// it sitting in the owner's task list, and every client re-imports them.
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	s, err := Open(dbPath)
	must(t, err)
	must(t, s.Close())

	db, err := sql.Open("sqlite", dbPath)
	must(t, err)
	defer db.Close()
	if _, err = db.Exec(`DELETE FROM schema_migrations WHERE version=22`); err != nil {
		t.Fatal(err)
	}
	// Undo migration 22 by hand, index included: SQLite refuses to drop a
	// column an index still names.
	if _, err = db.Exec(`DROP INDEX IF EXISTS tasks_room`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`ALTER TABLE tasks DROP COLUMN room`); err != nil {
		t.Fatal(err)
	}
	botID := uuid.NewString()
	if _, err = db.Exec(`INSERT INTO bots(id,alias,name,adapter,enabled,revision,max_concurrency,shared_write,instructions,workspace,runner_id,deleted) VALUES(?,?,?,?,?,?,?,?,?,?,?,0)`,
		botID, "bot/legacy", "Legacy", "pi", true, 1, 1, false, "", "", ""); err != nil {
		t.Fatal(err)
	}
	legacy, answer := uuid.NewString(), uuid.NewString()
	chat := `{"chat":{"model":"bot/legacy","messages":[{"role":"user","content":"group question"}]}}`
	if _, err = db.Exec(`INSERT INTO tasks(id,bot_id,input,snapshot,state) VALUES(?,?,?,?, 'completed')`,
		legacy, botID, chat, "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO request_keys VALUES(?,?,?,?)`,
		"channel:room-1:topic-1", "round-1:"+botID, "hash", legacy); err != nil {
		t.Fatal(err)
	}
	// A room turn that is not a chat turn at all (a cron tick inside a room)
	// still belongs to the room, so backfill must key off the ledger, not the
	// payload shape.
	if _, err = db.Exec(`INSERT INTO tasks(id,bot_id,input,snapshot,state) VALUES(?,?,?,?, 'completed')`,
		answer, botID, `{"prompt":"tick"}`, "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO request_keys VALUES(?,?,?,?)`,
		"channel:room-1:topic-1", "round-2:"+botID, "hash2", answer); err != nil {
		t.Fatal(err)
	}
	// Owner work has a scope too, and must stay owner work.
	own := uuid.NewString()
	if _, err = db.Exec(`INSERT INTO tasks(id,bot_id,input,snapshot,state) VALUES(?,?,?,?, 'completed')`,
		own, botID, chat, "{}"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO request_keys VALUES(?,?,?,?)`, "owner", "own-key", "hash3", own); err != nil {
		t.Fatal(err)
	}

	// Re-opening the database runs migration 22 over the rows the old build left.
	upgraded, err := Open(dbPath)
	must(t, err)
	defer upgraded.Close()

	room := "channel:room-1:topic-1"
	for _, id := range []string{legacy, answer} {
		task, err := upgraded.GetTask(id)
		must(t, err)
		if task.Room != room {
			t.Fatalf("task %s admitted before the upgrade reads as room %q", id, task.Room)
		}
	}
	task, err := upgraded.GetTask(own)
	must(t, err)
	if task.Room != "" {
		t.Fatalf("owner work was backfilled into room %q", task.Room)
	}
	tasks, err := upgraded.ListTasks(botID, 50, 0)
	must(t, err)
	if len(tasks) != 1 || tasks[0].ID != own {
		t.Fatalf("the owner listing still carries room history: %+v", tasks)
	}
}
