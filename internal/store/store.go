package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	_ "modernc.org/sqlite"
	"tresorbot/internal/chatinput"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid input or transition")
	ErrDisabled = errors.New("bot disabled")
	// ErrConversationBusy means a conversation's previous turn has not settled, so
	// another turn cannot extend it yet. It is deliberately distinct from
	// ErrConflict: a duplicate request key is permanent and must be acknowledged,
	// while a busy conversation clears on its own and the upstream should retry.
	ErrConversationBusy  = errors.New("conversation has an unsettled turn")
	ErrWorkspaceRequired = errors.New("runner default workspace required")
	// ErrAdapterRequired means an Earth was asked to run a bot that elected no
	// agent runtime, and the Earth has no default adapter either. It is a
	// refusal, not a transient condition: nothing changes until someone sets one.
	ErrAdapterRequired = errors.New("bot has no agent runtime and this Earth has no default adapter")
)

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err = db.Ping(); err == nil {
		err = s.migrate()
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *Store) Close() error { return s.db.Close() }
func (s *Store) Ping() error  { return s.db.Ping() }

// supportedSchema is the newest migration this binary knows. A database from a
// newer build is refused rather than silently half-read, and this constant must be
// raised with every new migration or the daemon will not start on its own schema.
const supportedSchema = 22

func (s *Store) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations(version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	var version int
	if err = tx.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&version); err != nil {
		return err
	}
	if version > supportedSchema {
		return fmt.Errorf("database schema %d is newer than supported version %d", version, supportedSchema)
	}
	if version == 0 {
		for _, q := range schemaV1 {
			if _, err = tx.Exec(q); err != nil {
				return fmt.Errorf("migration 1: %w", err)
			}
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(1)`); err != nil {
			return err
		}
	}
	if version < 2 {
		for _, q := range schemaV2 {
			if _, err = tx.Exec(q); err != nil {
				return fmt.Errorf("migration 2: %w", err)
			}
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(2)`); err != nil {
			return err
		}
	}
	if version < 3 {
		if _, err = tx.Exec(`CREATE TABLE runner_credentials(runner_id TEXT PRIMARY KEY REFERENCES runners(id) ON DELETE CASCADE,token_digest BLOB NOT NULL,generation INTEGER NOT NULL CHECK(generation>0))`); err != nil {
			return fmt.Errorf("migration 3: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(3)`); err != nil {
			return err
		}
	}
	if version < 4 {
		if _, err = tx.Exec(`ALTER TABLE runners ADD COLUMN default_workspace TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 4: %w", err)
		}
		if _, err = tx.Exec(`ALTER TABLE runners ADD COLUMN platform TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 4: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(4)`); err != nil {
			return err
		}
	}
	if version < 5 {
		if _, err = tx.Exec(`CREATE TABLE conversations(id TEXT PRIMARY KEY,bot_id TEXT NOT NULL REFERENCES bots(id),scope TEXT NOT NULL,session_id TEXT NOT NULL,last_input BLOB NOT NULL,task_id TEXT REFERENCES tasks(id),UNIQUE(bot_id,scope,session_id))`); err != nil {
			return fmt.Errorf("migration 5: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(5)`); err != nil {
			return err
		}
	}
	if version < 6 {
		if _, err = tx.Exec(`ALTER TABLE bots ADD COLUMN kind TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 6: %w", err)
		}
		if _, err = tx.Exec(`ALTER TABLE tasks ADD COLUMN target_runner_id TEXT`); err != nil {
			return fmt.Errorf("migration 6: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(6)`); err != nil {
			return err
		}
	}
	if version < 7 {
		if _, err = tx.Exec(`ALTER TABLE tasks ADD COLUMN direct_parent INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("migration 7: %w", err)
		}
		// Synthesized direct-chat parents must not occupy the bot's single
		// active-task slot, so exclude them from the one_bot_slot index.
		if _, err = tx.Exec(`DROP INDEX one_bot_slot`); err != nil {
			return fmt.Errorf("migration 7: %w", err)
		}
		if _, err = tx.Exec(`CREATE UNIQUE INDEX one_bot_slot ON tasks(bot_id) WHERE direct_parent=0 AND state IN('dispatching','running','waiting_child','cancelling','needs_attention')`); err != nil {
			return fmt.Errorf("migration 7: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(7)`); err != nil {
			return err
		}
	}
	if version < 8 {
		if _, err = tx.Exec(`CREATE TABLE settings(key TEXT PRIMARY KEY,value INTEGER NOT NULL)`); err != nil {
			return fmt.Errorf("migration 8: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(8)`); err != nil {
			return err
		}
	}
	if version < 9 {
		// Settings carry free text as well as flags (progress wording).
		if _, err = tx.Exec(`ALTER TABLE settings ADD COLUMN value_text TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 9: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(9)`); err != nil {
			return err
		}
	}
	if version < 10 {
		// Acknowledging a stopped task is not the same decision as confirming
		// that its side effects are unknown, so the two get distinct markers.
		// acknowledged_at records the owner having seen it; dismissed_at means
		// it stays out of the attention view without rewriting its terminal
		// state or result, which remain the record of what happened.
		if _, err = tx.Exec(`ALTER TABLE tasks ADD COLUMN acknowledged_at TEXT`); err != nil {
			return fmt.Errorf("migration 10: %w", err)
		}
		if _, err = tx.Exec(`ALTER TABLE tasks ADD COLUMN dismissed_at TEXT`); err != nil {
			return fmt.Errorf("migration 10: %w", err)
		}
		// Reinterpret history: abandoning used to flip the task to 'failed',
		// which made the owner's own acknowledgement look like a new problem.
		// Those rows were already reviewed, so carry them over as dismissed.
		if _, err = tx.Exec(`UPDATE tasks SET dismissed_at=COALESCE(updated_at,CURRENT_TIMESTAMP) WHERE CAST(result AS TEXT) LIKE '%"owner_abandoned"%'`); err != nil {
			return fmt.Errorf("migration 10: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(10)`); err != nil {
			return err
		}
	}
	if version < 11 {
		// A bot's parallel width becomes data instead of a hardcoded one. The
		// one_bot_slot index cannot express "up to N", so concurrency is enforced
		// in claimTask against this column; the index is dropped.
		if _, err = tx.Exec(`ALTER TABLE bots ADD COLUMN max_concurrency INTEGER NOT NULL DEFAULT 1`); err != nil {
			return fmt.Errorf("migration 11: %w", err)
		}
		// Adapters are discovered on Earth, so Sun records what each runner
		// actually offers rather than assuming a single built-in.
		if _, err = tx.Exec(`ALTER TABLE runners ADD COLUMN adapters TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 11: %w", err)
		}
		if _, err = tx.Exec(`DROP INDEX IF EXISTS one_bot_slot`); err != nil {
			return fmt.Errorf("migration 11: %w", err)
		}
		if _, err = tx.Exec(`UPDATE bots SET max_concurrency=? WHERE kind=?`, WorkerDefaultConcurrency, Worker); err != nil {
			return fmt.Errorf("migration 11: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(11)`); err != nil {
			return err
		}
	}
	if version < 12 {
		// A delegated child can outlive the turn that asked for it. When it settles
		// after that turn has ended, its answer becomes a new turn for the same
		// conversation. This row marks that the hand-off already happened, so a
		// replayed settle cannot answer twice.
		//
		// It is its own table rather than a column on environment_deliveries: those
		// rows record a message sent to a user, and the delivery reconciler reads
		// "has a row for this task" as "already sent". Reusing it would make an
		// injected turn look like a delivered message and, worse, suppress the
		// real delivery of the turn it injected.
		if _, err = tx.Exec(`CREATE TABLE delegation_followups(child_id TEXT PRIMARY KEY REFERENCES tasks(id),created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`); err != nil {
			return fmt.Errorf("migration 12: %w", err)
		}
		// Existing settled children are marked as already handled: they belong to
		// history, and answering them now would send the owner stale replies for
		// work they have long since moved past.
		if _, err = tx.Exec(`INSERT OR IGNORE INTO delegation_followups(child_id) SELECT c.id FROM task_dependencies d JOIN tasks c ON c.id=d.child_id WHERE c.state IN('completed','failed','cancelled','needs_attention')`); err != nil {
			return fmt.Errorf("migration 12: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(12)`); err != nil {
			return err
		}
	}
	if version < 13 {
		// Whether a delegated child was fire-and-forget has to survive a restart: a
		// child whose sender is not waiting must stay claimable, and the daemon has
		// no other record of that intent.
		if _, err = tx.Exec(`ALTER TABLE task_dependencies ADD COLUMN async INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("migration 13: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(13)`); err != nil {
			return err
		}
	}
	if version < 14 {
		// A bot has no agent runtime of its own by default: it is a conversation
		// identity whose chat is answered by the model. When the agent decides the
		// work needs a real machine it pins THIS conversation to an Earth and an
		// adapter, and every later turn of that conversation runs there until it is
		// cleared. The pin is per conversation rather than on the bot row because a
		// runtime switch costs the prompt cache and must not leak into the owner's
		// other conversations.
		if _, err = tx.Exec(`CREATE TABLE conversation_runtimes(bot_id TEXT NOT NULL REFERENCES bots(id),conversation_key TEXT NOT NULL,runner_id TEXT REFERENCES runners(id),adapter TEXT NOT NULL DEFAULT '',compacted TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,PRIMARY KEY(bot_id,conversation_key))`); err != nil {
			return fmt.Errorf("migration 14: %w", err)
		}
		// An Earth's own default adapter, so work that needs a machine still has one
		// when the bot elected no runtime.
		if _, err = tx.Exec(`ALTER TABLE runners ADD COLUMN default_adapter TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 14: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(14)`); err != nil {
			return err
		}
	}
	if version < 15 {
		// Conversation identities are hashed before storage now (see
		// NormalizeConversationKey): a client's raw identity can exceed the
		// column limit and can contain the user's own words. Existing rows were
		// written raw, so rewrite them into the same form new turns use, or the
		// pin and transcript a conversation already has would no longer be found.
		if err = migrateConversationKeys(tx); err != nil {
			return fmt.Errorf("migration 15: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(15)`); err != nil {
			return err
		}
	}
	if version < 16 {
		// A direct conversation has no turn of its own on Sun: the client owns the
		// transcript and sends it whole on every request. A delegated result for
		// such a conversation therefore waits here until the next request and is
		// injected into that request before the person's own message. Rows are
		// one-shot: delivered_at records the pass that handed them to a decision.
		if _, err = tx.Exec(`CREATE TABLE pending_followups(id TEXT PRIMARY KEY,bot_id TEXT NOT NULL REFERENCES bots(id),conversation_key TEXT NOT NULL,child_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),text TEXT NOT NULL,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,delivered_at TEXT)`); err != nil {
			return fmt.Errorf("migration 16: %w", err)
		}
		if _, err = tx.Exec(`CREATE INDEX pending_followups_lookup ON pending_followups(bot_id,conversation_key) WHERE delivered_at IS NULL`); err != nil {
			return fmt.Errorf("migration 16: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(16)`); err != nil {
			return err
		}
	}
	if version < 17 {
		// A conversation's client-side identity no longer includes the system
		// prompt (see Tresor's initialContent): a client rewrites it as it likes
		// -- Cherry Studio adds "## Answer Retry" on regenerate -- and a changed
		// identity forks the conversation and loses the runtime pin stored
		// against the old key. Existing conversations still carry a key derived
		// with the prompt, so move those to the prompt-free derivation -- and
		// merge the forks the old scheme produced.
		if err = migrateConversationIdentity(tx); err != nil {
			return fmt.Errorf("migration 17: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(17)`); err != nil {
			return err
		}
	}
	if version < 18 {
		// A client shows a picture beside each bot and around the app itself: the
		// person's avatar, a background shared by the whole app, and one avatar and
		// background per bot. They are kept here so they follow the person between
		// devices instead of living only on one phone. Each slot is one row keyed
		// by scope, owner and slot, holding the image bytes; the size and digest
		// columns describe the bytes so a list never has to read them.
		if _, err = tx.Exec(`CREATE TABLE appearance_assets(scope TEXT NOT NULL CHECK(scope IN('owner','bot')),owner_id TEXT NOT NULL DEFAULT '',slot TEXT NOT NULL CHECK(slot IN('avatar','background')),content_type TEXT NOT NULL,data BLOB NOT NULL,size INTEGER NOT NULL,digest TEXT NOT NULL,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,PRIMARY KEY(scope,owner_id,slot))`); err != nil {
			return fmt.Errorf("migration 18: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(18)`); err != nil {
			return err
		}
	}
	if version < 19 {
		// Appearance choices that are not pictures: the person's display name
		// and built-in avatar, and each bot's built-in avatar, background kind
		// and background opacity. Each entry is one key holding one value, with
		// the server clock it was written at, so two devices that changed the
		// same choice keep whichever was written last instead of overwriting
		// each other's unrelated choices.
		if _, err = tx.Exec(`CREATE TABLE appearance_preferences(key TEXT PRIMARY KEY,value TEXT NOT NULL,updated_ms INTEGER NOT NULL)`); err != nil {
			return fmt.Errorf("migration 19: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(19)`); err != nil {
			return err
		}
	}
	if version < 20 {
		// A conversation the owner deleted on a client. Sun rebuilds a
		// transcript from the task history, so the deletion has to be recorded
		// here too: without it the next sync would import the deleted
		// transcript all over again. The deletion is keyed by the same value
		// the sync groups tasks by (the task payload's conversation id) rather
		// than by the conversation id stored in the tasks, because that id is
		// the sync's own identity.
		if _, err = tx.Exec(`CREATE TABLE deleted_conversations(conversation_key TEXT PRIMARY KEY, deleted_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`); err != nil {
			return fmt.Errorf("migration 20: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(20)`); err != nil {
			return err
		}
	}
	if version < 21 {
		// The deletion is a git-style branch delete: the fence records the
		// task-queue position at the moment of deletion, so a sync drops the
		// history at or before it and keeps a turn admitted later. An existing
		// tombstone starts at position 0, which covers the whole conversation
		// exactly as it did before.
		if _, err = tx.Exec(`ALTER TABLE deleted_conversations ADD COLUMN position INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("migration 21: %w", err)
		}
		// Tombstones written before the fence existed were keyed by whatever
		// string the client sent (its hashed session id), not by the
		// conversation identity a sync groups tasks by, so a sync could never
		// match them and a deleted transcript came back. Fold them onto the
		// conversation row they name.
		type regraft struct{ from, to string }
		var regrafts []regraft
		rows, err := tx.Query(`SELECT d.conversation_key, c.id FROM deleted_conversations d JOIN conversations c ON c.session_id=d.conversation_key OR c.id=d.conversation_key`)
		if err != nil {
			return fmt.Errorf("migration 21: %w", err)
		}
		for rows.Next() {
			var r regraft
			if err = rows.Scan(&r.from, &r.to); err != nil {
				rows.Close()
				return fmt.Errorf("migration 21: %w", err)
			}
			if r.from != r.to {
				regrafts = append(regrafts, r)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fmt.Errorf("migration 21: %w", err)
		}
		for _, r := range regrafts {
			if _, err = tx.Exec(`INSERT OR IGNORE INTO deleted_conversations(conversation_key,deleted_at,position) SELECT ?,deleted_at,position FROM deleted_conversations WHERE conversation_key=?`, r.to, r.from); err != nil {
				return fmt.Errorf("migration 21: %w", err)
			}
			if _, err = tx.Exec(`DELETE FROM deleted_conversations WHERE conversation_key=?`, r.from); err != nil {
				return fmt.Errorf("migration 21: %w", err)
			}
		}
		// Fence the pre-existing tombstones at their conversation's current tip,
		// so they keep covering the history they were meant to delete while a
		// turn admitted from now on revives the conversation.
		if _, err = tx.Exec(`UPDATE deleted_conversations SET position=COALESCE((SELECT o.position FROM conversations c JOIN task_order o ON o.task_id=c.task_id WHERE c.id=deleted_conversations.conversation_key),0) WHERE position=0`); err != nil {
			return fmt.Errorf("migration 21: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(21)`); err != nil {
			return err
		}
	}
	if version < 22 {
		// A group-chat turn is work inside a room, not a turn of one
		// owner-and-bot conversation. AdmitTask recorded which room in its
		// idempotency scope (`channel:<id>:<topic>`) and nowhere else, so the task
		// looked exactly like a direct chat turn: every group answer was listed as
		// a task, and a client that rebuilds transcripts from listed tasks imported
		// each one as a private conversation with that bot.
		//
		// The room becomes a column the listing can exclude. Backfilling from the
		// idempotency ledger names every room turn already admitted, which is also
		// the only trace the older ones left.
		//
		// COALESCE is not decoration: almost every task has no `channel:` ledger
		// row, the subquery then reads as NULL, and assigning NULL to a NOT NULL
		// column fails the whole migration — the daemon would refuse to open its
		// own database. A room's scope is unique per turn, so LIMIT 1 only keeps
		// the backfill deterministic should a room ever be re-keyed.
		if _, err = tx.Exec(`ALTER TABLE tasks ADD COLUMN room TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migration 22: %w", err)
		}
		if _, err = tx.Exec(`UPDATE tasks SET room=COALESCE((SELECT k.scope FROM request_keys k WHERE k.task_id=tasks.id AND k.scope LIKE 'channel:%' ORDER BY k.scope LIMIT 1),'')`); err != nil {
			return fmt.Errorf("migration 22: %w", err)
		}
		if _, err = tx.Exec(`CREATE INDEX tasks_room ON tasks(room) WHERE room<>''`); err != nil {
			return fmt.Errorf("migration 22: %w", err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(22)`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// migrateConversationIdentity rewrites conversation keys derived from the
// opening message plus the client's system prompt into the prompt-free
// derivation, and folds the conversations a prompt change had forked into one.
//
// Only keys whose old derivation can be reproduced from the stored transcript
// are touched. A conversation whose key cannot be explained that way was
// written by some other scheme (an environment's own identity, a client that
// names its conversations) and is left exactly as it is.
func migrateConversationIdentity(tx *sql.Tx) error {
	type row struct{ id, botID, scope, session, input, modified string }
	rows, err := tx.Query(`SELECT c.id,c.bot_id,c.scope,c.session_id,c.last_input,COALESCE((SELECT updated_at FROM tasks t WHERE t.id=c.task_id),'') FROM conversations c`)
	if err != nil {
		return err
	}
	var all []row
	for rows.Next() {
		var c row
		if err = rows.Scan(&c.id, &c.botID, &c.scope, &c.session, &c.input, &c.modified); err != nil {
			rows.Close()
			return err
		}
		all = append(all, c)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	type move struct{ id, botID, scope, oldKey, newKey, modified string }
	var moves []move
	for _, c := range all {
		key, suffix := splitClosedSession(c.session)
		// A closed conversation is history: it is not reached by any identity
		// and renaming it could only collide with the row it was closed for.
		if suffix != "" || key == "" || !isConversationKeyHash(key) {
			continue
		}
		var payload struct {
			Chat chatinput.Input `json:"chat"`
		}
		if json.Unmarshal([]byte(c.input), &payload) != nil {
			continue
		}
		var system *chatinput.Message
		firstUser, found := "", false
		for i := range payload.Chat.Messages {
			m := payload.Chat.Messages[i]
			if m.Role == "system" || m.Role == "developer" {
				if system == nil {
					copied := m
					system = &copied
				}
				continue
			}
			if m.Role == "user" {
				firstUser, found = m.Content, true
				break
			}
		}
		if !found || firstUser == "" {
			continue
		}
		oldPrefix := map[string]any{"first_user": firstUser}
		if system != nil {
			oldPrefix[system.Role] = map[string]any{"role": system.Role, "content": system.Content}
		}
		oldRaw, _ := json.Marshal(oldPrefix)
		if NormalizeConversationKey(string(oldRaw)) != key {
			continue
		}
		newRaw, _ := json.Marshal(map[string]any{"first_user": firstUser})
		newKey := NormalizeConversationKey(string(newRaw))
		if newKey != key {
			moves = append(moves, move{c.id, c.botID, c.scope, key, newKey, c.modified})
		}
	}
	if len(moves) == 0 {
		return nil
	}
	// One identity may now resolve to several conversations, because the prompt
	// change that used to rename them forked them instead. They are one
	// conversation: the one with the latest turn survives and the rest are
	// closed, kept as history under their own suffix.
	type identity struct{ botID, scope, key string }
	type candidate struct{ id, modified string }
	groups := map[identity][]candidate{}
	oldKeys := map[identity][]string{}
	var order []identity
	for _, m := range moves {
		g := identity{m.botID, m.scope, m.newKey}
		if _, ok := groups[g]; !ok {
			order = append(order, g)
			oldKeys[g] = append(oldKeys[g], g.key)
		}
		groups[g] = append(groups[g], candidate{m.id, m.modified})
		oldKeys[g] = append(oldKeys[g], m.oldKey)
	}
	for _, g := range order {
		members := groups[g]
		// A row that already holds the new identity is newer than any move:
		// turns have been arriving under the new key already.
		var existing candidate
		switch err = tx.QueryRow(`SELECT c.id,COALESCE((SELECT updated_at FROM tasks t WHERE t.id=c.task_id),'') FROM conversations c WHERE bot_id=? AND scope=? AND session_id=?`, g.botID, g.scope, g.key).Scan(&existing.id, &existing.modified); err {
		case nil:
			members = append([]candidate{existing}, members...)
		case sql.ErrNoRows:
		default:
			return err
		}
		survivor := 0
		for i := range members {
			if members[i].modified > members[survivor].modified {
				survivor = i
			}
		}
		// Close the others first: the survivor needs the identity to itself.
		for i, m := range members {
			if i == survivor {
				continue
			}
			if _, err = tx.Exec(`UPDATE conversations SET session_id=session_id || ':closed:' || id WHERE id=?`, m.id); err != nil {
				return err
			}
		}
		if _, err = tx.Exec(`UPDATE conversations SET session_id=? WHERE id=? AND session_id<>?`, g.key, members[survivor].id, g.key); err != nil {
			return err
		}
		// The runtime pin moves with the conversation, keeping the most
		// recently set one: a pin is the conversation's chosen runtime, and
		// losing it would silently move the conversation off its machine.
		args := []any{g.botID}
		marks := ""
		for i, k := range oldKeys[g] {
			args = append(args, k)
			if i > 0 {
				marks += ","
			}
			marks += "?"
		}
		pinRows, err := tx.Query(`SELECT COALESCE(runner_id,''),adapter,compacted,updated_at FROM conversation_runtimes WHERE bot_id=? AND conversation_key IN(`+marks+`) ORDER BY updated_at DESC`, args...)
		if err != nil {
			return err
		}
		var pins []struct{ runner, adapter, compacted, updated string }
		for pinRows.Next() {
			var p struct{ runner, adapter, compacted, updated string }
			if err = pinRows.Scan(&p.runner, &p.adapter, &p.compacted, &p.updated); err != nil {
				pinRows.Close()
				return err
			}
			pins = append(pins, p)
		}
		pinRows.Close()
		if err = pinRows.Err(); err != nil {
			return err
		}
		if len(pins) == 0 {
			continue
		}
		if _, err = tx.Exec(`DELETE FROM conversation_runtimes WHERE bot_id=? AND conversation_key IN(`+marks+`)`, args...); err != nil {
			return err
		}
		pin := pins[0]
		if _, err = tx.Exec(`INSERT INTO conversation_runtimes(bot_id,conversation_key,runner_id,adapter,compacted,updated_at) VALUES(?,?,NULLIF(?,''),?,?,?)`, g.botID, g.key, pin.runner, pin.adapter, pin.compacted, pin.updated); err != nil {
			return err
		}
	}
	return nil
}

// migrateConversationKeys hashes conversation session ids and runtime pins that
// were stored raw. It cannot be expressed in SQL because the hash is SHA-256.
// Already-normalised values are left alone, so running it twice is a no-op.
func migrateConversationKeys(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id,session_id FROM conversations`)
	if err != nil {
		return err
	}
	type conversationKey struct{ id, session string }
	var sessions []conversationKey
	for rows.Next() {
		var c conversationKey
		if err = rows.Scan(&c.id, &c.session); err != nil {
			rows.Close()
			return err
		}
		sessions = append(sessions, c)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, c := range sessions {
		// A closed conversation's session_id is "<key>:closed:<conversation id>".
		// The suffix is bookkeeping and must survive, so only the key part is
		// hashed.
		key, suffix := splitClosedSession(c.session)
		if key == "" || isConversationKeyHash(key) {
			continue
		}
		if _, err = tx.Exec(`UPDATE conversations SET session_id=? WHERE id=?`, NormalizeConversationKey(key)+suffix, c.id); err != nil {
			return err
		}
	}
	pins, err := tx.Query(`SELECT bot_id,conversation_key FROM conversation_runtimes`)
	if err != nil {
		return err
	}
	type pinKey struct{ botID, key string }
	var keys []pinKey
	for pins.Next() {
		var p pinKey
		if err = pins.Scan(&p.botID, &p.key); err != nil {
			pins.Close()
			return err
		}
		keys = append(keys, p)
	}
	pins.Close()
	if err = pins.Err(); err != nil {
		return err
	}
	for _, p := range keys {
		if p.key == "" || isConversationKeyHash(p.key) {
			continue
		}
		if _, err = tx.Exec(`UPDATE conversation_runtimes SET conversation_key=? WHERE bot_id=? AND conversation_key=?`, NormalizeConversationKey(p.key), p.botID, p.key); err != nil {
			return err
		}
	}
	return nil
}

// splitClosedSession separates a session key from the ":closed:<id>" suffix
// ResetConversation and resetSessionsTx append.
//
// The suffix is recognised only when it is exactly ":closed:" plus a UUID, so a
// raw identity whose own text happens to contain ":closed:" (Tresor's fallback
// identity is the JSON of the opening message) is not cut in half.
func splitClosedSession(sessionID string) (string, string) {
	const marker = ":closed:"
	i := strings.LastIndex(sessionID, marker)
	if i < 0 {
		return sessionID, ""
	}
	suffix := sessionID[i+len(marker):]
	if len(suffix) != 36 {
		return sessionID, ""
	}
	if _, err := uuid.Parse(suffix); err != nil {
		return sessionID, ""
	}
	return sessionID[:i], sessionID[i:]
}

var schemaV1 = []string{
	`CREATE TABLE runners(id TEXT PRIMARY KEY,name TEXT NOT NULL,revoked INTEGER NOT NULL DEFAULT 0 CHECK(revoked IN(0,1)))`,
	`CREATE TABLE bots(id TEXT PRIMARY KEY,alias TEXT NOT NULL UNIQUE,name TEXT NOT NULL,instructions TEXT NOT NULL,runner_id TEXT REFERENCES runners(id),workspace TEXT NOT NULL,adapter TEXT NOT NULL,shared_write INTEGER NOT NULL,enabled INTEGER NOT NULL,revision INTEGER NOT NULL DEFAULT 1,deleted INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
	`CREATE TABLE contacts(sender TEXT NOT NULL REFERENCES bots(id),target TEXT NOT NULL REFERENCES bots(id),description TEXT NOT NULL,PRIMARY KEY(sender,target),CHECK(sender<>target))`,
	`CREATE TABLE tasks(id TEXT PRIMARY KEY,bot_id TEXT NOT NULL REFERENCES bots(id),input BLOB NOT NULL,snapshot BLOB NOT NULL,state TEXT NOT NULL CHECK(state IN('queued','dispatching','running','waiting_child','cancelling','needs_attention','completed','failed','cancelled')),result BLOB,current_assignment TEXT,epoch INTEGER NOT NULL DEFAULT 0,cancel_requested INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
	`CREATE UNIQUE INDEX one_bot_slot ON tasks(bot_id) WHERE state IN('dispatching','running','waiting_child','cancelling','needs_attention')`,
	`CREATE TABLE assignments(id TEXT PRIMARY KEY,task_id TEXT NOT NULL REFERENCES tasks(id),runner_id TEXT NOT NULL REFERENCES runners(id),execution_id TEXT NOT NULL UNIQUE,epoch INTEGER NOT NULL CHECK(epoch>0),accepted INTEGER NOT NULL DEFAULT 0,terminal_state TEXT,terminal_result BLOB,UNIQUE(task_id,epoch))`,
	`CREATE TABLE task_events(id TEXT PRIMARY KEY,task_id TEXT NOT NULL REFERENCES tasks(id),assignment_id TEXT NOT NULL REFERENCES assignments(id),epoch INTEGER NOT NULL,sequence INTEGER NOT NULL CHECK(sequence>0),kind TEXT NOT NULL,payload BLOB NOT NULL,UNIQUE(assignment_id,sequence))`,
	`CREATE TABLE request_keys(scope TEXT NOT NULL,key TEXT NOT NULL,hash TEXT NOT NULL,task_id TEXT NOT NULL REFERENCES tasks(id),PRIMARY KEY(scope,key))`,
	`CREATE TRIGGER bots_updated AFTER UPDATE ON bots BEGIN UPDATE bots SET updated_at=CURRENT_TIMESTAMP WHERE id=NEW.id; END`,
	`CREATE TRIGGER tasks_updated AFTER UPDATE ON tasks BEGIN UPDATE tasks SET updated_at=CURRENT_TIMESTAMP WHERE id=NEW.id; END`,
}
