// Package bridge serves Tresor's authenticated integration protocol, independently
// of owner sessions. Preparation is deliberately read-only.
package bridge

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"strings"

	"tresorbot/internal/store"
)

const Version = "integration.v1"

// MaxBodyBytes bounds one integration call. A prepared payload carries the
// client's request body, which may contain images, so the ceiling is far above
// a text-only envelope but still finite.
const MaxBodyBytes int64 = 16 << 20

type HookExecution struct {
	ID         string `json:"id"`
	Subject    string `json:"subject"`
	Assignment string `json:"assignment"`
	Epoch      int64  `json:"epoch"`
}
type Input struct {
	Routing struct {
		RequestedModel string          `json:"requestedModel"`
		ResolvedModel  string          `json:"resolvedModel"`
		Alias          json.RawMessage `json:"alias"`
		Downstream     struct {
			ID     string `json:"id"`
			Format string `json:"format"`
		} `json:"downstream"`
		// ClientFormat is the protocol the client spoke. It differs from the
		// downstream format whenever the gateway translates, and it is what
		// decides how this request may be read.
		ClientFormat string `json:"clientFormat"`
	} `json:"routing"`
	Context   json.RawMessage `json:"context,omitempty"`
	Execution *HookExecution  `json:"execution"`
	BindingID string          `json:"binding_id"`
	Request   json.RawMessage `json:"request"`
	Body      json.RawMessage `json:"body"`
	// Conversation names the client conversation this turn belongs to, so a
	// conversation can elect its own runtime. It is optional: an older Tresor
	// sends none, which simply means no conversation can be pinned from this turn.
	Conversation string `json:"conversation,omitempty"`
}
type Options struct {
	Token, BindingID string
	ResolveBinding   func(context.Context) (string, error)
	Store            *store.Store
	// Managed validates registered authority and returns the managed-tools decision.
	Managed func(Input, store.Bot) (any, error)
	// ChatDecision builds the managed-tools decision for a direct client chat:
	// the resolved downstream answers with the bot's memory + tools attached,
	// without substituting an Earth Pi session. It receives the request binding
	// so tool calls can be scoped to this chat's execution, and the client's
	// conversation so a conversation can elect its own runtime.
	ChatDecision func(bot store.Bot, bindingID, clientFormat, conversation string) (any, error)
	Invoke       func(http.ResponseWriter, *http.Request, Input, store.Bot)
	ValidateChat func(raw json.RawMessage, alias, format string) error
	Tools        func(http.ResponseWriter, *http.Request, json.RawMessage)
}
type Service struct{ o Options }

func New(o Options) (*Service, error) {
	if o.Token == "" || (o.BindingID == "" && o.ResolveBinding == nil) || o.Store == nil {
		return nil, errors.New("integration service requires credential, binding and store")
	}
	if len(o.Token) > 4096 || len(o.BindingID) > 256 || strings.TrimSpace(o.Token) != o.Token || strings.ContainsAny(o.Token+o.BindingID, "\r\n\x00") {
		return nil, errors.New("invalid integration credential or binding")
	}
	return &Service{o}, nil
}
func output(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"version": Version, "payload": payload})
}
func fail(w http.ResponseWriter, status int, code string) {
	output(w, status, map[string]any{"error": map[string]any{"code": code, "message": code, "retryable": status >= 500}})
}
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := fail
	if r.URL.Path == "/integration/invoke" {
		fail = chatFailure
	}
	w.Header().Set("Cache-Control", "no-store")
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || subtle.ConstantTimeCompare([]byte(token), []byte(s.o.Token)) != 1 {
		fail(w, 401, "integration_unauthorized")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		fail(w, 405, "method_not_allowed")
		return
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		fail(w, 415, "json_required")
		return
	}
	var envelope struct {
		Version string          `json:"version"`
		Payload json.RawMessage `json:"payload"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	d.DisallowUnknownFields()
	if d.Decode(&envelope) != nil || envelope.Version != Version || len(envelope.Payload) == 0 || bytes.Equal(envelope.Payload, []byte("null")) {
		fail(w, 400, "invalid_envelope")
		return
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		fail(w, 400, "invalid_envelope")
		return
	}
	if r.URL.Path == "/integration/tools/execute" {
		if s.o.Tools == nil {
			fail(w, 503, "tools_unavailable")
			return
		}
		s.o.Tools(w, r, envelope.Payload)
		return
	}
	if r.URL.Path != "/integration/prepare" && r.URL.Path != "/integration/invoke" {
		fail(w, 404, "not_found")
		return
	}
	var input Input
	payloadDecoder := json.NewDecoder(bytes.NewReader(envelope.Payload))
	payloadDecoder.DisallowUnknownFields()
	if payloadDecoder.Decode(&input) != nil || input.BindingID == "" || input.Routing.RequestedModel == "" {
		fail(w, 400, "invalid_integration_input")
		return
	}
	// Normalise the client's conversation identity once, here, so every decision
	// made from it -- pin lookup, prompt composition, tool scope, admission --
	// agrees on the same key. It is idempotent, so a key Sun itself normalised
	// and Tresor handed back is left unchanged.
	input.Conversation = store.NormalizeConversationKey(input.Conversation)
	binding := s.o.BindingID
	if s.o.ResolveBinding != nil {
		binding, err = s.o.ResolveBinding(r.Context())
		if err != nil {
			fail(w, 503, "gateway_binding_unavailable")
			return
		}
	}
	if input.BindingID != binding {
		fail(w, 400, "invalid_integration_input")
		return
	}
	bots, err := s.o.Store.ListBots()
	if err != nil {
		fail(w, 503, "lookup_unavailable")
		return
	}
	bot, matches := store.MatchBotAlias(bots, input.Routing.RequestedModel)
	if matches > 1 {
		fail(w, 409, "ambiguous_bot_alias")
		return
	}
	if matches == 0 {
		if input.Execution != nil || r.URL.Path != "/integration/prepare" {
			fail(w, 404, "bot_not_found")
			return
		}
		// A model this Sun has no bot for is not an error: the rule may route
		// plain models too, and those belong to the downstream. It is logged
		// because a bot whose alias the client spelled differently arrives
		// here and would otherwise answer with no tools and no memory, which is
		// invisible from the outside.
		log.Printf("bridge: no bot answers to %q; passing the request through", input.Routing.RequestedModel)
		output(w, 200, map[string]any{"decision": map[string]string{"kind": "pass"}})
		return
	}
	if !bot.Enabled {
		fail(w, 409, "bot_disabled")
		return
	}
	if input.Execution != nil {
		if r.URL.Path != "/integration/prepare" || s.o.Managed == nil {
			fail(w, 403, "execution_unauthorized")
			return
		}
		decision, err := s.o.Managed(input, bot)
		if err != nil {
			fail(w, 403, "execution_unauthorized")
			return
		}
		output(w, 200, map[string]any{"decision": decision})
		return
	}
	decodedBody, err := DecodeBody(input.Body)
	if err != nil {
		fail(w, 400, "invalid_chat_body")
		return
	}
	input.Body = decodedBody
	var metadata struct {
		Method string `json:"method"`
		Path   string `json:"path"`
		Query  string `json:"query"`
	}
	if json.Unmarshal(input.Request, &metadata) != nil || metadata.Method != "POST" {
		fail(w, 400, "unsupported_chat_route")
		return
	}
	// The gateway translates between client and downstream formats, so a bot is
	// reachable from any protocol it serves. What the bot must not do is answer a
	// request it cannot read, so the client's own format is checked rather than
	// the downstream's.
	clientFormat := input.Routing.ClientFormat
	if !supportedClientFormat(clientFormat) || !formatServesPath(clientFormat, metadata.Path) {
		fail(w, 400, "unsupported_chat_route")
		return
	}
	if s.o.ValidateChat != nil {
		if err := s.o.ValidateChat(input.Body, bot.Alias, clientFormat); err != nil {
			fail(w, 400, "unsupported_chat_request")
			return
		}
	}
	if r.URL.Path == "/integration/prepare" {
		// A conversation that elected a runtime runs on an Earth, so the whole
		// request is handed to Sun as a task instead of being answered here.
		if s.conversationPinned(bot, input.Conversation) {
			output(w, 200, map[string]any{"decision": map[string]any{"kind": "intercept", "service": "local", "operation": "invoke", "payload": input}})
			return
		}
		// Otherwise the resolved downstream answers, with the bot's memory and
		// tools attached. No Earth Pi session substitutes the request.
		if s.o.ChatDecision == nil {
			fail(w, 503, "integration_unavailable")
			return
		}
		decision, derr := s.o.ChatDecision(bot, input.BindingID, clientFormat, input.Conversation)
		if derr != nil {
			fail(w, 503, "integration_unavailable")
			return
		}
		output(w, 200, map[string]any{"decision": decision})
		return
	}
	// The whole-request substitution path stays retired for a plain conversation:
	// a direct chat is never replaced by a bot task's output. It is used only for
	// a conversation that asked for an agent runtime, which is the one case where
	// the answer genuinely has to come from a machine.
	if !s.conversationPinned(bot, input.Conversation) || s.o.Invoke == nil {
		fail(w, 409, "chat_intercept_retired")
		return
	}
	s.o.Invoke(w, r, input, bot)
}

// conversationPinned reports whether a conversation elected an agent runtime.
//
// An unknown or empty conversation is not pinned: that is the ordinary case, and
// a lookup failure must not silently move a chat onto a machine. The failure is
// logged rather than swallowed, because a store error and "no pin" produce the
// same plain-conversation answer and an operator would otherwise have no way to
// see that a pin was skipped.
func (s *Service) conversationPinned(bot store.Bot, conversation string) bool {
	if conversation == "" {
		return false
	}
	rt, err := s.o.Store.GetConversationRuntime(bot.ID, conversation)
	if err != nil {
		log.Printf("runtime pin lookup failed for bot %s: %v", bot.Alias, err)
		return false
	}
	return rt.Pinned()
}

// supportedClientFormat reports whether a bot can answer a request from this
// client protocol. The gateway owns the wire formats; this list only states
// which of them a bot chat is served on.
func supportedClientFormat(format string) bool {
	switch format {
	case "openai", "anthropic", "openai_responses", "gemini":
		return true
	}
	return false
}

// formatServesPath reports whether a path is the route this client format
// arrives on, so a request whose body and path disagree is refused rather than
// misread. Gemini puts the action in the path, so its routes are matched by
// prefix and action suffix rather than as a single literal.
func formatServesPath(format, path string) bool {
	switch format {
	case "openai":
		return path == "/v1/chat/completions" || path == "/chat/completions"
	case "anthropic":
		return path == "/v1/messages"
	case "openai_responses":
		return path == "/v1/responses"
	case "gemini":
		return strings.HasPrefix(path, "/v1beta/models/") &&
			(strings.HasSuffix(path, ":generateContent") || strings.HasSuffix(path, ":streamGenerateContent"))
	}
	return false
}
