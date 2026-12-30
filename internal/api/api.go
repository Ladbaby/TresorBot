package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"tresorbot/internal/environments"
	"tresorbot/internal/memory"
	"tresorbot/internal/ownerauth"
	"tresorbot/internal/store"
	"tresorbot/internal/tresor"
)

type Options struct {
	AdminPassword, BindAddr, MemoryRoot string
	RunnerStatus                        func(string) string
	RunnerChanged                       func(string)
	TasksChanged                        func()
	OwnerAuth                           *ownerauth.Store
	// Environments is Sun's environment subsystem, or nil when it is disabled. Nil is a
	// supported state, not an error: the dashboard must render for an owner who
	// has never configured an input.
	Environments *environments.Manager
	// EnvironmentsDir is the catalogue path shown in the dashboard.
	EnvironmentsDir string
	// Tresor returns the current model gateway admin client and the bridge
	// pipeline built from the settings in force. A getter rather than values so
	// the Connect Tresor form can pair the gateway while Sun is running.
	Tresor func() (TresorAdmin, string)
	// Pairing serves the Connect Tresor form's probe and connect actions. Nil
	// disables the card's action buttons with a clear error.
	Pairing TresorPairing
	// PairingState reports what the Connect Tresor form should show before the
	// operator types anything: the configured gateway URL and whether a
	// password is on file. The stored password itself is never returned.
	PairingState func() any
	// Channels is the round worker the channel routes nudge after a message is
	// posted. Nil disables /api/channels with a clear 503 rather than leaving
	// the routes half-working.
	Channels ChannelRounds
}

// ChannelRounds is the slice of the channel worker the API needs: admitting a
// round is a store write, and the worker has to be woken to run it.
type ChannelRounds interface {
	Wake()
}

// TresorPairing is the slice of gateway pairing the dashboard needs.
type TresorPairing interface {
	ProbeTresor(ctx context.Context, url, adminPassword string) (any, error)
	ConnectTresor(ctx context.Context, url, adminPassword, publicURL, downstreamID, outputModelID string) (any, error)
}

// TresorAdmin is the slice of the gateway the dashboard needs. It is an interface
// so the API can be tested without a running Tresor.
type TresorAdmin interface {
	Register(ctx context.Context, req tresor.Request) (tresor.Report, error)
}
type API struct {
	s        *store.Store
	m        *memory.Store
	o        Options
	mu       sync.Mutex
	sessions map[string]bool
}

func New(s *store.Store, m *memory.Store, o Options) http.Handler {
	a := &API{s: s, m: m, o: o, sessions: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", a.route)
	mux.Handle("/", ui())
	return mux
}
func (a *API) loopback() bool {
	host, _, e := net.SplitHostPort(a.o.BindAddr)
	if e != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// proxied reports whether the request carries any forwarding header.
//
// A loopback listener is not proof the caller is local: the usual deployment is
// nginx on the same host proxying to a loopback-bound Sun, so every request on
// that path is loopback at the socket and internet-originated in reality. Any
// forwarding header means a proxy is in front of us, and the password-free
// loopback shortcut must not apply. A client sending these headers directly to
// a loopback Sun only makes itself require the password, which is fail-closed.
func proxied(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Real-IP", "Forwarded"} {
		if r.Header.Get(h) != "" {
			return true
		}
	}
	return false
}

// trustedDirect reports whether a request may use password-free owner access.
//
// Password-free access is only for a direct loopback caller: the owner on the
// same machine with no proxy in between.
func (a *API) trustedDirect(r *http.Request) bool {
	return a.loopback() && !proxied(r)
}

// secureRequest reports whether the client reached us over HTTPS, directly or
// through a TLS-terminating proxy. Behind nginx r.TLS is nil on the upstream
// connection, so the Secure cookie flag must also honour X-Forwarded-Proto or
// the session cookie would be issued without it. Trusting that header here is
// safe: it only ever adds the Secure flag, never removes protection.
func secureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if v := r.Header.Get("X-Forwarded-Proto"); v != "" {
		first := strings.TrimSpace(strings.Split(v, ",")[0])
		return strings.EqualFold(first, "https")
	}
	return false
}
func (a *API) route(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/health" {
		if r.Method != "GET" {
			writeErr(w, 405, "method not allowed")
			return
		}
		if e := a.s.Ping(); e != nil {
			writeErr(w, 503, "unavailable")
			return
		}
		jsonOut(w, 200, map[string]any{"ok": true})
		return
	}
	if r.URL.Path == "/api/auth/status" {
		if r.Method != "GET" {
			writeErr(w, 405, "method not allowed")
			return
		}
		csrf := cookie(r, "owner_csrf")
		if csrf == "" {
			csrf = token()
		}
		http.SetCookie(w, &http.Cookie{Name: "owner_csrf", Value: csrf, Path: "/", SameSite: http.SameSiteStrictMode, Secure: secureRequest(r)})
		authenticated := a.auth(r)
		if authenticated {
			a.renewSession(w, r)
		}
		jsonOut(w, 200, map[string]any{"authenticated": authenticated, "password_required": a.o.AdminPassword != "" || !a.trustedDirect(r), "csrf_token": csrf})
		return
	}
	if r.URL.Path == "/api/auth/login" && r.Method == "POST" {
		var v struct {
			Password string `json:"password"`
		}
		if !decode(w, r, &v) {
			return
		}
		if a.o.AdminPassword != "" && subtle.ConstantTimeCompare([]byte(v.Password), []byte(a.o.AdminPassword)) != 1 {
			writeErr(w, 401, "invalid credentials")
			return
		}
		if a.o.AdminPassword == "" && !a.trustedDirect(r) {
			writeErr(w, 403, "password required")
			return
		}
		id, err := a.issueSession()
		if err != nil {
			log.Printf("owner auth session issue failed")
			writeErr(w, 503, "authentication unavailable")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "owner_session", Value: id, Path: "/", HttpOnly: true, MaxAge: int(ownerauth.SessionLifetime.Seconds()), Expires: time.Now().Add(ownerauth.SessionLifetime), SameSite: http.SameSiteStrictMode, Secure: secureRequest(r)})
		jsonOut(w, 200, map[string]bool{"ok": true})
		return
	}
	if r.URL.Path == "/api/auth/logout" && r.Method == "POST" {
		if !a.mutation(r) {
			writeErr(w, 403, "request rejected")
			return
		}
		if e := a.revokeSession(cookie(r, "owner_session")); e != nil {
			log.Printf("owner auth session revoke failed")
			writeErr(w, 503, "authentication unavailable")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "owner_session", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secureRequest(r)})
		jsonOut(w, 200, map[string]bool{"ok": true})
		return
	}
	if !a.auth(r) {
		writeErr(w, 401, "authentication required")
		return
	}
	a.renewSession(w, r)
	if mutation(r.Method) && !a.mutation(r) {
		writeErr(w, 403, "request rejected")
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/")
	parts := strings.Split(p, "/")
	switch parts[0] {
	case "bots":
		a.bots(w, r, parts)
	case "tasks":
		a.tasks(w, r, parts)
	case "conversations":
		a.conversationRoute(w, r, parts)
	case "runners":
		a.runners(w, r, parts)
	case "memory":
		a.mem(w, r)
	case "settings":
		a.settings(w, r)
	case "events":
		a.events(w, r)
	case "environments":
		a.environmentsRoute(w, r, parts)
	case "channels":
		a.channelsRoute(w, r, parts)
	case "appearance":
		a.appearanceRoute(w, r, parts)
	case "tresor":
		// GET /api/tresor is the pairing form's starting state; the two POST
		// routes are probe and connect. Modelled as subresources of one object
		// rather than verbs at the top level.
		if len(parts) == 1 {
			a.tresorPairingState(w, r)
			return
		}
		a.tresorPairing(w, r, parts)
	default:
		writeErr(w, 404, "not found")
	}
}
func token() string { b := make([]byte, 32); _, _ = rand.Read(b); return hex.EncodeToString(b) }
func cookie(r *http.Request, n string) string {
	c, e := r.Cookie(n)
	if e != nil {
		return ""
	}
	return c.Value
}
func (a *API) auth(r *http.Request) bool {
	if a.o.AdminPassword == "" && a.trustedDirect(r) {
		return true
	}
	id := cookie(r, "owner_session")
	if id == "" {
		return false
	}
	if a.o.OwnerAuth != nil {
		ok, err := a.o.OwnerAuth.Valid(id)
		if err != nil {
			log.Printf("owner auth validation failed")
			return false
		}
		return ok
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[id]
}
func (a *API) issueSession() (string, error) {
	if a.o.OwnerAuth != nil {
		return a.o.OwnerAuth.Issue()
	}
	id := token()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessions[id] = true
	return id, nil
}
func (a *API) revokeSession(id string) error {
	if a.o.OwnerAuth != nil {
		return a.o.OwnerAuth.Revoke(id)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, id)
	return nil
}
func (a *API) renewSession(w http.ResponseWriter, r *http.Request) {
	id := cookie(r, "owner_session")
	if id == "" {
		return
	}
	if a.o.OwnerAuth != nil {
		if err := a.o.OwnerAuth.Renew(id); err != nil {
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: "owner_session", Value: id, Path: "/", HttpOnly: true, MaxAge: int(ownerauth.SessionLifetime.Seconds()), Expires: time.Now().Add(ownerauth.SessionLifetime), SameSite: http.SameSiteStrictMode, Secure: secureRequest(r)})
}
func (a *API) mutation(r *http.Request) bool {
	c, e := r.Cookie("owner_csrf")
	return e == nil && c.Value != "" && subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.Header.Get("X-CSRF-Token"))) == 1
}
func mutation(m string) bool { return m != "GET" && m != "HEAD" && m != "OPTIONS" }
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		writeErr(w, 400, "invalid request")
		return false
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		writeErr(w, 400, "invalid request")
		return false
	}
	return true
}

// settings serves the service-level configuration. Streaming options only
// shape response content; streaming behavior is always governed by the
// client's request.
func (a *API) settings(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "PUT" {
		writeErr(w, 405, "method not allowed")
		return
	}
	cfg, err := a.s.StreamSettings()
	if err != nil {
		writeErr(w, 503, "lookup unavailable")
		return
	}
	if r.Method == "PUT" {
		var patch struct {
			StreamHeartbeat        *bool   `json:"stream_heartbeat"`
			StreamShowIntermediate *bool   `json:"stream_show_intermediate"`
			StreamActivity         *string `json:"stream_activity"`
		}
		if !decode(w, r, &patch) {
			return
		}
		if patch.StreamHeartbeat != nil {
			cfg.Heartbeat = *patch.StreamHeartbeat
		}
		if patch.StreamShowIntermediate != nil {
			cfg.ShowIntermediate = *patch.StreamShowIntermediate
		}
		if patch.StreamActivity != nil {
			text := strings.TrimSpace(*patch.StreamActivity)
			if text == "" {
				writeErr(w, 400, "activity text required")
				return
			}
			if len(text) > 200 {
				writeErr(w, 400, "activity text too long")
				return
			}
			cfg.Activity = text
		}
		if err := a.s.SetStreamSettings(cfg); err != nil {
			writeErr(w, 503, "settings unavailable")
			return
		}
	}
	jsonOut(w, 200, map[string]any{"bind_addr": a.o.BindAddr, "memory_root": a.o.MemoryRoot, "retention": "records are retained",
		"stream_heartbeat": cfg.Heartbeat, "stream_show_intermediate": cfg.ShowIntermediate, "stream_activity": cfg.Activity})
}

func jsonOut(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func writeErr(w http.ResponseWriter, status int, s string) {
	code := "request_failed"
	switch status {
	case 400:
		code = "invalid_request"
	case 401:
		code = "authentication_required"
	case 403:
		code = "forbidden"
	case 404:
		code = "not_found"
	case 405:
		code = "method_not_allowed"
	case 409:
		code = "conflict"
	case 413:
		code = "too_large"
	case 500:
		code = "internal_error"
	case 503:
		code = "unavailable"
	}
	jsonOut(w, status, map[string]any{"error": s, "code": code, "message": s, "retryable": status == 503})
}
func errStatus(e error) int {
	if errors.Is(e, store.ErrDisabled) {
		return 409
	}
	if errors.Is(e, store.ErrNotFound) || errors.Is(e, memory.ErrNotFound) {
		return 404
	}
	if errors.Is(e, store.ErrConflict) || errors.Is(e, memory.ErrConflict) {
		return 409
	}
	if errors.Is(e, store.ErrInvalid) || errors.Is(e, memory.ErrInvalid) {
		return 400
	}
	if errors.Is(e, store.ErrAppearanceFormat) || errors.Is(e, store.ErrAppearanceSize) || errors.Is(e, store.ErrAppearancePreference) {
		return 400
	}
	return 500
}
func respond(w http.ResponseWriter, v any, e error) {
	if e != nil {
		if status := errStatus(e); status == 500 {
			writeErr(w, 500, "internal service error")
		} else {
			writeErr(w, status, e.Error())
		}
		return
	}
	jsonOut(w, 200, v)
}
func (a *API) bots(w http.ResponseWriter, r *http.Request, p []string) {
	if r.Method != "GET" && a.o.TasksChanged != nil {
		defer a.o.TasksChanged()
	}
	if len(p) == 1 {
		switch r.Method {
		case "GET":
			v, e := a.s.ListBots()
			respond(w, v, e)
			return
		case "POST":
			// omitting "enabled" means the new bot is usable straight away.
			// Decoding into a plain store.Bot left it false, so a bot created by
			// a client that sends only alias/name/instructions was born
			// disabled -- and answered nothing until something else enabled it.
			// A caller that wants a paused bot still says so explicitly.
			var q struct {
				store.Bot
				Enabled *bool `json:"enabled"`
			}
			if !decode(w, r, &q) {
				return
			}
			b := q.Bot
			b.Enabled = true
			if q.Enabled != nil {
				b.Enabled = *q.Enabled
			}
			v, e := a.s.CreateBot(b)
			respond(w, v, e)
			return
		}
	}
	if len(p) == 2 {
		switch r.Method {
		case "GET":
			v, e := a.s.GetBot(p[1])
			respond(w, v, e)
			return
		case "PUT":
			var q struct {
				Revision       int64   `json:"revision"`
				Alias          *string `json:"alias"`
				Name           *string `json:"name"`
				Instructions   *string `json:"instructions"`
				RunnerID       *string `json:"runner_id"`
				Workspace      *string `json:"workspace"`
				Adapter        *string `json:"adapter"`
				SharedWrite    *bool   `json:"shared_write"`
				Enabled        *bool   `json:"enabled"`
				MaxConcurrency *int    `json:"max_concurrency"`
			}
			if !decode(w, r, &q) {
				return
			}
			// Reject an adapter the assigned runner cannot run, so a typo or a bot
			// moved to a different Earth fails here rather than at dispatch time.
			if e := a.checkAdapter(p[1], q.RunnerID, q.Adapter); e != nil {
				writeErr(w, 400, e.Error())
				return
			}
			v, e := a.s.UpdateBot(p[1], q.Revision, store.BotPatch{Alias: q.Alias, Name: q.Name, Instructions: q.Instructions, RunnerID: q.RunnerID, Workspace: q.Workspace, Adapter: q.Adapter, SharedWrite: q.SharedWrite, Enabled: q.Enabled, MaxConcurrency: q.MaxConcurrency})
			respond(w, v, e)
			return
		case "DELETE":
			e := a.s.DeleteBot(p[1])
			respond(w, map[string]bool{"ok": true}, e)
			return
		}
	}
	if len(p) == 3 && p[2] == "register" {
		// Making a bot routable is an owner action, never a bot's. It is offered here
		// rather than as a bot tool so no bot can widen its own reach.
		if r.Method != "POST" {
			writeErr(w, 405, "method not allowed")
			return
		}
		a.registerBot(w, r, p[1])
		return
	}
	if len(p) == 3 && p[2] == "contacts" {
		switch r.Method {
		case "GET":
			v, e := a.s.ListContacts(p[1])
			respond(w, v, e)
			return
		case "PUT":
			var q struct {
				Contacts []store.Contact `json:"contacts"`
			}
			if !decode(w, r, &q) {
				return
			}
			respond(w, map[string]bool{"ok": true}, a.s.ReplaceContacts(p[1], q.Contacts))
			return
		}
	}
	writeErr(w, 405, "method not allowed")
}
func optionalInt(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	return strconv.Atoi(value)
}

func (a *API) tasks(w http.ResponseWriter, r *http.Request, p []string) {
	if r.Method != "GET" && a.o.TasksChanged != nil {
		defer a.o.TasksChanged()
	}
	if len(p) == 1 {
		if r.Method == "GET" {
			lim, err := optionalInt(r.URL.Query().Get("limit"))
			if err != nil {
				writeErr(w, 400, "invalid limit")
				return
			}
			off, err := optionalInt(r.URL.Query().Get("offset"))
			if err != nil {
				writeErr(w, 400, "invalid offset")
				return
			}
			// attention=1 lists only the work an owner may need to act on;
			// the plain list stays available for automation and inspection.
			if r.URL.Query().Get("attention") == "1" {
				v, e := a.s.AttentionTasks(r.URL.Query().Get("bot_id"), lim, off)
				respond(w, v, e)
				return
			}
			v, e := a.s.ListTasks(r.URL.Query().Get("bot_id"), lim, off)
			respond(w, v, e)
			return
		}
	}
	if len(p) == 2 {
		switch r.Method {
		case "GET":
			v, e := a.s.GetTask(p[1])
			respond(w, v, e)
			return
		case "DELETE":
			e := a.s.CancelTask(p[1])
			respond(w, map[string]bool{"ok": true}, e)
			return
		}
	}
	if len(p) == 3 && p[2] == "retry" && r.Method == "POST" {
		v, e := a.s.RetryTask(p[1])
		respond(w, v, e)
		return
	}
	if len(p) == 3 && p[2] == "acknowledge" && r.Method == "POST" {
		e := a.s.AcknowledgeTask(p[1])
		respond(w, map[string]bool{"ok": true}, e)
		return
	}
	if len(p) == 3 && p[2] == "dismiss" && r.Method == "POST" {
		e := a.s.DismissTask(p[1])
		respond(w, map[string]bool{"ok": true}, e)
		return
	}
	if len(p) == 3 && p[2] == "abandon" && r.Method == "POST" {
		var q struct {
			Confirmed bool `json:"confirmed"`
		}
		if !decode(w, r, &q) {
			return
		}
		e := a.s.AbandonTask(p[1], q.Confirmed)
		respond(w, map[string]bool{"ok": true}, e)
		return
	}
	if len(p) <= 2 || (len(p) == 3 && (p[2] == "retry" || p[2] == "abandon" || p[2] == "acknowledge" || p[2] == "dismiss")) {
		writeErr(w, 405, "method not allowed")
		return
	}
	writeErr(w, 404, "not found")
}
func (a *API) conversationRoute(w http.ResponseWriter, r *http.Request, p []string) {
	// GET    /api/conversations/deleted       conversation keys the owner deleted
	// DELETE /api/conversations/{key}         mark one deleted
	// POST   /api/conversations/{key}/turns   record a turn Sun did not run
	//
	// Sun has no owner-facing transcript store: a conversation is rebuilt from
	// the task history, so deleting one records a tombstone the client
	// subtracts from its sync rather than removing task rows.
	switch {
	case len(p) == 2 && p[1] == "deleted" && r.Method == "GET":
		tombstones, e := a.s.ConversationTombstones()
		if e != nil {
			respond(w, nil, e)
			return
		}
		keys := make([]string, 0, len(tombstones))
		for _, t := range tombstones {
			keys = append(keys, t.Key)
		}
		// `conversations` is the flat key list an older client reads; `entries`
		// carries the fence so a sync knows how much of a conversation's
		// history the deletion covers.
		jsonOut(w, 200, map[string]any{"conversations": keys, "entries": tombstones})
	case len(p) == 3 && p[2] == "turns" && r.Method == "POST":
		a.recordConversationTurn(w, r, p[1])
	case len(p) == 2 && r.Method == "DELETE":
		key := strings.TrimSpace(p[1])
		if key == "" {
			writeErr(w, 400, "conversation key is required")
			return
		}
		stored, e := a.s.DeleteConversationKey(key)
		if e != nil {
			respond(w, nil, e)
			return
		}
		if a.o.TasksChanged != nil {
			a.o.TasksChanged()
		}
		jsonOut(w, 200, map[string]any{"ok": true, "conversation_key": stored})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// recordConversationTurn stores a finished exchange the client obtained outside
// Sun's queue: the client asked a bot directly and now reports what was said,
// so the conversation exists in the owner's history and syncs to other devices.
//
// The request body is the same chat payload a bridge turn uses -- the whole
// transcript plus the reply -- so the resulting task is indistinguishable from
// one Sun ran, apart from never having had a runner.
func (a *API) recordConversationTurn(w http.ResponseWriter, r *http.Request, rawKey string) {
	key := strings.TrimSpace(rawKey)
	if key == "" {
		writeErr(w, 400, "conversation key is required")
		return
	}
	var body struct {
		BotID  string          `json:"bot_id"`
		Key    string          `json:"key"`
		Turn   json.RawMessage `json:"turn"`
		Result map[string]any  `json:"result"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.BotID == "" {
		writeErr(w, 400, "bot_id is required")
		return
	}
	if len(body.Turn) == 0 {
		writeErr(w, 400, "turn is required")
		return
	}
	// The key in the URL is what identifies the conversation; a body key is
	// accepted only as a fallback when the path carried none.
	if body.Key != "" {
		key = body.Key
	}
	// Result is assembled from the fields the chat transcript reads, so a
	// client cannot spoof a state or a task id into the stored answer.
	result := map[string]any{}
	for _, field := range []string{"text", "reasoning", "model", "provider", "stop_reason"} {
		if v, ok := body.Result[field]; ok {
			result[field] = v
		}
	}
	if len(result) == 0 {
		writeErr(w, 400, "result is required")
		return
	}
	rawResult, err := json.Marshal(result)
	if err != nil {
		writeErr(w, 400, "invalid result")
		return
	}
	task, err := a.s.RecordConversationTurn(body.BotID, key, body.Turn, rawResult)
	if err != nil {
		respond(w, nil, err)
		return
	}
	if a.o.TasksChanged != nil {
		a.o.TasksChanged()
	}
	jsonOut(w, 200, map[string]any{"ok": true, "task_id": task.ID, "conversation_key": key})
}

func (a *API) runners(w http.ResponseWriter, r *http.Request, p []string) {
	if len(p) == 1 && r.Method == "GET" {
		v, e := a.s.ListRunners()
		if e != nil {
			respond(w, nil, e)
			return
		}
		type inventory struct {
			store.Runner
			Status string `json:"status"`
			// Adapters is what the Earth advertised at hello, so the dashboard can
			// offer only adapters that runner can actually run.
			Adapters []string `json:"adapters"`
		}
		out := make([]inventory, 0, len(v))
		for _, r := range v {
			status := "disconnected"
			if r.Revoked {
				status = "revoked"
			} else if a.o.RunnerStatus != nil {
				status = a.o.RunnerStatus(r.ID)
			}
			adapters, err := a.s.RunnerAdapters(r.ID)
			if err != nil {
				adapters = nil
			}
			out = append(out, inventory{r, status, adapters})
		}
		respond(w, out, nil)
		return
	}
	if len(p) == 1 && r.Method == "POST" {
		var q struct {
			Name string `json:"name"`
		}
		if !decode(w, r, &q) {
			return
		}
		id, e := a.s.CreateRunner(q.Name)
		respond(w, map[string]string{"id": id, "name": q.Name, "status": "disconnected"}, e)
		return
	}
	if len(p) == 3 && p[2] == "credential" && r.Method == "POST" {
		credential, generation, e := a.s.IssueRunnerCredential(p[1])
		if e == nil && a.o.RunnerChanged != nil {
			a.o.RunnerChanged(p[1])
		}
		w.Header().Set("Cache-Control", "no-store")
		respond(w, map[string]any{"runner_id": p[1], "runner_token": credential, "generation": generation}, e)
		return
	}
	if len(p) == 3 && p[2] == "revoke" && r.Method == "POST" {
		e := a.s.RevokeRunner(p[1])
		if e == nil && a.o.RunnerChanged != nil {
			a.o.RunnerChanged(p[1])
		}
		respond(w, map[string]bool{"ok": true}, e)
		return
	}
	if len(p) == 1 || (len(p) == 3 && (p[2] == "revoke" || p[2] == "credential")) {
		writeErr(w, 405, "method not allowed")
		return
	}
	writeErr(w, 404, "not found")
}
func (a *API) mem(w http.ResponseWriter, r *http.Request) {
	if a.m == nil {
		writeErr(w, 503, "memory unavailable")
		return
	}
	scope, bot := r.URL.Query().Get("scope"), r.URL.Query().Get("bot_id")
	if scope == "" {
		scope = "shared"
	}
	if r.Method == "GET" {
		p := r.URL.Query().Get("path")
		if p == "" {
			v, e := a.m.List(scope, bot)
			respond(w, v, e)
		} else {
			v, e := a.m.Read(scope, bot, p)
			respond(w, v, e)
		}
		return
	}
	if r.Method == "PUT" {
		var q struct {
			Path             string `json:"path"`
			ExpectedRevision string `json:"expected_revision"`
			Content          string `json:"content"`
			OperationID      string `json:"operation_id"`
		}
		if !decode(w, r, &q) {
			return
		}
		v, e := a.m.Write(scope, bot, q.Path, q.ExpectedRevision, q.Content, q.OperationID)
		respond(w, v, e)
		return
	}
	writeErr(w, 405, "method not allowed")
}
func (a *API) events(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeErr(w, 405, "method not allowed")
		return
	}
	cur := int64(0)
	if header := r.Header.Get("Last-Event-ID"); header != "" {
		var err error
		cur, err = strconv.ParseInt(header, 10, 64)
		if err != nil || cur < 0 {
			writeErr(w, 400, "invalid event cursor")
			return
		}
	}
	f, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	for i := 0; i < 60; i++ {
		ev, e := a.s.ReadOwnerEvents(cur, r.URL.Query().Get("task_id"), 100)
		if e != nil {
			return
		}
		for _, x := range ev {
			b, _ := json.Marshal(x)
			_, _ = w.Write([]byte("id: " + strconv.FormatInt(x.Cursor, 10) + "\ndata: " + string(b) + "\n\n"))
			cur = x.Cursor
		}
		f.Flush()
		if len(ev) == 100 {
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// checkAdapter validates a proposed adapter against the runner that will run it.
//
// An empty adapter is a real choice, not an omission: it means the bot has no
// agent runtime and its chat is answered by the model. A runner that has never
// advertised any adapter is treated as unknown rather than incompatible:
// refusing there would break every existing deployment whose Earth has not yet
// reported its catalogue.
func (a *API) checkAdapter(botID string, runnerID, adapter *string) error {
	if adapter == nil || *adapter == "" {
		return nil
	}
	if !store.ValidAdapterName(*adapter) {
		return errors.New("adapter name must be a lowercase slug such as pi or pi/fast")
	}
	target := ""
	if runnerID != nil {
		target = *runnerID
	} else if bot, err := a.s.GetBot(botID); err == nil {
		target = bot.RunnerID
	}
	if target == "" {
		return nil
	}
	known, err := a.s.RunnerAdapters(target)
	if err != nil || len(known) == 0 {
		return nil
	}
	for _, name := range known {
		if name == *adapter {
			return nil
		}
	}
	return fmt.Errorf("runner %s does not offer adapter %q", target, *adapter)
}
