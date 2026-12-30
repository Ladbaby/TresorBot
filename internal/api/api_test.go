package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"tresorbot/internal/store"
)

func TestOwnerMutationsRequireCSRFAndRevision(t *testing.T) {
	s, e := store.Open(filepath.Join(t.TempDir(), "tasks.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	h := New(s, nil, Options{BindAddr: "127.0.0.1:11520"})
	status := httptest.NewRecorder()
	h.ServeHTTP(status, httptest.NewRequest("GET", "http://127.0.0.1:11520/api/auth/status", nil))
	var auth struct {
		CSRF string `json:"csrf_token"`
	}
	if e = json.Unmarshal(status.Body.Bytes(), &auth); e != nil {
		t.Fatal(e)
	}
	send := func(method, path, body string, csrf bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:11520"+path, bytes.NewBufferString(body))
		req.Header.Set("Origin", "http://127.0.0.1:11520")
		req.Header.Set("Content-Type", "application/json")
		if csrf {
			req.Header.Set("X-CSRF-Token", auth.CSRF)
			for _, c := range status.Result().Cookies() {
				req.AddCookie(c)
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := send("POST", "/api/bots", `{"alias":"bot/test","name":"Test","enabled":true}`, false); rec.Code != 403 {
		t.Fatalf("missing csrf: %d", rec.Code)
	}
	rec := send("POST", "/api/bots", `{"alias":"bot/test","name":"Test","enabled":true}`, true)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var bot store.Bot
	if e = json.Unmarshal(rec.Body.Bytes(), &bot); e != nil {
		t.Fatal(e)
	}
	rec = send("PUT", "/api/bots/"+bot.ID, `{"revision":1,"shared_write":true,"runner_id":"","instructions":"Remember"}`, true)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if e = json.Unmarshal(rec.Body.Bytes(), &bot); e != nil {
		t.Fatal(e)
	}
	if !bot.SharedWrite || bot.Instructions != "Remember" || bot.Revision != 2 {
		t.Fatal("snake case partial edit failed", bot)
	}
	rec = send("PUT", "/api/bots/"+bot.ID, `{"revision":1,"name":"stale"}`, true)
	if rec.Code != http.StatusConflict {
		t.Fatal("stale revision accepted", rec.Code)
	}
	// Work starts through conversation, so the owner API no longer admits a
	// queued task body.
	rec = send("POST", "/api/tasks", `{"bot_id":"`+bot.ID+`","text":"do it"}`, true)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatal("queued work accepted", rec.Code)
	}
}

func TestSettingsStreamingOptionsRoundTrip(t *testing.T) {
	s, e := store.Open(filepath.Join(t.TempDir(), "settings.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	h := New(s, nil, Options{BindAddr: "127.0.0.1:11521"})
	status := httptest.NewRecorder()
	h.ServeHTTP(status, httptest.NewRequest("GET", "http://127.0.0.1:11521/api/auth/status", nil))
	var auth struct {
		CSRF string `json:"csrf_token"`
	}
	if e = json.Unmarshal(status.Body.Bytes(), &auth); e != nil {
		t.Fatal(e)
	}
	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:11521"+path, bytes.NewBufferString(body))
		req.Header.Set("Origin", "http://127.0.0.1:11521")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", auth.CSRF)
		for _, c := range status.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	get := func() map[string]any {
		rec := send("GET", "/api/settings", "")
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body.String())
		}
		var out map[string]any
		if e := json.Unmarshal(rec.Body.Bytes(), &out); e != nil {
			t.Fatal(e)
		}
		return out
	}
	out := get()
	if out["stream_heartbeat"] != true || out["stream_show_intermediate"] != false {
		t.Fatalf("defaults: %v", out)
	}
	if rec := send("PUT", "/api/settings", `{"stream_heartbeat":false,"stream_show_intermediate":true}`); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	out = get()
	if out["stream_heartbeat"] != false || out["stream_show_intermediate"] != true {
		t.Fatalf("after put: %v", out)
	}
	if rec := send("PUT", "/api/settings", `{"stream_show_intermediate":false}`); rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	out = get()
	if out["stream_heartbeat"] != false || out["stream_show_intermediate"] != false {
		t.Fatalf("partial put: %v", out)
	}
	if rec := send("PUT", "/api/settings", `{"unknown":1}`); rec.Code != 400 {
		t.Fatal("unknown field accepted", rec.Code)
	}
}

// The dashboard is served from a fixed list of embedded files. A file that is
// written but not embedded, or a path that escapes the list, is a broken page
// that no other test would notice.
func TestDashboardAssetsAreServed(t *testing.T) {
	s, e := store.Open(filepath.Join(t.TempDir(), "tasks.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	h := New(s, nil, Options{BindAddr: "127.0.0.1:11520"})

	for _, tc := range []struct{ path, wantType, want string }{
		{"/", "text/html; charset=utf-8", "TresorBot"},
		{"/style.css", "text/css; charset=utf-8", "--bg-primary"},
		{"/app.js", "text/javascript; charset=utf-8", "/api"},
		{"/logo.png", "image/png", ""},
		{"/favicon.png", "image/png", ""},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:11520"+tc.path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: %d", tc.path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != tc.wantType {
			t.Fatalf("%s: content type %q", tc.path, ct)
		}
		if tc.want != "" && !bytes.Contains(rec.Body.Bytes(), []byte(tc.want)) {
			t.Fatalf("%s: body does not contain %q", tc.path, tc.want)
		}
	}

	// Only the page and its four assets exist. A directory listing or an
	// unexpected file would mean the embed grew a surface nobody reviewed.
	for _, path := range []string{"/web/", "/web/index.html", "/..%2fapi/ui.go", "/nope.js"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:11520"+path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s: expected 404, got %d", path, rec.Code)
		}
	}
}

func TestConversationTurnReportRoundTrip(t *testing.T) {
	s, e := store.Open(filepath.Join(t.TempDir(), "turns.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	bot, e := s.CreateBot(store.Bot{Alias: "helper", Name: "Helper", Enabled: true, Adapter: "pi", Workspace: "workspace", Instructions: "original"})
	if e != nil {
		t.Fatal(e)
	}
	h := New(s, nil, Options{BindAddr: "127.0.0.1:11520"})
	status := httptest.NewRecorder()
	h.ServeHTTP(status, httptest.NewRequest("GET", "http://127.0.0.1:11520/api/auth/status", nil))
	var auth struct {
		CSRF string `json:"csrf_token"`
	}
	if e = json.Unmarshal(status.Body.Bytes(), &auth); e != nil {
		t.Fatal(e)
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "http://127.0.0.1:11520"+path, bytes.NewBufferString(body))
		req.Header.Set("Origin", "http://127.0.0.1:11520")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", auth.CSRF)
		for _, c := range status.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	body := `{"bot_id":"` + bot.ID + `","turn":{"chat":{"model":"helper","messages":[{"role":"user","content":"hi"}]}},"result":{"text":"hello","reasoning":"why","model":"helper"}}`
	rec := post("/api/conversations/client-key/turns", body)
	if rec.Code != 200 {
		t.Fatalf("report failed: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK   bool   `json:"ok"`
		Task string `json:"task_id"`
	}
	if e = json.Unmarshal(rec.Body.Bytes(), &out); e != nil || !out.OK || out.Task == "" {
		t.Fatalf("unexpected reply: %s (%v)", rec.Body.String(), e)
	}
	// The turn is in the owner's task list and carries the reply's reasoning.
	task, e := s.GetTask(out.Task)
	if e != nil {
		t.Fatal(e)
	}
	if task.State != "completed" || string(task.Result) == "" {
		t.Fatalf("recorded turn: state=%q result=%s", task.State, task.Result)
	}
	var result map[string]any
	if e = json.Unmarshal(task.Result, &result); e != nil || result["text"] != "hello" || result["reasoning"] != "why" {
		t.Fatalf("stored result lost fields: %s", task.Result)
	}
	if rec = post("/api/conversations/client-key/turns", `{"bot_id":"","turn":{},"result":{"text":"x"}}`); rec.Code != 400 {
		t.Fatalf("missing bot accepted: %d", rec.Code)
	}
}

func TestConversationDeletionRoundTrip(t *testing.T) {
	s, e := store.Open(filepath.Join(t.TempDir(), "conversations.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	h := New(s, nil, Options{BindAddr: "127.0.0.1:11520"})
	status := httptest.NewRecorder()
	h.ServeHTTP(status, httptest.NewRequest("GET", "http://127.0.0.1:11520/api/auth/status", nil))
	var auth struct {
		CSRF string `json:"csrf_token"`
	}
	if e = json.Unmarshal(status.Body.Bytes(), &auth); e != nil {
		t.Fatal(e)
	}
	send := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:11520"+path, nil)
		req.Header.Set("Origin", "http://127.0.0.1:11520")
		req.Header.Set("X-CSRF-Token", auth.CSRF)
		for _, c := range status.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	// Nothing deleted yet.
	rec := send("GET", "/api/conversations/deleted")
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	rec = send("DELETE", "/api/conversations/abc123")
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	rec = send("GET", "/api/conversations/deleted")
	var list struct {
		Conversations []string `json:"conversations"`
	}
	if e = json.Unmarshal(rec.Body.Bytes(), &list); e != nil {
		t.Fatal(e)
	}
	want := store.NormalizeConversationKey("abc123")
	if len(list.Conversations) != 1 || list.Conversations[0] != want {
		t.Fatalf("expected the normalised key %s, got %v", want, list.Conversations)
	}
	// A deletion without a key is a client error, not a silent success.
	if rec = send("DELETE", "/api/conversations/"); rec.Code != 400 {
		t.Fatalf("empty key accepted: %d", rec.Code)
	}
}

func TestCreateBotDefaultsToEnabled(t *testing.T) {
	s, e := store.Open(filepath.Join(t.TempDir(), "bots.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	h := New(s, nil, Options{BindAddr: "127.0.0.1:11520"})
	status := httptest.NewRecorder()
	h.ServeHTTP(status, httptest.NewRequest("GET", "http://127.0.0.1:11520/api/auth/status", nil))
	var auth struct {
		CSRF string `json:"csrf_token"`
	}
	if e = json.Unmarshal(status.Body.Bytes(), &auth); e != nil {
		t.Fatal(e)
	}
	post := func(body string) store.Bot {
		req := httptest.NewRequest("POST", "http://127.0.0.1:11520/api/bots", bytes.NewBufferString(body))
		req.Header.Set("Origin", "http://127.0.0.1:11520")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", auth.CSRF)
		for _, c := range status.Result().Cookies() {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body.String())
		}
		var bot store.Bot
		if e = json.Unmarshal(rec.Body.Bytes(), &bot); e != nil {
			t.Fatal(e)
		}
		return bot
	}
	// A create that says nothing about enabled still yields a usable bot.
	if bot := post(`{"alias":"bot/plain","name":"Plain"}`); !bot.Enabled {
		t.Fatal("bot created without an enabled field was disabled")
	}
	// An explicit false is still honoured.
	if bot := post(`{"alias":"bot/paused","name":"Paused","enabled":false}`); bot.Enabled {
		t.Fatal("bot created with enabled:false was enabled")
	}
}
