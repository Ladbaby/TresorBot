// Package directchat answers a bot's chat message by calling Tresor itself.
//
// A bot is a conversation identity, not a machine. An Earth exists to run work
// that needs a filesystem, a shell or a Pi session; a plain chat message needs
// none of those. Until now every message was dispatched to an Earth, so a user
// who picked a bot in the dashboard still got whatever Pi agent happened to be
// pinned to it -- the bot they chose had no say in the answer.
//
// This package is the Cherry-Studio-shaped path: Sun is a chat client. It sends
// the conversation to Tresor under the bot's alias and stores Tresor's reply as
// the task result. Tresor owns routing, so changing the model behind an alias
// needs no change here. Tools and memory are deliberately not attached yet:
// the first job is that the bot the user picked is the bot that answers.
package directchat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultTimeout bounds one chat completion.
//
// It is generous on purpose. A turn that delegates work to another bot is not a
// stalled request: the model is waiting for a real task on a real machine, and
// that can take minutes. A 120s bound cut such a turn off mid-delegation, the
// sender's message failed with a timeout while the delegated work kept running,
// and the eventual answer had nowhere to go -- which read to the user as the bot
// giving up for no reason. Twenty minutes still ends a genuinely wedged request.
const DefaultTimeout = 20 * time.Minute

// MaxResponseBytes bounds the reply body. A chat completion is text; anything
// near this is not one, and reading it would be memory a stranger controls.
const MaxResponseBytes int64 = 8 << 20

// ErrNotConfigured reports that no Tresor endpoint is available, so the caller
// can fall back to an Earth instead of failing the turn.
var ErrNotConfigured = errors.New("no chat endpoint is configured")

// Config describes where and how to reach Tresor.
type Config struct {
	// BaseURL is the Tresor HTTP root, for example http://127.0.0.1:11510.
	BaseURL string
	// APIKey authenticates the caller. It is a Tresor proxy key, not the
	// integration token: this is an ordinary client request.
	APIKey string
	// Client is optional; a sane default is used when nil.
	Client *http.Client
	// Timeout overrides DefaultTimeout when non-zero.
	Timeout time.Duration
}

// Message is one turn of the conversation sent to the model. Content is text;
// Images are attached pictures as data: or http(s) URLs. A message with images
// is sent as a list of content parts, which is what the gateway expects.
type Message struct {
	Role    string
	Content string
	Images  []string
}

// MarshalJSON writes the shape a chat client sends: a plain string for text, a
// list of parts when the message carries images.
func (m Message) MarshalJSON() ([]byte, error) {
	if len(m.Images) == 0 {
		return json.Marshal(struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{m.Role, m.Content})
	}
	parts := make([]map[string]any, 0, len(m.Images)+1)
	if m.Content != "" {
		parts = append(parts, map[string]any{"type": "text", "text": m.Content})
	}
	for _, image := range m.Images {
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}})
	}
	return json.Marshal(struct {
		Role    string           `json:"role"`
		Content []map[string]any `json:"content"`
	}{m.Role, parts})
}

// Reply is what the model answered.
type Reply struct {
	Text       string
	Model      string
	StopReason string
	// Reasoning is the model's thinking before the answer, when the endpoint
	// reported it. Empty when the model does not expose one.
	Reasoning string
}

type request struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Stream   bool      `json:"stream"`
	// IncludeUsage asks for token counts on the final frame. A buffered reply
	// carries them in a usage block; its stream equivalent is off unless asked
	// for, and without it the gateway cannot attribute the turn's cost.
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// response and streamChunk cover both shapes the endpoint can answer with: a
// buffered completion, and the SSE frames a streaming one sends instead.
type response struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
			// Reasoning is the model's own thinking before it answered
			// (DeepSeek-style reasoning_content, or the older reasoning
			// field). It travels back with the answer so a client can show it
			// in a collapsible block instead of losing it.
			Reasoning    string `json:"reasoning_content"`
			ReasoningAlt string `json:"reasoning"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// streamChunk is one SSE frame's data payload. reasoning_content is not answer
// text, but it is the model's thinking: it is collected and returned beside
// the visible text. Tool call fragments are executed by the gateway and are not
// forwarded.
type streamChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content      string `json:"content"`
			Reasoning    string `json:"reasoning_content"`
			ReasoningAlt string `json:"reasoning"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Client calls Tresor's OpenAI-compatible chat endpoint.
type Client struct {
	cfg Config
}

// New validates the endpoint and returns a client.
func New(cfg Config) (*Client, error) {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		return nil, ErrNotConfigured
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("chat endpoint %q is not a usable http(s) URL", cfg.BaseURL)
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, fmt.Errorf("chat endpoint %q needs an API key", cfg.BaseURL)
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	return &Client{cfg: cfg}, nil
}

// Configured reports whether a client can be built from cfg, without building
// one. Startup uses it to decide whether the direct path exists at all.
func Configured(cfg Config) bool {
	_, err := New(cfg)
	return err == nil
}

// Chat sends one conversation and returns the answer.
//
// The alias is the model name: Tresor routes on it exactly as it would for a
// person using Cherry Studio. That is the whole point of the design -- the bot
// the user picked is the alias that decides the answer, and the mapping from
// alias to real model stays in Tresor where a human can see it.
//
// conversation identifies the conversation to Tresor, so a tool call made while
// answering can act on this conversation alone -- a conversation may elect its
// own agent runtime. It is sent as a header rather than as a body field because
// the body is an ordinary chat completion request that Tresor validates strictly.
func (c *Client) Chat(ctx context.Context, alias string, messages []Message, conversation string) (Reply, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return Reply{}, errors.New("a chat needs a bot alias")
	}
	if len(messages) == 0 {
		return Reply{}, errors.New("a chat needs at least one message")
	}

	// The turn is requested as a stream even though Sun waits for the whole
	// answer. Buffer or stream, Sun holds the reply until it is complete; asking
	// for a stream costs nothing here and is the only way the gateway can
	// measure how fast the model actually decoded. A buffered request gives it
	// no timing window, so the log shows "N/A token/s decode" for every bot
	// turn -- the one thing an operator looks at when a bot feels slow.
	reqBody := request{Model: alias, Messages: messages, Stream: true}
	reqBody.StreamOptions.IncludeUsage = true
	body, err := json.Marshal(reqBody)
	if err != nil {
		return Reply{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	// Every call Sun makes carries the conversation, so Tresor can hand it back on
	// a tool call and a conversation can elect its own runtime. The header is echoed
	// by Tresor rather than stripped, which is why it is this name and not x-tresor-*.
	if conversation = strings.TrimSpace(conversation); conversation != "" && len(conversation) <= 256 && !strings.ContainsAny(conversation, "\r\n\x00") {
		req.Header.Set("X-Tresorbot-Session-Id", conversation)
	}

	resp, err := c.cfg.Client.Do(req)
	if err != nil {
		return Reply{}, fmt.Errorf("could not reach the model: %w", err)
	}
	defer resp.Body.Close()

	// An error is answered as JSON whatever the request asked for, so a failure
	// is read as one body before the success path decides how to read the rest.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		reply, err := bufferedReply(resp.Body)
		if err != nil {
			return Reply{}, fmt.Errorf("the model returned status %d", resp.StatusCode)
		}
		// Prefer the server's own message: it names the real problem (bad alias,
		// exhausted downstream) far better than a status code.
		return Reply{}, fmt.Errorf("the model refused the request: %s", reply)
	}
	return readReply(resp.Body)
}

// readReply reads whichever shape came back. The Accept header is a request,
// not a promise: a gateway that does not stream answers with ordinary JSON, and
// treating that as an empty stream would turn a working turn into a failure.
func readReply(body io.Reader) (Reply, error) {
	buffered := bufio.NewReaderSize(body, 4096)
	head, err := buffered.Peek(1)
	if err != nil {
		if err == io.EOF {
			return Reply{}, errors.New("the model returned no answer")
		}
		return Reply{}, fmt.Errorf("could not read the model's reply: %w", err)
	}
	if head[0] != '{' {
		return streamedReply(buffered)
	}
	raw, err := io.ReadAll(io.LimitReader(buffered, MaxResponseBytes+1))
	if err != nil {
		return Reply{}, fmt.Errorf("could not read the model's reply: %w", err)
	}
	if int64(len(raw)) > MaxResponseBytes {
		return Reply{}, errors.New("the model's reply was too large")
	}
	var parsed response
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Reply{}, fmt.Errorf("the model's reply was not JSON: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return Reply{}, fmt.Errorf("the model refused the request: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return Reply{}, errors.New("the model returned no answer")
	}
	msg := parsed.Choices[0].Message
	reasoning := msg.Reasoning
	if reasoning == "" {
		reasoning = msg.ReasoningAlt
	}
	return finalReply(parsed.Model, msg.Content, reasoning, parsed.Choices[0].FinishReason)
}

// bufferedReply pulls the server's error message out of a JSON body, for the
// non-2xx path where only the wording matters.
func bufferedReply(body io.Reader) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(body, MaxResponseBytes+1))
	if err != nil {
		return "", err
	}
	var parsed response
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return parsed.Error.Message, nil
	}
	return "", errors.New("no error message")
}

// streamedReply reassembles the answer from SSE frames.
//
// The closing [DONE] is required, not decorative: a stream cut short by a dying
// connection would otherwise look like a complete, shorter answer, and Sun would
// store it as the turn's result. finish_reason is accepted in its place because
// the gateway can end a turn with the reasons attached to the last answer frame.
func streamedReply(body io.Reader) (Reply, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), int(MaxResponseBytes))
	var answer strings.Builder
	var reasoning strings.Builder
	model, finish := "", ""
	terminated, sawFrame := false, false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			terminated = true
			break
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			return Reply{}, fmt.Errorf("the model's reply was not readable: %w", err)
		}
		sawFrame = true
		if chunk.Error != nil && chunk.Error.Message != "" {
			return Reply{}, fmt.Errorf("the model refused the request: %s", chunk.Error.Message)
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		for _, choice := range chunk.Choices {
			answer.WriteString(choice.Delta.Content)
			if choice.Delta.Reasoning != "" {
				reasoning.WriteString(choice.Delta.Reasoning)
			} else if choice.Delta.ReasoningAlt != "" {
				reasoning.WriteString(choice.Delta.ReasoningAlt)
			}
			if choice.FinishReason != "" {
				finish, terminated = choice.FinishReason, true
			}
		}
		if int64(answer.Len()) > MaxResponseBytes {
			return Reply{}, errors.New("the model's reply was too large")
		}
	}
	if err := scanner.Err(); err != nil {
		return Reply{}, fmt.Errorf("could not read the model's reply: %w", err)
	}
	if !sawFrame {
		return Reply{}, errors.New("the model returned no answer")
	}
	if !terminated {
		return Reply{}, errors.New("the model's answer was cut off before it finished")
	}
	return finalReply(model, answer.String(), reasoning.String(), finish)
}

// finalReply is the one place a collected answer becomes a Reply, so the empty
// check cannot be skipped by one of the two wire shapes.
func finalReply(model, text, reasoning, finish string) (Reply, error) {
	// An empty answer is a real outcome: the model stopped without saying
	// anything. Reporting it as success would deliver a blank message, so the
	// caller gets an explicit error it can turn into a retry or a visible failure.
	if strings.TrimSpace(text) == "" {
		return Reply{Model: model, StopReason: finish, Reasoning: strings.TrimSpace(reasoning)}, errors.New("the model returned an empty answer")
	}
	return Reply{Text: text, Model: model, StopReason: finish, Reasoning: strings.TrimSpace(reasoning)}, nil
}
