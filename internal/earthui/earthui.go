package earthui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"time"
)

//go:embed web/*
var assets embed.FS

const cookieName = "earth_owner_session"

// Sessions is the minimal ownerauth-compatible session surface.
type Sessions interface {
	Issue() (string, error)
	Valid(string) (bool, error)
	Revoke(string) error
}

type Settings struct {
	DefaultWorkspace string `json:"default_workspace"`
	// DefaultAdapter is what this Earth runs when a bot elected no agent runtime
	// of its own. Empty means delegated work with no adapter fails here with a
	// message rather than silently picking one.
	DefaultAdapter string `json:"default_adapter"`
	// AgentsDir is where agent adapters live. Each adapter supplies its own
	// settings, so Earth no longer carries pi-specific path fields.
	AgentsDir string `json:"agents_dir"`
}

type Options struct {
	Auth             Sessions
	Password         string
	PasswordRequired bool
	Status           func() any
	Load             func() (Settings, string, error)
	Save             func(Settings, string) (string, error)
	// Pair registers this Earth with a Sun. The callback owns the network and
	// file work; the UI only carries the typed values and shows the outcome.
	Pair func(ctx context.Context, req PairRequest) (any, error)
}

// PairRequest is what the operator types to connect this Earth to a Sun.
type PairRequest struct {
	SunURL        string `json:"sun_url"`
	AdminPassword string `json:"admin_password"`
	// EarthName is how this Earth appears in Sun's list. Empty means the machine
	// hostname, so most operators never need to fill it in.
	EarthName string `json:"earth_name"`
}

// New returns the Earth minimal UI and API handler. API routes are /api/auth/status,
// /api/auth/login, /api/auth/logout, /api/status, GET/PUT /api/settings, and
// POST /api/pair.
func New(opts Options) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/auth/status", func(w http.ResponseWriter, r *http.Request) {
		csrf, err := csrfCookie(w, r)
		if err != nil {
			http.Error(w, "csrf unavailable", 500)
			return
		}
		authenticated := !opts.PasswordRequired || session(r, opts.Auth) != ""
		if authenticated {
			renew(w, r, opts.Auth)
		}
		writeJSON(w, map[string]any{"password_required": opts.PasswordRequired, "authenticated": authenticated, "csrf_token": csrf})
	})
	mux.HandleFunc("POST /api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Password string `json:"password"`
		}
		if decode(r, &in) != nil || opts.Auth == nil || subtle.ConstantTimeCompare([]byte(in.Password), []byte(opts.Password)) != 1 {
			http.Error(w, "invalid credentials", http.StatusUnauthorized)
			return
		}
		token, err := opts.Auth.Issue()
		if err != nil {
			http.Error(w, "session unavailable", 500)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: time.Now().Add(365 * 24 * time.Hour), Secure: secureRequest(r)})
		csrf := make([]byte, 32)
		if _, err := rand.Read(csrf); err != nil {
			http.Error(w, "csrf unavailable", 500)
			return
		}
		csrfToken := base64.RawURLEncoding.EncodeToString(csrf)
		http.SetCookie(w, &http.Cookie{Name: "earth_csrf", Value: csrfToken, Path: "/", SameSite: http.SameSiteStrictMode, Expires: time.Now().Add(365 * 24 * time.Hour), Secure: secureRequest(r)})
		writeJSON(w, map[string]any{"csrf_token": csrfToken})
	})
	mux.HandleFunc("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if !validCSRF(r) {
			http.Error(w, "csrf token required", 403)
			return
		}
		if token := session(r, opts.Auth); token != "" {
			if err := opts.Auth.Revoke(token); err != nil {
				http.Error(w, "session unavailable", 503)
				return
			}
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", HttpOnly: true, MaxAge: -1, SameSite: http.SameSiteStrictMode, Secure: secureRequest(r)})
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("GET /api/status", protect(opts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if opts.Status == nil {
			writeJSON(w, map[string]any{})
			return
		}
		writeJSON(w, opts.Status())
	})))
	mux.Handle("GET /api/settings", protect(opts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if opts.Load == nil {
			http.Error(w, "settings unavailable", 500)
			return
		}
		s, rev, err := opts.Load()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("ETag", rev)
		writeJSON(w, map[string]any{"settings": s, "revision": rev})
	})))
	mux.Handle("PUT /api/settings", protect(opts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Settings Settings `json:"settings"`
			Revision string   `json:"revision"`
		}
		if decode(r, &in) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if opts.Save == nil {
			http.Error(w, "settings unavailable", 500)
			return
		}
		rev, err := opts.Save(in.Settings, in.Revision)
		if err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, ErrConflict) {
				code = http.StatusConflict
			}
			http.Error(w, err.Error(), code)
			return
		}
		writeJSON(w, map[string]string{"revision": rev})
	})))
	// Pairing runs behind protect, so the CSRF check and the session check apply
	// exactly as they do to a settings write: an unauthenticated page cannot make
	// this Earth hand its credential to someone else's Sun.
	mux.Handle("POST /api/pair", protect(opts, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in PairRequest
		if decode(r, &in) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if opts.Pair == nil {
			http.Error(w, "pairing is unavailable in this build", 503)
			return
		}
		out, err := opts.Pair(r.Context(), in)
		if err != nil {
			// Every failure here is something the operator can fix, so the sentence
			// goes back as typed rather than as a 500 that reads like an Earth bug.
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(w, out)
	})))
	web, _ := fs.Sub(assets, "web")
	mux.Handle("/", http.FileServer(http.FS(web)))
	return mux
}

var ErrConflict = errors.New("settings revision conflict")

func protect(opts Options, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t := session(r, opts.Auth)
		if t == "" && opts.PasswordRequired {
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !validCSRF(r) {
				http.Error(w, "csrf token required", 403)
				return
			}
		}
		renew(w, r, opts.Auth)
		next.ServeHTTP(w, r)
	})
}
func session(r *http.Request, auth Sessions) string {
	if auth == nil {
		return ""
	}
	c, e := r.Cookie(cookieName)
	if e != nil || c.Value == "" {
		return ""
	}
	ok, err := auth.Valid(c.Value)
	if err != nil || !ok {
		return ""
	}
	return c.Value
}
// secureRequest reports whether the client reached us over HTTPS, directly or
// through a TLS-terminating proxy. Behind nginx r.TLS is nil on the upstream
// connection, so the Secure flag must also honour X-Forwarded-Proto; trusting
// that header only adds the flag and never removes protection.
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

func validCSRF(r *http.Request) bool {
	c, e := r.Cookie("earth_csrf")
	return e == nil && c.Value != "" && subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.Header.Get("X-CSRF-Token"))) == 1
}
func csrfCookie(w http.ResponseWriter, r *http.Request) (string, error) {
	if c, e := r.Cookie("earth_csrf"); e == nil && c.Value != "" {
		return c.Value, nil
	}
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	v := base64.RawURLEncoding.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{Name: "earth_csrf", Value: v, Path: "/", SameSite: http.SameSiteStrictMode, MaxAge: 365 * 86400, Secure: secureRequest(r)})
	return v, nil
}
func renew(w http.ResponseWriter, r *http.Request, auth Sessions) {
	v := session(r, auth)
	if v == "" {
		return
	}
	if a, ok := auth.(interface{ Renew(string) error }); ok {
		if a.Renew(v) != nil {
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: v, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 365 * 86400, Expires: time.Now().Add(365 * 24 * time.Hour), Secure: secureRequest(r)})
}
func decode(r *http.Request, dst any) error {
	d := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
