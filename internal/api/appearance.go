package api

// Appearance pictures: the person's own avatar, a background shared by the
// whole app, and one avatar and background per bot.
//
// They live on Sun so the same pictures follow the person between devices, and
// they are deliberately the only pictures Sun stores: nothing a bot says or
// does reads them, and no delivery, prompt or tool path consults them. A client
// writes the image bytes to a slot and reads them back by URL; a slot holds one
// image, so writing it again replaces what was there.
//
// Beside the pictures sit the look choices that are not pictures -- the display
// name, the built-in avatar ids, the background kind and its opacity -- under
// /api/appearance/preferences. They follow the same rule: Sun keeps them so
// they travel between devices, and nothing about a bot's behaviour reads them.
//
// The routes sit under the owner-authenticated API like the rest of the
// dashboard, which is what keeps a background picture from being readable by
// anyone who can reach the port. The bytes are fetched by URL rather than
// embedded in the list response, so listing what exists never means downloading
// every picture.

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"tresorbot/internal/store"
)

// appearanceRoute serves /api/appearance and everything under it:
//
//	GET    /api/appearance                          what exists
//	GET    /api/appearance/preferences              the stored choices
//	PUT    /api/appearance/preferences              store choices, merged
//	GET    /api/appearance/{slot}                   the person's own picture
//	PUT    /api/appearance/{slot}                   replace it with the request body
//	DELETE /api/appearance/{slot}                   remove it
//	GET    /api/appearance/bots/{bot}/{slot}        one bot's picture
//	PUT    /api/appearance/bots/{bot}/{slot}        replace it
//	DELETE /api/appearance/bots/{bot}/{slot}        remove it
//
// `preferences` is matched before the slot cases: it sits at the same depth as a
// slot name, so the reserved word has to win over "treat the segment as a slot".
func (a *API) appearanceRoute(w http.ResponseWriter, r *http.Request, parts []string) {
	switch {
	case len(parts) == 1:
		if r.Method != "GET" {
			writeErr(w, 405, "method not allowed")
			return
		}
		assets, err := a.s.ListAppearance(r.URL.Query().Get("bot_id"))
		if err != nil {
			respond(w, nil, err)
			return
		}
		out := make([]map[string]any, 0, len(assets))
		for _, asset := range assets {
			out = append(out, appearanceView(asset))
		}
		jsonOut(w, 200, map[string]any{"assets": out})
		return
	case len(parts) == 2 && parts[1] == appearancePreferencesPath:
		a.appearancePreferences(w, r)
		return
	case len(parts) == 2:
		a.appearanceSlot(w, r, store.AppearanceScopeOwner, "", parts[1])
		return
	case len(parts) == 4 && parts[1] == "bots":
		a.appearanceSlot(w, r, store.AppearanceScopeBot, parts[2], parts[3])
		return
	}
	writeErr(w, 404, "not found")
}

// appearancePreferencesPath is the reserved segment under /api/appearance that
// addresses the choices which are not pictures.
const appearancePreferencesPath = "preferences"

// appearancePreferences reads or writes the stored look choices.
//
// The request carries full keys (`owner.display_name`, `bot.<id>.avatar_id`)
// and their values; Sun stamps the write with its own clock and answers with
// everything stored, so a client merges against what Sun actually kept rather
// than against what it hoped to write.
func (a *API) appearancePreferences(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		prefs, err := a.s.ListAppearancePreferences()
		if err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, map[string]any{"preferences": prefs})
	case "PUT":
		var body struct {
			Preferences []store.AppearancePreference `json:"preferences"`
		}
		if !decode(w, r, &body) {
			return
		}
		prefs, err := a.s.PutAppearancePreferences(body.Preferences)
		if err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, map[string]any{"preferences": prefs})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// appearanceView is how one stored picture describes itself to a client: what
// it is, how big it is, and where to fetch the bytes. A person's own picture
// carries no owner id because there is only one person.
func appearanceView(asset store.AppearanceAsset) map[string]any {
	view := map[string]any{
		"scope":        asset.Scope,
		"slot":         asset.Slot,
		"content_type": asset.ContentType,
		"size":         asset.Size,
		"digest":       asset.Digest,
		"updated_at":   asset.UpdatedAt,
		"url":          store.AppearanceURL(asset),
	}
	if asset.OwnerID != "" {
		view["owner_id"] = asset.OwnerID
	}
	return view
}

// appearanceSlot reads, replaces or clears one picture.
func (a *API) appearanceSlot(w http.ResponseWriter, r *http.Request, scope, ownerID, slot string) {
	switch r.Method {
	case "GET", "HEAD":
		asset, data, err := a.s.GetAppearance(scope, ownerID, slot)
		if err != nil {
			respond(w, nil, err)
			return
		}
		// The digest names the exact bytes, so a client that already holds this
		// picture is told to keep the copy it has.
		w.Header().Set("ETag", `"`+asset.Digest+`"`)
		w.Header().Set("Cache-Control", "private, max-age=0, must-revalidate")
		if strings.Contains(r.Header.Get("If-None-Match"), asset.Digest) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", asset.ContentType)
		w.Header().Set("Content-Length", strconv.FormatInt(asset.Size, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method == "HEAD" {
			return
		}
		_, _ = w.Write(data)
	case "PUT":
		// The picture is the request body rather than a JSON wrapper: the client
		// already has the bytes, and turning them into text first would only make
		// the upload bigger.
		body := http.MaxBytesReader(w, r.Body, store.MaxAppearanceBytes)
		data, err := io.ReadAll(body)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeErr(w, 413, "picture is larger than the limit")
				return
			}
			writeErr(w, 400, "picture could not be read")
			return
		}
		var asset store.AppearanceAsset
		if scope == store.AppearanceScopeOwner {
			asset, err = a.s.PutOwnerAppearance(slot, data)
		} else {
			asset, err = a.s.PutBotAppearance(ownerID, slot, data)
		}
		if err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, appearanceView(asset))
	case "DELETE":
		if err := a.s.DeleteAppearance(scope, ownerID, slot); err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, map[string]bool{"ok": true})
	default:
		writeErr(w, 405, "method not allowed")
	}
}
