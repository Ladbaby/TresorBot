package store

// Appearance is the look a client shows around each bot: the user's own avatar,
// a background used across the whole app, and a bot's own avatar and
// background.
//
// It is kept on Sun rather than in the client so the same pictures follow a
// person between devices. Nothing here affects what a bot says or does: no
// prompt, delivery or tool path reads it. That is why these rows carry their
// own bytes rather than living on the bot record.
//
// A slot is addressed by a scope ("owner" for the person's own pictures, "bot"
// for one bot's), an owner id (empty for the person, a bot id otherwise) and a
// slot name ("avatar" or "background"). One slot holds one image: writing it
// again replaces the previous one, so there is no revision to guard -- the last
// write is the picture shown.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
)

// Slot names. They are the URL path segment a client writes to, so they stay
// short and lowercase.
const (
	AppearanceAvatar     = "avatar"
	AppearanceBackground = "background"
)

// MaxAppearanceBytes bounds one image. A phone wallpaper is a few megabytes at
// worst; a limit here keeps one client from filling Sun's disk by accident.
const MaxAppearanceBytes = 8 << 20

// Refusals a client can act on. Their text is shown to a person, so it names
// what to change rather than which check failed.
var (
	ErrAppearanceFormat = errors.New("use a PNG, JPEG, WebP, GIF or BMP picture")
	ErrAppearanceSize   = errors.New("the picture is empty or larger than 8 MB")
)

// AppearanceAsset is an image stored for one slot, without its bytes.
type AppearanceAsset struct {
	Scope       string `json:"scope"`
	OwnerID     string `json:"owner_id,omitempty"`
	Slot        string `json:"slot"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Digest      string `json:"digest"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// AppearanceURL is the path a client fetches this slot's bytes from. It is
// returned with the metadata so a client never has to build the path itself.
func AppearanceURL(a AppearanceAsset) string {
	if a.Scope == "bot" {
		return "/api/appearance/bots/" + a.OwnerID + "/" + a.Slot
	}
	return "/api/appearance/" + a.Slot
}

// appearanceScopes are the two kinds of owner a slot belongs to.
const (
	AppearanceScopeOwner = "owner"
	AppearanceScopeBot   = "bot"
)

func validAppearanceSlot(slot string) bool {
	return slot == AppearanceAvatar || slot == AppearanceBackground
}

// imageContentType reports the image type a browser would sniff from the bytes.
//
// The client's own Content-Type is not trusted: it is advice, and a value the
// browser will not treat as an image would leave the slot stored but unusable.
// Only formats every browser shows are accepted, which is what lets the read
// path serve the stored type back without letting an upload pick it.
func imageContentType(data []byte) (string, bool) {
	switch ct := http.DetectContentType(data); ct {
	case "image/png", "image/jpeg", "image/webp", "image/gif", "image/bmp":
		return ct, true
	}
	return "", false
}

// PutOwnerAppearance stores the image for the person's own avatar or app
// background.
func (s *Store) PutOwnerAppearance(slot string, data []byte) (AppearanceAsset, error) {
	return s.putAppearance(AppearanceScopeOwner, "", slot, data)
}

// PutBotAppearance stores the image for one bot's avatar or background.
func (s *Store) PutBotAppearance(botID, slot string, data []byte) (AppearanceAsset, error) {
	if botID == "" {
		return AppearanceAsset{}, ErrInvalid
	}
	if _, err := s.GetBot(botID); err != nil {
		return AppearanceAsset{}, err
	}
	return s.putAppearance(AppearanceScopeBot, botID, slot, data)
}

func (s *Store) putAppearance(scope, ownerID, slot string, data []byte) (AppearanceAsset, error) {
	if !validAppearanceSlot(slot) || len(ownerID) > 256 {
		return AppearanceAsset{}, ErrInvalid
	}
	if len(data) == 0 || len(data) > MaxAppearanceBytes {
		return AppearanceAsset{}, ErrAppearanceSize
	}
	contentType, ok := imageContentType(data)
	if !ok {
		return AppearanceAsset{}, ErrAppearanceFormat
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	tx, err := s.db.Begin()
	if err != nil {
		return AppearanceAsset{}, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO appearance_assets(scope,owner_id,slot,content_type,data,size,digest)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(scope,owner_id,slot) DO UPDATE SET
			content_type=excluded.content_type,
			data=excluded.data,
			size=excluded.size,
			digest=excluded.digest,
			updated_at=CURRENT_TIMESTAMP`,
		scope, ownerID, slot, contentType, data, len(data), digest); err != nil {
		return AppearanceAsset{}, err
	}
	asset := AppearanceAsset{Scope: scope, OwnerID: ownerID, Slot: slot, ContentType: contentType, Size: int64(len(data)), Digest: digest}
	if err = tx.QueryRow(`SELECT updated_at FROM appearance_assets WHERE scope=? AND owner_id=? AND slot=?`, scope, ownerID, slot).Scan(&asset.UpdatedAt); err != nil {
		return AppearanceAsset{}, err
	}
	if err = tx.Commit(); err != nil {
		return AppearanceAsset{}, err
	}
	return asset, nil
}

// GetAppearance returns one stored image and its metadata.
func (s *Store) GetAppearance(scope, ownerID, slot string) (AppearanceAsset, []byte, error) {
	if !validAppearanceSlot(slot) {
		return AppearanceAsset{}, nil, ErrInvalid
	}
	var asset AppearanceAsset
	var data []byte
	err := s.db.QueryRow(`SELECT content_type,data,size,digest,updated_at FROM appearance_assets WHERE scope=? AND owner_id=? AND slot=?`, scope, ownerID, slot).
		Scan(&asset.ContentType, &data, &asset.Size, &asset.Digest, &asset.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AppearanceAsset{}, nil, ErrNotFound
	}
	if err != nil {
		return AppearanceAsset{}, nil, err
	}
	asset.Scope, asset.OwnerID, asset.Slot = scope, ownerID, slot
	return asset, data, nil
}

// GetOwnerAppearance returns the person's own avatar or app background.
func (s *Store) GetOwnerAppearance(slot string) (AppearanceAsset, []byte, error) {
	return s.GetAppearance(AppearanceScopeOwner, "", slot)
}

// GetBotAppearance returns one bot's avatar or background.
func (s *Store) GetBotAppearance(botID, slot string) (AppearanceAsset, []byte, error) {
	if botID == "" {
		return AppearanceAsset{}, nil, ErrInvalid
	}
	if _, err := s.GetBot(botID); err != nil {
		return AppearanceAsset{}, nil, err
	}
	return s.GetAppearance(AppearanceScopeBot, botID, slot)
}

// DeleteAppearance removes one slot. Deleting a slot that is already empty is
// not an error: the client asked for it to be gone, and it is.
func (s *Store) DeleteAppearance(scope, ownerID, slot string) error {
	if !validAppearanceSlot(slot) {
		return ErrInvalid
	}
	_, err := s.db.Exec(`DELETE FROM appearance_assets WHERE scope=? AND owner_id=? AND slot=?`, scope, ownerID, slot)
	return err
}

// ListAppearance returns every stored slot without its bytes, so a client can
// see what exists in one request instead of probing each slot.
//
// Naming a bot returns the person's own slots plus that bot's, so one call
// answers "what does this screen need to draw". Naming no bot returns every
// slot: a client reconciling its whole cache has to see each bot's pictures
// too, and asking once per bot would leave a bot whose id the client has not
// learned yet invisible.
func (s *Store) ListAppearance(botID string) ([]AppearanceAsset, error) {
	query := `SELECT scope,owner_id,slot,content_type,size,digest,updated_at FROM appearance_assets`
	args := []any{}
	if botID != "" {
		query += ` WHERE scope=? OR (scope=? AND owner_id=?)`
		args = append(args, AppearanceScopeOwner, AppearanceScopeBot, botID)
	}
	rows, err := s.db.Query(query+` ORDER BY scope,slot`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AppearanceAsset{}
	for rows.Next() {
		var a AppearanceAsset
		if err = rows.Scan(&a.Scope, &a.OwnerID, &a.Slot, &a.ContentType, &a.Size, &a.Digest, &a.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	// Sorted so two calls with the same stored images answer in the same order.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		if out[i].Slot != out[j].Slot {
			return out[i].Slot < out[j].Slot
		}
		return out[i].OwnerID < out[j].OwnerID
	})
	return out, nil
}

// deleteBotAppearance drops a bot's images when the bot itself is deleted, so a
// deleted bot leaves no pictures behind that no request can reach.
func deleteBotAppearance(tx *sql.Tx, botID string) error {
	_, err := tx.Exec(`DELETE FROM appearance_assets WHERE scope=? AND owner_id=?`, AppearanceScopeBot, botID)
	return err
}
