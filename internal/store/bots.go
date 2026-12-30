package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
)

type Bot struct {
	ID           string `json:"id"`
	Alias        string `json:"alias"`
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
	RunnerID     string `json:"runner_id"`
	Workspace    string `json:"workspace"`
	// Adapter is the agent this bot runs on an Earth. Empty means it has no
	// agent runtime at all: its chat is answered by the model, with the bot's
	// memory and tools attached. A conversation elects a runtime for itself
	// rather than the bot doing so here, because switching costs the prompt
	// cache (see conversation_runtime.go).
	Adapter     string `json:"adapter"`
	SharedWrite bool   `json:"shared_write"`
	Enabled      bool   `json:"enabled"`
	Revision     int64  `json:"revision"`
	// MaxConcurrency is how many tasks this bot may run at once across the fleet.
	// One preserves the historic single-slot behaviour; the Worker runs wide.
	MaxConcurrency int `json:"max_concurrency"`
	// Kind distinguishes ordinary brains from the built-in Worker: a Worker has
	// no memory and cannot delegate, so its tool surface is reduced accordingly.
	Kind string `json:"kind"`
}
type BotPatch struct {
	Alias, Name, Instructions, RunnerID, Workspace, Adapter *string
	SharedWrite, Enabled                                    *bool
	MaxConcurrency                                          *int
}
type Contact struct {
	Target      string `json:"target"`
	Description string `json:"description"`
}

// Worker marks the built-in stateless recipient kind: no memory, no delegation.
const Worker = "worker"

func (b Bot) IsWorker() bool { return b.Kind == Worker }

// ValidAdapterName reports whether name can identify an agent adapter. Names are
// lowercase slugs so they survive a round trip through a directory name, a
// manifest and a JSON field without quoting.
func ValidAdapterName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case (c == '-' || c == '_') && i > 0:
		default:
			return false
		}
	}
	return true
}

// MaxConcurrencyCeiling bounds a bot's parallel tasks so a typo cannot ask Sun
// to fan out unbounded work.
const MaxConcurrencyCeiling = 1000

func validBot(b Bot) bool {
	return len(b.Alias) <= 256 && len(b.Name) <= 256 &&
		len(b.Instructions) <= 65536 && len(b.Workspace) <= 4096 &&
		strings.TrimSpace(b.Alias) == b.Alias && b.Alias != "" &&
		!strings.ContainsAny(b.Alias, "\r\n\t ") && strings.TrimSpace(b.Name) != "" &&
		// An empty adapter is the ordinary state: the bot has no agent runtime.
		(b.Adapter == "" || ValidAdapterName(b.Adapter)) &&
		b.MaxConcurrency >= 1 && b.MaxConcurrency <= MaxConcurrencyCeiling &&
		(b.Kind == "" || b.Kind == Worker)
}
func (s *Store) CreateRunner(name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", ErrInvalid
	}
	id := uuid.NewString()
	_, err := s.db.Exec(`INSERT INTO runners(id,name) VALUES(?,?)`, id, name)
	return id, err
}

// UpdateRunnerMetadata records what a runner reported at hello. Adapters is the
// JSON array stored in runners.adapters; an empty string clears it.
func (s *Store) UpdateRunnerMetadata(id, workspace, platform, adapters string) error {
	if len(workspace) > 4096 || len(platform) > 256 || strings.ContainsRune(workspace, 0) || strings.ContainsRune(platform, 0) || len(adapters) > 16384 {
		return ErrInvalid
	}
	r, err := s.db.Exec(`UPDATE runners SET default_workspace=?,platform=?,adapters=? WHERE id=? AND revoked=0`, workspace, platform, adapters, id)
	return changed(r, err)
}

// RunnerAdapters returns the adapter names a runner advertised. An empty slice
// means the runner has never reported any, which callers treat as "unknown"
// rather than "supports nothing".
func (s *Store) RunnerAdapters(id string) ([]string, error) {
	var raw string
	if err := s.db.QueryRow(`SELECT COALESCE(adapters,'') FROM runners WHERE id=?`, id).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// A caller asking about a runner that does not exist is asking a
			// question with a known answer: there is no such Earth.
			return nil, ErrNotFound
		}
		return nil, err
	}
	if raw == "" {
		return nil, nil
	}
	var out []struct {
		Name         string   `json:"name"`
		Capabilities []string `json:"capabilities,omitempty"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, nil
	}
	names := make([]string, 0, len(out))
	for _, a := range out {
		names = append(names, a.Name)
	}
	return names, nil
}

// RunnerAdapterCapabilities returns the capabilities one adapter reported for a
// runner, or nil when the runner never advertised it or the adapter has none.
//
// Unlike RunnerAdapters, an empty result here is a definite "cannot": a caller
// asking whether an adapter supports a feature treats the absence of the label
// as a refusal, which is why an unknown runner is reported as not found rather
// than as an empty slice.
func (s *Store) RunnerAdapterCapabilities(id, adapter string) ([]string, error) {
	var raw string
	if err := s.db.QueryRow(`SELECT COALESCE(adapters,'') FROM runners WHERE id=?`, id).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if raw == "" || adapter == "" {
		return nil, nil
	}
	var out []struct {
		Name         string   `json:"name"`
		Capabilities []string `json:"capabilities,omitempty"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, nil
	}
	for _, a := range out {
		if a.Name == adapter {
			return a.Capabilities, nil
		}
	}
	return nil, nil
}

func (s *Store) RevokeRunner(id string) error {
	r, err := s.db.Exec(`UPDATE runners SET revoked=1 WHERE id=?`, id)
	return changed(r, err)
}
func changed(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}
func (s *Store) CreateBot(b Bot) (Bot, error) {
	b.ID = uuid.NewString()
	b.Revision = 1
	if b.MaxConcurrency < 1 {
		b.MaxConcurrency = 1
	}
	if !validBot(b) {
		return Bot{}, ErrInvalid
	}
	_, err := s.db.Exec(`INSERT INTO bots(id,alias,name,instructions,runner_id,workspace,adapter,shared_write,enabled,kind,max_concurrency) VALUES(?,?,?,?,NULLIF(?,''),?,?,?,?,?,?)`, b.ID, b.Alias, b.Name, b.Instructions, b.RunnerID, b.Workspace, b.Adapter, b.SharedWrite, b.Enabled, b.Kind, b.MaxConcurrency)
	return b, err
}

type scanner interface{ Scan(...any) error }

const botColumns = `id,alias,name,instructions,COALESCE(runner_id,''),workspace,adapter,shared_write,enabled,revision,COALESCE(kind,''),COALESCE(max_concurrency,1)`

func scanBot(row scanner) (Bot, error) {
	var b Bot
	err := row.Scan(&b.ID, &b.Alias, &b.Name, &b.Instructions, &b.RunnerID, &b.Workspace, &b.Adapter, &b.SharedWrite, &b.Enabled, &b.Revision, &b.Kind, &b.MaxConcurrency)
	if err == sql.ErrNoRows {
		err = ErrNotFound
	}
	return b, err
}
func (s *Store) GetBot(id string) (Bot, error) {
	return scanBot(s.db.QueryRow(`SELECT `+botColumns+` FROM bots WHERE id=? AND deleted=0`, id))
}

// BotByAlias resolves a bot from its alias (the model name a client requests).
// This is how a tool call, which only carries the alias, maps back to a bot.
func (s *Store) BotByAlias(alias string) (Bot, error) {
	return scanBot(s.db.QueryRow(`SELECT `+botColumns+` FROM bots WHERE alias=? AND deleted=0`, alias))
}

// AliasMatches reports whether a requested model name identifies the bot whose
// alias is alias.
//
// A bot alias is free-form: an operator picks any string, with or without the
// conventional `bot/` prefix. The gateway routes whatever name the client asked
// for, so Sun can be handed either spelling -- the alias as stored, or the same
// name with the prefix added or dropped. Comparing with the prefix normalised is
// what keeps such a bot matching instead of falling through to the raw model
// with no instructions, tools or memory.
func AliasMatches(alias, model string) bool {
	if alias == "" || model == "" {
		return false
	}
	if alias == model {
		return true
	}
	return strings.TrimPrefix(alias, "bot/") == strings.TrimPrefix(model, "bot/")
}

// MatchBotAlias returns the bot a requested model name identifies, and how many
// bots answered to it. More than one is ambiguous: a store that holds both
// `bot/x` and `x` cannot tell which one the client meant.
//
// An exact match wins over a prefix-normalised one, so a store that genuinely
// holds both spellings still resolves unambiguously when the client used a
// stored alias verbatim.
func MatchBotAlias(bots []Bot, requested string) (Bot, int) {
	if requested == "" {
		return Bot{}, 0
	}
	var exact, loose Bot
	exactCount, looseCount := 0, 0
	for _, b := range bots {
		if b.Alias == "" {
			continue
		}
		if b.Alias == requested {
			exact, exactCount = b, exactCount+1
			continue
		}
		if AliasMatches(b.Alias, requested) {
			loose, looseCount = b, looseCount+1
		}
	}
	if exactCount > 0 {
		return exact, exactCount
	}
	return loose, looseCount
}

// BotByAliasOrSpelling resolves a bot from the model name a client requested,
// accepting the alias as stored or with the `bot/` prefix added or dropped.
// ErrConflict means two bots answer to the name.
func (s *Store) BotByAliasOrSpelling(requested string) (Bot, error) {
	bots, err := s.ListBots()
	if err != nil {
		return Bot{}, err
	}
	bot, count := MatchBotAlias(bots, requested)
	switch {
	case count == 0:
		return Bot{}, ErrNotFound
	case count > 1:
		return Bot{}, ErrConflict
	}
	return bot, nil
}
func (s *Store) ListBots() ([]Bot, error) {
	rows, err := s.db.Query(`SELECT ` + botColumns + ` FROM bots WHERE deleted=0 ORDER BY alias`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Bot{}
	for rows.Next() {
		b, err := scanBot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// UpdateBot uses optimistic revision checks; nil fields are unchanged, pointers allow explicit clearing.
func (s *Store) UpdateBot(id string, revision int64, p BotPatch) (Bot, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Bot{}, err
	}
	defer tx.Rollback()
	b, err := scanBot(tx.QueryRow(`SELECT `+botColumns+` FROM bots WHERE id=? AND deleted=0`, id))
	if err != nil {
		return b, err
	}
	if b.Revision != revision {
		return b, ErrConflict
	}
	for _, v := range []struct {
		dst *string
		src *string
	}{{&b.Alias, p.Alias}, {&b.Name, p.Name}, {&b.Instructions, p.Instructions}, {&b.RunnerID, p.RunnerID}, {&b.Workspace, p.Workspace}, {&b.Adapter, p.Adapter}} {
		if v.src != nil {
			*v.dst = *v.src
		}
	}
	if p.Enabled != nil {
		b.Enabled = *p.Enabled
	}
	if p.SharedWrite != nil {
		b.SharedWrite = *p.SharedWrite
	}
	if p.MaxConcurrency != nil {
		b.MaxConcurrency = *p.MaxConcurrency
	}
	if !validBot(b) {
		return b, ErrInvalid
	}
	_, err = tx.Exec(`UPDATE bots SET alias=?,name=?,instructions=?,runner_id=NULLIF(?,''),workspace=?,adapter=?,shared_write=?,enabled=?,max_concurrency=?,revision=revision+1 WHERE id=?`, b.Alias, b.Name, b.Instructions, b.RunnerID, b.Workspace, b.Adapter, b.SharedWrite, b.Enabled, b.MaxConcurrency, id)
	if err != nil {
		return b, err
	}
	b.Revision++
	return b, tx.Commit()
}
func (s *Store) DeleteBot(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM tasks WHERE bot_id=? AND state NOT IN('completed','failed','cancelled')`, id).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return ErrConflict
	}
	r, err := tx.Exec(`UPDATE bots SET deleted=1,enabled=0,revision=revision+1 WHERE id=? AND deleted=0`, id)
	if err = changed(r, err); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM contacts WHERE sender=? OR target=?`, id, id); err != nil {
		return err
	}
	// A deleted bot's pictures go with it: they belong to that bot and nothing
	// can reach them once it is gone.
	if err = deleteBotAppearance(tx, id); err != nil {
		return err
	}
	if err = deleteBotAppearancePreferences(tx, id); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) ReplaceContacts(id string, contacts []Contact) error {
	if len(contacts) > 256 {
		return ErrInvalid
	}
	for _, c := range contacts {
		if len(c.Description) > 8192 {
			return ErrInvalid
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM bots WHERE id=? AND deleted=0`, id).Scan(&exists); err != nil {
		return err
	}
	if exists != 1 {
		return ErrNotFound
	}
	seen := map[string]bool{}
	for _, c := range contacts {
		if c.Target == id || seen[c.Target] {
			return ErrInvalid
		}
		seen[c.Target] = true
		if err = tx.QueryRow(`SELECT COUNT(*) FROM bots WHERE id=? AND deleted=0`, c.Target).Scan(&exists); err != nil {
			return err
		}
		if exists != 1 {
			return ErrNotFound
		}
	}
	if _, err = tx.Exec(`DELETE FROM contacts WHERE sender=?`, id); err != nil {
		return err
	}
	for _, c := range contacts {
		if _, err = tx.Exec(`INSERT INTO contacts VALUES(?,?,?)`, id, c.Target, c.Description); err != nil {
			return err
		}
	}
	// The built-in Worker is always a permitted recipient. Re-insert it so a
	// user contact edit never silently drops it (INSERT OR IGNORE keeps this
	// idempotent when the user already listed the Worker explicitly).
	if err = ensureWorkerContactTx(tx, id); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) ListContacts(id string) ([]Contact, error) {
	if _, err := s.GetBot(id); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT target,description FROM contacts WHERE sender=? ORDER BY target`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Contact{}
	for rows.Next() {
		var c Contact
		if err = rows.Scan(&c.Target, &c.Description); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
func snapshot(b Bot) []byte { data, _ := json.Marshal(b); return data }

// sameExecutionContext reports whether a stored task snapshot still describes the
// bot the turn is being admitted for.
//
// It exists because the snapshot is not immutable once written: AssignTask fills
// in the runner's default workspace when the bot has none of its own and writes
// that back. A bot with no explicit workspace therefore has a stored snapshot
// whose workspace is the runner's default while the bot row still reads empty, so
// comparing the two byte for byte rejected every second turn of every such
// conversation with ErrConflict -- which surfaced as duplicate_key_conflict and
// lost the message. Every other field is still compared: a real change of bot,
// adapter or instructions must not be silently ignored.
func sameExecutionContext(stored []byte, bot Bot) bool {
	var previous Bot
	if json.Unmarshal(stored, &previous) != nil {
		return false
	}
	if previous.ID != bot.ID || previous.Alias != bot.Alias ||
		previous.Adapter != bot.Adapter || previous.Instructions != bot.Instructions ||
		previous.RunnerID != bot.RunnerID {
		return false
	}
	// A workspace mismatch matters only when both sides name one. An empty side
	// means "unset, use the runner default", which AssignTask resolves to any
	// non-empty path it likes.
	if previous.Workspace != "" && bot.Workspace != "" && previous.Workspace != bot.Workspace {
		return false
	}
	return true
}

// WorkerAlias is the fixed alias of the built-in Worker bot. It is always
// present and always a permitted recipient for every enabled bot.
const WorkerAlias = "bot/worker"

// WorkerDefaultConcurrency is how many tasks the built-in Worker may run at
// once. The Worker exists to absorb wide, trivial fan-out, so it starts at the
// fleet size TresorBot targets rather than at the single slot given to brains.
const WorkerDefaultConcurrency = 500

// EnsureWorker idempotently creates the built-in Worker bot and returns its
// ID. The Worker is a stateless recipient (no memory, no delegation).
func (s *Store) EnsureWorker() (string, error) {
	if b, err := s.BotByAlias(WorkerAlias); err == nil {
		return b.ID, nil
	} else if err != ErrNotFound {
		return "", err
	}
	b, err := s.CreateBot(Bot{Alias: WorkerAlias, Name: "Worker", Enabled: true, Kind: Worker, MaxConcurrency: WorkerDefaultConcurrency})
	if err != nil {
		return "", err
	}
	return b.ID, nil
}

// EnsureWorkerContact idempotently adds the built-in Worker as a contact of
// the given bot. It is a no-op for the Worker itself.
func (s *Store) EnsureWorkerContact(botID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = ensureWorkerContactTx(tx, botID); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureWorkerContactTx adds the Worker contact for botID inside an existing
// transaction. Skips when botID is the Worker or the bot is not an enabled,
// non-worker brain. INSERT OR IGNORE keeps it idempotent on the (sender,target)
// primary key.
func ensureWorkerContactTx(tx *sql.Tx, botID string) error {
	var kind string
	var enabled bool
	err := tx.QueryRow(`SELECT COALESCE(kind,''),enabled FROM bots WHERE id=? AND deleted=0`, botID).Scan(&kind, &enabled)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if !enabled || kind == Worker {
		return nil
	}
	workerID, err := workerIDTx(tx)
	if err != nil {
		return err
	}
	if workerID == "" || workerID == botID {
		return nil
	}
	_, err = tx.Exec(`INSERT OR IGNORE INTO contacts(sender,target,description) VALUES(?,?,?)`, botID, workerID, "built-in worker")
	return err
}

// workerIDTx resolves the Worker's ID inside a transaction, creating it if
// absent. Returns "" when it cannot be resolved.
func workerIDTx(tx *sql.Tx) (string, error) {
	var id string
	err := tx.QueryRow(`SELECT id FROM bots WHERE alias=? AND deleted=0`, WorkerAlias).Scan(&id)
	if err == nil {
		return id, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	id = uuid.NewString()
	if _, err = tx.Exec(`INSERT INTO bots(id,alias,name,instructions,workspace,adapter,shared_write,enabled,kind,max_concurrency) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		id, WorkerAlias, "Worker", "", "", "", false, true, Worker, WorkerDefaultConcurrency); err != nil {
		return "", err
	}
	return id, nil
}

// EnsureWorkerForAll seeds the Worker bot and guarantees it is a contact of
// every enabled, non-worker bot. Idempotent; called at Sun startup.
func (s *Store) EnsureWorkerForAll() error {
	if _, err := s.EnsureWorker(); err != nil {
		return err
	}
	bots, err := s.ListBots()
	if err != nil {
		return err
	}
	for _, b := range bots {
		if !b.Enabled || b.IsWorker() {
			continue
		}
		if err := s.EnsureWorkerContact(b.ID); err != nil {
			return err
		}
	}
	return nil
}
