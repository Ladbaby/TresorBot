package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"tresorbot/internal/chatinput"
	"tresorbot/internal/store"
)

func TestDisconnectedInvocationRetainsOneIdempotentTask(t *testing.T) {
	st, e := store.Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	bot, e := st.CreateBot(store.Bot{Alias: "bot/personal", Name: "Personal", Enabled: true})
	if e != nil {
		t.Fatal(e)
	}
	invoke := ChatInvoker(st, nil, func(raw json.RawMessage, _ string) (json.RawMessage, bool, error) { return raw, false, nil })
	var input Input
	input.BindingID = "binding"
	input.Body = json.RawMessage(`{"text":"hello"}`)
	input.Request = json.RawMessage(`{"headers":{"idempotency-key":["same-request"]}}`)
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := httptest.NewRequest("POST", "/integration/invoke", bytes.NewReader(nil)).WithContext(ctx)
		w := httptest.NewRecorder()
		invoke(w, r, input, bot)
		if w.Header().Get("X-Tresor-Task-ID") == "" {
			t.Fatal("task not persisted before subscriber detached")
		}
	}
	task, created, e := st.AdmitTask(bot.ID, "bridge:binding", "same-request", []byte(`{"binding_id":"binding","text":"hello"}`))
	if e != nil || created || task.State != "queued" {
		t.Fatalf("task replay: created=%v state=%s err=%v", created, task.State, e)
	}
}

// A bot is reachable under either spelling of its alias. The gateway forwards
// whatever model name the client asked for, so a bot stored as `murasame` is
// requested as `bot/murasame` (and the other way round). Failing that match used
// to answer with a bare `pass`, which handed the turn to the raw downstream with
// no instructions, no memory and no tools -- the bot replied, just as a stranger.
func TestPrepareResolvesBotWhoseAliasDiffersByBotPrefix(t *testing.T) {
	st, e := store.Open(":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer st.Close()
	if _, e = st.CreateBot(store.Bot{Alias: "murasame", Name: "Murasame", Enabled: true}); e != nil {
		t.Fatal(e)
	}
	service, e := New(Options{
		Token: "token", BindingID: "binding", Store: st,
		Managed: func(input Input, bot store.Bot) (any, error) {
			return map[string]any{"kind": "managedTools", "service": bot.ID, "codec": "openai-chat.v1", "tools": []any{"TresorBotMemory"}}, nil
		},
		ChatDecision: func(bot store.Bot, bindingID, clientFormat, conversation string) (any, error) {
			return map[string]any{"kind": "managedTools", "service": bot.ID, "codec": "openai-chat.v1", "tools": []any{"TresorBotMemory"}}, nil
		},
		ValidateChat: func(raw json.RawMessage, alias, format string) error {
			_, err := chatinput.Parse(raw, alias)
			return err
		},
	})
	if e != nil {
		t.Fatal(e)
	}
	body, _ := json.Marshal(map[string]any{
		"routing":    map[string]any{"requestedModel": "bot/murasame", "clientFormat": "openai"},
		"binding_id": "binding",
		"request":    map[string]any{"method": "POST", "path": "/v1/chat/completions"},
		// The client sent the other spelling, which the old reader refused too.
		"body": map[string]any{"model": "bot/murasame", "messages": []any{map[string]string{"role": "user", "content": "hello"}}},
	})
	envelope, _ := json.Marshal(map[string]any{"version": Version, "payload": json.RawMessage(body)})

	for _, path := range []string{"/integration/prepare"} {
		r := httptest.NewRequest("POST", path, bytes.NewReader(envelope))
		r.Header.Set("Authorization", "Bearer token")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		service.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: status %d body %s", path, w.Code, w.Body.String())
		}
		var reply struct {
			Payload struct {
				Decision map[string]any `json:"decision"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Payload.Decision["kind"] != "managedTools" {
			t.Fatalf("%s: decision %v, want managedTools with the bot's tools", path, reply.Payload.Decision)
		}
		if tools, _ := reply.Payload.Decision["tools"].([]any); len(tools) == 0 {
			t.Fatal("bot answered without tools")
		}
	}

	// An unknown model is still passed through: the rule may front plain models
	// beside the bots. An execution, though, names a bot and must find it.
	for _, tc := range []struct {
		name string
		body map[string]any
		want int
	}{
		{"unknown model passes", map[string]any{
			"routing": map[string]any{"requestedModel": "some-other-model", "clientFormat": "openai"}, "binding_id": "binding"}, 200},
		{"unknown execution is refused", map[string]any{
			"routing": map[string]any{"requestedModel": "some-other-model", "clientFormat": "openai"}, "binding_id": "binding",
			"execution": map[string]any{"id": "ex", "subject": "some-other-model"}}, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"version": Version, "payload": tc.body})
			r := httptest.NewRequest("POST", "/integration/prepare", bytes.NewReader(raw))
			r.Header.Set("Authorization", "Bearer token")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			service.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body.String())
			}
		})
	}
}
