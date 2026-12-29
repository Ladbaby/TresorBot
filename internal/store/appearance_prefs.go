package store

// Appearance preferences are the client's look choices that are not pictures:
// the person's display name and built-in avatar, and each bot's built-in
// avatar, background kind and background opacity.
//
// They live beside the picture slots for the same reason: a choice made on one
// device should show up on the next. Each choice is its own row rather than one
// blob for the whole client, so two devices that each changed a different
// choice keep both changes instead of one device's last write discarding the
// other's. The timestamp is Sun's own clock, stamped when the write arrives,
// which is what lets a client tell "I changed this on this device" apart from
// "another device changed this since I last looked".

import (
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
)

// MaxAppearancePreferenceValue bounds one value. Every value is a short scalar
// (a name, an avatar id, a kind, an opacity), so this is generous.
const MaxAppearancePreferenceValue = 1024

// MaxAppearancePreferences bounds how many choices one write may carry, which
// keeps a client from turning one request into an unbounded insert.
const MaxAppearancePreferences = 512

// ErrAppearancePreference refuses a malformed key or an oversized value.
var ErrAppearancePreference = errors.New("invalid appearance preference")

// AppearancePreference is one stored choice: what it is, what it is set to and
// when Sun last accepted a write for it.
type AppearancePreference struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	UpdatedMs int64  `json:"updated_ms"`
}

// validPreferenceKey keeps keys to the dotted lowercase shape the client
// builds (`owner.display_name`, `bot.<id>.background.kind`), so a key can be
// listed back without any escaping and cannot be used to smuggle anything past
// a prefix match.
func validPreferenceKey(key string) bool {
	if key == "" || len(key) > 128 {
		return false
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return !strings.HasPrefix(key, ".") && !strings.Contains(key, "..")
}

// ListAppearancePreferences returns every stored choice, ordered by key.
func (s *Store) ListAppearancePreferences() ([]AppearancePreference, error) {
	rows, err := s.db.Query(`SELECT key,value,updated_ms FROM appearance_preferences ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AppearancePreference{}
	for rows.Next() {
		var p AppearancePreference
		if err = rows.Scan(&p.Key, &p.Value, &p.UpdatedMs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// PutAppearancePreferences stores the given choices and returns everything
// stored afterwards, so a client sees the merged result without a second call.
//
// Writing a key again replaces its value: the last write is the choice kept.
func (s *Store) PutAppearancePreferences(entries []AppearancePreference) ([]AppearancePreference, error) {
	if len(entries) > MaxAppearancePreferences {
		return nil, ErrAppearancePreference
	}
	for _, entry := range entries {
		if !validPreferenceKey(entry.Key) || len(entry.Value) > MaxAppearancePreferenceValue {
			return nil, ErrAppearancePreference
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// One timestamp for the whole write: every choice in a single request was
	// decided together, and two devices writing at once then order by Sun's
	// clock rather than by what either device's own clock claimed.
	now := time.Now().UnixMilli()
	for _, entry := range entries {
		if _, err = tx.Exec(`INSERT INTO appearance_preferences(key,value,updated_ms) VALUES(?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_ms=excluded.updated_ms
			WHERE excluded.updated_ms >= appearance_preferences.updated_ms`,
			entry.Key, entry.Value, now); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	out, err := s.ListAppearancePreferences()
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// deleteBotAppearancePreferences drops one bot's choices when the bot itself is
// deleted, so a deleted bot leaves nothing behind that no request can reach.
func deleteBotAppearancePreferences(tx *sql.Tx, botID string) error {
	_, err := tx.Exec(`DELETE FROM appearance_preferences WHERE key LIKE ?`, "bot."+botID+".%")
	return err
}
