package store

import (
	"database/sql"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Channels are created additively, the way the environment and gateway schemas
// are, rather than through the migration log in store.go.
//
// A channel is a group: a named subset of bots. A topic is a group chat inside
// that channel where the owner and every member bot take part. The tables are
// self-contained and reference bots and tasks by plain id, so an older Sun that
// does not know about channels simply ignores them instead of refusing a
// database with extra tables.
const channelSchemaV1 = `
CREATE TABLE IF NOT EXISTS channels(
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  revision INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
-- A channel's roster: which bots take part, in the order they answer. The
-- position is the speaking order, so the roster is ordered rather than a set.
CREATE TABLE IF NOT EXISTS channel_members(
  channel_id TEXT NOT NULL,
  bot_id TEXT NOT NULL,
  position INTEGER NOT NULL,
  added_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY(channel_id, bot_id)
);
CREATE INDEX IF NOT EXISTS channel_members_channel ON channel_members(channel_id, position);
CREATE TABLE IF NOT EXISTS channel_topics(
  id TEXT PRIMARY KEY,
  channel_id TEXT NOT NULL,
  title TEXT NOT NULL,
  revision INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS channel_topics_channel ON channel_topics(channel_id);
-- One row per message in a topic's shared transcript. seq is the ordering key
-- and the client's cursor: a poll asks for everything after the last seq it has.
CREATE TABLE IF NOT EXISTS channel_messages(
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  topic_id TEXT NOT NULL,
  -- author_kind is 'owner' (the person), 'bot' (a member's reply) or 'note'
  -- (Sun telling the room something, e.g. an interrupted round).
  author_kind TEXT NOT NULL,
  author_bot_id TEXT NOT NULL DEFAULT '',
  author_name TEXT NOT NULL DEFAULT '',
  content TEXT NOT NULL,
  error TEXT NOT NULL DEFAULT '',
  round_id TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS channel_messages_topic ON channel_messages(topic_id, seq);
-- A round is one owner message plus every member's answer to it. It is durable
-- so a restart neither loses the answers nor silently answers twice: a round
-- left in flight by a dying process is failed on the next start, with a note in
-- the room, rather than resumed from an unknown position.
CREATE TABLE IF NOT EXISTS channel_rounds(
  id TEXT PRIMARY KEY,
  topic_id TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'queued',
  member_index INTEGER NOT NULL DEFAULT 0,
  -- targets is the comma-separated list of member ids an @mention named. Empty
  -- means nobody was named, so every member answers; a non-empty list means
  -- only those members were asked.
  targets TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS channel_rounds_pending ON channel_rounds(state, created_at);
`

// Channel is a named group of bots. MemberIDs is the roster in speaking order.
type Channel struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Revision    int64    `json:"revision"`
	MemberIDs   []string `json:"member_ids"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
}

// ChannelPatch carries the fields an update changes; nil leaves a field alone.
type ChannelPatch struct {
	Name        *string
	Description *string
}

// ChannelTopic is a group chat inside a channel.
type ChannelTopic struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	Title     string `json:"title"`
	Revision  int64  `json:"revision"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// ChannelMessage is one entry in a topic's shared transcript.
type ChannelMessage struct {
	Seq         int64  `json:"seq"`
	TopicID     string `json:"topic_id"`
	AuthorKind  string `json:"author_kind"`
	AuthorBotID string `json:"author_bot_id,omitempty"`
	AuthorName  string `json:"author_name"`
	Content     string `json:"content"`
	Error       string `json:"error,omitempty"`
	RoundID     string `json:"round_id,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// ChannelRound is one fan-out: an owner message and the members' answers to it.
//
// Targets holds the member ids an @mention named. Empty means no one was
// named and every member is asked; otherwise only those members answer.
type ChannelRound struct {
	ID          string   `json:"id"`
	TopicID     string   `json:"topic_id"`
	State       string   `json:"state"`
	MemberIndex int      `json:"member_index"`
	Targets     []string `json:"targets"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
}

const (
	channelAuthorOwner = "owner"
	channelAuthorBot   = "bot"
	channelAuthorNote  = "note"
)

// MaxChannelNameBytes and MaxChannelDescriptionBytes bound the labels an
// operator types, so a channel list cannot be filled with arbitrary blobs.
const (
	MaxChannelNameBytes        = 200
	MaxChannelDescriptionBytes = 4000
	MaxChannelMessageBytes     = 32 * 1024
	MaxChannelMembers          = 64
)

func validChannelText(name, description string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= MaxChannelNameBytes &&
		len(description) <= MaxChannelDescriptionBytes
}

// InitChannelSchema creates the channel-side tables. It is idempotent and safe
// to call on every start, including on a database written by an older Sun.
func (s *Store) InitChannelSchema() error {
	if _, err := s.db.Exec(channelSchemaV1); err != nil {
		return err
	}
	// Databases written before rounds carried mention targets need the column
	// added in place; SQLite has no ADD COLUMN IF NOT EXISTS, so a "duplicate
	// column" failure is the already-migrated case.
	if _, err := s.db.Exec(`ALTER TABLE channel_rounds ADD COLUMN targets TEXT NOT NULL DEFAULT ''`); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		return err
	}
	return nil
}

const channelColumns = `id,name,description,revision,created_at,updated_at`

func scanChannel(row scanner) (Channel, error) {
	var c Channel
	err := row.Scan(&c.ID, &c.Name, &c.Description, &c.Revision, &c.CreatedAt, &c.UpdatedAt)
	if err == sql.ErrNoRows {
		err = ErrNotFound
	}
	c.MemberIDs = []string{}
	return c, err
}

func (s *Store) channelMembers(q querier, channelID string) ([]string, error) {
	rows, err := s.queryRows(q, `SELECT bot_id FROM channel_members WHERE channel_id=? ORDER BY position, added_at`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// queryRows runs a query through either the store or a transaction, so helpers
// can be shared by read paths and the tx-scoped mutators.
func (s *Store) queryRows(q querier, query string, args ...any) (*sql.Rows, error) {
	if tx, ok := q.(*sql.Tx); ok {
		return tx.Query(query, args...)
	}
	return s.db.Query(query, args...)
}

func (s *Store) ListChannels() ([]Channel, error) {
	rows, err := s.db.Query(`SELECT ` + channelColumns + ` FROM channels ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	out := []Channel{}
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	// Collected before closing: querying inside the loop would hold the only
	// connection the pool has (see QueuedLocalTasks).
	ids := make([]string, len(out))
	for i := range out {
		ids[i] = out[i].ID
	}
	rows.Close()
	if len(ids) == 0 {
		return out, nil
	}
	for i, id := range ids {
		members, err := s.channelMembers(s.db, id)
		if err != nil {
			return nil, err
		}
		out[i].MemberIDs = members
	}
	return out, nil
}

func (s *Store) GetChannel(id string) (Channel, error) {
	c, err := scanChannel(s.db.QueryRow(`SELECT `+channelColumns+` FROM channels WHERE id=?`, id))
	if err != nil {
		return c, err
	}
	members, err := s.channelMembers(s.db, id)
	if err != nil {
		return c, err
	}
	c.MemberIDs = members
	return c, nil
}

// CreateChannel makes a channel with an optional initial roster. Every roster
// bot must exist and not be deleted: a channel that names a bot nobody can
// reach would silently answer with fewer voices than the room shows.
func (s *Store) CreateChannel(name, description string, botIDs []string) (Channel, error) {
	name, description = strings.TrimSpace(name), strings.TrimSpace(description)
	if !validChannelText(name, description) {
		return Channel{}, ErrInvalid
	}
	now := time.Now().UTC().Format(time.RFC3339)
	c := Channel{ID: uuid.NewString(), Name: name, Description: description, Revision: 1, MemberIDs: []string{}, CreatedAt: now, UpdatedAt: now}
	tx, err := s.db.Begin()
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO channels(id,name,description,revision,created_at,updated_at) VALUES(?,?,?,?,?,?)`, c.ID, c.Name, c.Description, c.Revision, c.CreatedAt, c.UpdatedAt); err != nil {
		return Channel{}, err
	}
	if err = replaceChannelMembers(tx, c.ID, botIDs); err != nil {
		return Channel{}, err
	}
	members, err := s.channelMembers(tx, c.ID)
	if err != nil {
		return Channel{}, err
	}
	c.MemberIDs = members
	return c, tx.Commit()
}

// replaceChannelMembers rewrites the roster in one transaction. The order given
// is the speaking order, so it is stored as the position rather than sorted.
func replaceChannelMembers(tx *sql.Tx, channelID string, botIDs []string) error {
	if len(botIDs) > MaxChannelMembers {
		return ErrInvalid
	}
	seen := map[string]bool{}
	clean := make([]string, 0, len(botIDs))
	for _, id := range botIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return ErrInvalid
		}
		seen[id] = true
		clean = append(clean, id)
	}
	for _, botID := range clean {
		var kind string
		err := tx.QueryRow(`SELECT kind FROM bots WHERE id=? AND deleted=0`, botID).Scan(&kind)
		if err == sql.ErrNoRows {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if kind == Worker {
			// The built-in Worker only runs tasks other bots delegate to it. It
			// has no memory and no chat alias of its own, so it is not a room
			// member and cannot be asked to speak in one.
			return ErrInvalid
		}
	}
	if _, err := tx.Exec(`DELETE FROM channel_members WHERE channel_id=?`, channelID); err != nil {
		return err
	}
	for position, botID := range clean {
		if _, err := tx.Exec(`INSERT INTO channel_members(channel_id,bot_id,position) VALUES(?,?,?)`, channelID, botID, position); err != nil {
			return err
		}
	}
	return nil
}

// SetChannelMembers replaces the roster. Adding or removing a bot never touches
// the transcript: what was said stays said, and a removed bot simply stops
// being asked.
func (s *Store) SetChannelMembers(channelID string, botIDs []string) (Channel, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	if _, err = scanChannel(tx.QueryRow(`SELECT `+channelColumns+` FROM channels WHERE id=?`, channelID)); err != nil {
		return Channel{}, err
	}
	// Validated and written together, so a bad id leaves the roster untouched.
	if err = replaceChannelMembers(tx, channelID, botIDs); err != nil {
		return Channel{}, err
	}
	if _, err = tx.Exec(`UPDATE channels SET revision=revision+1, updated_at=? WHERE id=?`, time.Now().UTC().Format(time.RFC3339), channelID); err != nil {
		return Channel{}, err
	}
	c, err := scanChannel(tx.QueryRow(`SELECT `+channelColumns+` FROM channels WHERE id=?`, channelID))
	if err != nil {
		return c, err
	}
	if c.MemberIDs, err = s.channelMembers(tx, channelID); err != nil {
		return c, err
	}
	return c, tx.Commit()
}

// UpdateChannel applies a patch with an optimistic revision check.
func (s *Store) UpdateChannel(id string, revision int64, p ChannelPatch) (Channel, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Channel{}, err
	}
	defer tx.Rollback()
	c, err := scanChannel(tx.QueryRow(`SELECT `+channelColumns+` FROM channels WHERE id=?`, id))
	if err != nil {
		return c, err
	}
	if c.Revision != revision {
		return c, ErrConflict
	}
	if p.Name != nil {
		c.Name = strings.TrimSpace(*p.Name)
	}
	if p.Description != nil {
		c.Description = strings.TrimSpace(*p.Description)
	}
	if !validChannelText(c.Name, c.Description) {
		return c, ErrInvalid
	}
	if _, err = tx.Exec(`UPDATE channels SET name=?,description=?,revision=revision+1,updated_at=? WHERE id=?`, c.Name, c.Description, time.Now().UTC().Format(time.RFC3339), id); err != nil {
		return c, err
	}
	c.Revision++
	if c.MemberIDs, err = s.channelMembers(tx, id); err != nil {
		return c, err
	}
	return c, tx.Commit()
}

// DeleteChannel removes the channel with its topics, transcripts and rounds.
// Nothing outside the channel references them, and leaving orphan topics would
// only accumulate rows no route can reach.
func (s *Store) DeleteChannel(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM channel_messages WHERE topic_id IN (SELECT id FROM channel_topics WHERE channel_id=?)`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM channel_rounds WHERE topic_id IN (SELECT id FROM channel_topics WHERE channel_id=?)`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM channel_topics WHERE channel_id=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM channel_members WHERE channel_id=?`, id); err != nil {
		return err
	}
	r, err := tx.Exec(`DELETE FROM channels WHERE id=?`, id)
	if err = changed(r, err); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Topics ---------------------------------------------------------------

const channelTopicColumns = `id,channel_id,title,revision,created_at,updated_at`

func scanChannelTopic(row scanner) (ChannelTopic, error) {
	var t ChannelTopic
	err := row.Scan(&t.ID, &t.ChannelID, &t.Title, &t.Revision, &t.CreatedAt, &t.UpdatedAt)
	if err == sql.ErrNoRows {
		err = ErrNotFound
	}
	return t, err
}

func (s *Store) ListTopics(channelID string) ([]ChannelTopic, error) {
	rows, err := s.db.Query(`SELECT `+channelTopicColumns+` FROM channel_topics WHERE channel_id=? ORDER BY created_at, id`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChannelTopic{}
	for rows.Next() {
		t, err := scanChannelTopic(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) GetTopic(channelID, topicID string) (ChannelTopic, error) {
	return scanChannelTopic(s.db.QueryRow(`SELECT `+channelTopicColumns+` FROM channel_topics WHERE id=? AND channel_id=?`, topicID, channelID))
}

// TopicByID resolves a topic without its channel in hand. A topic id is
// unique, and a background worker holding only a topic id (a round) needs the
// channel it belongs to.
func (s *Store) TopicByID(topicID string) (ChannelTopic, error) {
	return scanChannelTopic(s.db.QueryRow(`SELECT `+channelTopicColumns+` FROM channel_topics WHERE id=?`, topicID))
}

func (s *Store) CreateTopic(channelID, title string) (ChannelTopic, error) {
	title = strings.TrimSpace(title)
	if title == "" || len(title) > MaxChannelNameBytes {
		return ChannelTopic{}, ErrInvalid
	}
	if _, err := s.GetChannel(channelID); err != nil {
		return ChannelTopic{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	t := ChannelTopic{ID: uuid.NewString(), ChannelID: channelID, Title: title, Revision: 1, CreatedAt: now, UpdatedAt: now}
	_, err := s.db.Exec(`INSERT INTO channel_topics(id,channel_id,title,revision,created_at,updated_at) VALUES(?,?,?,?,?,?)`, t.ID, t.ChannelID, t.Title, t.Revision, t.CreatedAt, t.UpdatedAt)
	return t, err
}

func (s *Store) RenameTopic(channelID, topicID, title string, revision int64) (ChannelTopic, error) {
	title = strings.TrimSpace(title)
	if title == "" || len(title) > MaxChannelNameBytes {
		return ChannelTopic{}, ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return ChannelTopic{}, err
	}
	defer tx.Rollback()
	t, err := scanChannelTopic(tx.QueryRow(`SELECT `+channelTopicColumns+` FROM channel_topics WHERE id=? AND channel_id=?`, topicID, channelID))
	if err != nil {
		return t, err
	}
	if t.Revision != revision {
		return t, ErrConflict
	}
	t.Title = title
	t.Revision++
	t.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if _, err = tx.Exec(`UPDATE channel_topics SET title=?,revision=revision+1,updated_at=? WHERE id=?`, t.Title, t.UpdatedAt, topicID); err != nil {
		return t, err
	}
	return t, tx.Commit()
}

func (s *Store) DeleteTopic(channelID, topicID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Membership is checked through the transaction: querying s.db while it is
	// open would wait for the transaction's own connection and deadlock.
	if _, err = scanChannelTopic(tx.QueryRow(`SELECT `+channelTopicColumns+` FROM channel_topics WHERE id=? AND channel_id=?`, topicID, channelID)); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM channel_messages WHERE topic_id=?`, topicID); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM channel_rounds WHERE topic_id=?`, topicID); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM channel_topics WHERE id=? AND channel_id=?`, topicID, channelID); err != nil {
		return err
	}
	return tx.Commit()
}

// --- Messages -------------------------------------------------------------

const channelMessageColumns = `seq,topic_id,author_kind,author_bot_id,author_name,content,error,round_id,created_at`

func scanChannelMessage(row scanner) (ChannelMessage, error) {
	var m ChannelMessage
	err := row.Scan(&m.Seq, &m.TopicID, &m.AuthorKind, &m.AuthorBotID, &m.AuthorName, &m.Content, &m.Error, &m.RoundID, &m.CreatedAt)
	if err == sql.ErrNoRows {
		err = ErrNotFound
	}
	return m, err
}

// ListChannelMessages returns a topic's messages in order, after a cursor. A
// limit of 0 means the default page.
func (s *Store) ListChannelMessages(topicID string, afterSeq int64, limit int) ([]ChannelMessage, error) {
	if topicID == "" || afterSeq < 0 {
		return nil, ErrInvalid
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.db.Query(`SELECT `+channelMessageColumns+` FROM channel_messages WHERE topic_id=? AND seq>? ORDER BY seq LIMIT ?`, topicID, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChannelMessage{}
	for rows.Next() {
		m, err := scanChannelMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AppendChannelMessage stores one message and returns it with its seq.
func (s *Store) AppendChannelMessage(m ChannelMessage) (ChannelMessage, error) {
	if m.TopicID == "" || strings.TrimSpace(m.Content) == "" || len(m.Content) > MaxChannelMessageBytes {
		return ChannelMessage{}, ErrInvalid
	}
	switch m.AuthorKind {
	case channelAuthorOwner, channelAuthorBot, channelAuthorNote:
	default:
		return ChannelMessage{}, ErrInvalid
	}
	if m.AuthorKind == channelAuthorBot && m.AuthorBotID == "" {
		return ChannelMessage{}, ErrInvalid
	}
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.Exec(`INSERT INTO channel_messages(topic_id,author_kind,author_bot_id,author_name,content,error,round_id,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		m.TopicID, m.AuthorKind, m.AuthorBotID, m.AuthorName, m.Content, m.Error, m.RoundID, now)
	if err != nil {
		return ChannelMessage{}, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return ChannelMessage{}, err
	}
	return scanChannelMessage(s.db.QueryRow(`SELECT `+channelMessageColumns+` FROM channel_messages WHERE seq=?`, seq))
}

// --- Rounds ---------------------------------------------------------------

const channelRoundColumns = `id,topic_id,state,member_index,targets,created_at,updated_at`

func scanChannelRound(row scanner) (ChannelRound, error) {
	var r ChannelRound
	var targets string
	err := row.Scan(&r.ID, &r.TopicID, &r.State, &r.MemberIndex, &targets, &r.CreatedAt, &r.UpdatedAt)
	if err == sql.ErrNoRows {
		err = ErrNotFound
	}
	r.Targets = splitTargets(targets)
	return r, err
}

func splitTargets(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func joinTargets(ids []string) string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return strings.Join(out, ",")
}

// EnqueueRound records that a topic owes answers to its members. A non-empty
// targets list names the members an @mention asked, and only those answer.
func (s *Store) EnqueueRound(topicID string, targets ...string) (ChannelRound, error) {
	if topicID == "" {
		return ChannelRound{}, ErrInvalid
	}
	now := time.Now().UTC().Format(time.RFC3339)
	r := ChannelRound{ID: uuid.NewString(), TopicID: topicID, State: "queued", Targets: splitTargets(joinTargets(targets)), CreatedAt: now, UpdatedAt: now}
	_, err := s.db.Exec(`INSERT INTO channel_rounds(id,topic_id,state,member_index,targets,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, r.ID, r.TopicID, r.State, r.MemberIndex, joinTargets(r.Targets), r.CreatedAt, r.UpdatedAt)
	return r, err
}

// NextQueuedRound returns the oldest round waiting to run, if any, skipping
// topics that already have a round in progress. One round per topic at a time
// keeps each member's answers in the order the owner's messages arrived, while
// other topics still run in parallel.
func (s *Store) NextQueuedRound() (ChannelRound, error) {
	return scanChannelRound(s.db.QueryRow(`SELECT ` + channelRoundColumns + ` FROM channel_rounds r
		WHERE r.state='queued' AND NOT EXISTS(
			SELECT 1 FROM channel_rounds running WHERE running.topic_id=r.topic_id AND running.state='running')
		ORDER BY r.created_at, r.rowid LIMIT 1`))
}

// ClaimRound moves a queued round to running so only one worker answers it.
// Rounds are claimed oldest-first, which keeps each member's answers in the
// order the owner's messages arrived.
func (s *Store) ClaimRound(id string) (ChannelRound, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return ChannelRound{}, err
	}
	defer tx.Rollback()
	r, err := scanChannelRound(tx.QueryRow(`SELECT `+channelRoundColumns+` FROM channel_rounds WHERE id=?`, id))
	if err != nil {
		return r, err
	}
	if r.State != "queued" {
		return r, ErrConflict
	}
	r.State = "running"
	r.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if _, err = tx.Exec(`UPDATE channel_rounds SET state='running',updated_at=? WHERE id=? AND state='queued'`, r.UpdatedAt, id); err != nil {
		return r, err
	}
	return r, tx.Commit()
}

// SetRoundMemberIndex records how far a round has got through the roster.
func (s *Store) SetRoundMemberIndex(id string, index int) error {
	if index < 0 {
		return ErrInvalid
	}
	return changed(s.db.Exec(`UPDATE channel_rounds SET member_index=?,updated_at=? WHERE id=?`, index, time.Now().UTC().Format(time.RFC3339), id))
}

// FinishRound settles a round. Only a running round settles, so a round cannot
// be finished twice or overwritten after a restart marked it failed.
func (s *Store) FinishRound(id, state string) error {
	if state != "completed" && state != "failed" {
		return ErrInvalid
	}
	return changed(s.db.Exec(`UPDATE channel_rounds SET state=?,updated_at=? WHERE id=? AND state='running'`, state, time.Now().UTC().Format(time.RFC3339), id))
}

// ListRounds returns a topic's rounds, oldest first. Diagnostics and tests use
// it; no request handler needs it.
func (s *Store) ListRounds(topicID string) ([]ChannelRound, error) {
	rows, err := s.db.Query(`SELECT `+channelRoundColumns+` FROM channel_rounds WHERE topic_id=? ORDER BY created_at, rowid`, topicID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChannelRound{}
	for rows.Next() {
		r, err := scanChannelRound(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ActiveRoundForTopic reports whether a topic still has an unfinished round, so
// the client knows to keep polling for replies.
func (s *Store) ActiveRoundForTopic(topicID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM channel_rounds WHERE topic_id=? AND state IN('queued','running')`, topicID).Scan(&n)
	return n > 0, err
}

// FailStaleRounds settles every round left in flight by a process that
// stopped, and leaves a note in each affected room. A round is not resumed
// because its answers may already have been delivered to some members:
// finishing it could ask them twice, and dropping it silently would leave the
// owner's message unanswered with no explanation.
func (s *Store) FailStaleRounds() error {
	return s.failRounds(`SELECT `+channelRoundColumns+` FROM channel_rounds WHERE state IN('queued','running')`,
		"This round was interrupted by a restart before every member had answered.")
}

// FailStaleRoundsOlderThan settles running rounds that have shown no sign of
// life for longer than [d], and leaves a note in each affected room.
//
// It is the periodic sweep for a round whose worker is gone while the process
// keeps running: nothing else would settle it, so the topic would report
// "still answering" forever and every client would poll it indefinitely.
//
// Only running rounds are swept. A round's updated_at is stamped on its claim
// and on every member advance, so silence past [d] means no worker is
// advancing it; a queued round is simply waiting its turn behind the topic's
// current round, which can legitimately take a long time, and drain claims it
// as soon as the topic frees up.
//
// [d] must therefore be wider than a single member's deadline, or a slow but
// healthy answer would be cut off mid-flight.
func (s *Store) FailStaleRoundsOlderThan(d time.Duration) error {
	if d <= 0 {
		return ErrInvalid
	}
	cutoff := time.Now().UTC().Add(-d).Format(time.RFC3339)
	return s.failRounds(`SELECT `+channelRoundColumns+` FROM channel_rounds WHERE state='running' AND updated_at<?`,
		"This round stopped answering before every member had replied.", cutoff)
}

func (s *Store) failRounds(query, note string, args ...any) error {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return err
	}
	var stale []ChannelRound
	for rows.Next() {
		r, err := scanChannelRound(rows)
		if err != nil {
			rows.Close()
			return err
		}
		stale = append(stale, r)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, r := range stale {
		if _, err := s.db.Exec(`UPDATE channel_rounds SET state='failed',updated_at=? WHERE id=? AND state IN('queued','running')`, now, r.ID); err != nil {
			return err
		}
		_, err := s.AppendChannelMessage(ChannelMessage{
			TopicID: r.TopicID, AuthorKind: channelAuthorNote, AuthorName: "Sun",
			Content: note,
			RoundID: r.ID,
		})
		if err != nil {
			return err
		}
	}
	return nil
}
