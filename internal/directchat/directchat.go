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

// Message is one turn of the conversation sent to the model.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Reply is what the model answered.
type Reply struct {
	Text       string
	Model      string
	StopReason string
}

type request struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Stream   bool      `json:"stream"`
}

type response struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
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
func (c *Client) Chat(ctx context.Context, alias string, messages []Message) (Reply, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return Reply{}, errors.New("a chat needs a bot alias")
	}
	if len(messages) == 0 {
		return Reply{}, errors.New("a chat needs at least one message")
	}

	body, err := json.Marshal(request{Model: alias, Messages: messages, Stream: false})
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
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)

	resp, err := c.cfg.Client.Do(req)
	if err != nil {
		return Reply{}, fmt.Errorf("could not reach the model: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return Reply{}, fmt.Errorf("could not read the model's reply: %w", err)
	}
	if int64(len(raw)) > MaxResponseBytes {
		return Reply{}, errors.New("the model's reply was too large")
	}

	var parsed response
	decodeErr := json.Unmarshal(raw, &parsed)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Prefer the server's own message: it names the real problem (bad alias,
		// exhausted downstream) far better than a status code.
		if decodeErr == nil && parsed.Error != nil && parsed.Error.Message != "" {
			return Reply{}, fmt.Errorf("the model refused the request: %s", parsed.Error.Message)
		}
		return Reply{}, fmt.Errorf("the model returned status %d", resp.StatusCode)
	}
	if decodeErr != nil {
		return Reply{}, fmt.Errorf("the model's reply was not JSON: %w", decodeErr)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return Reply{}, fmt.Errorf("the model refused the request: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return Reply{}, errors.New("the model returned no answer")
	}

	// An empty answer is a real outcome: the model stopped without saying
	// anything. Reporting it as success would deliver a blank message, so the
	// caller gets an explicit error it can turn into a retry or a visible failure.
	text := parsed.Choices[0].Message.Content
	if strings.TrimSpace(text) == "" {
		return Reply{Model: parsed.Model, StopReason: parsed.Choices[0].FinishReason}, errors.New("the model returned an empty answer")
	}
	return Reply{Text: text, Model: parsed.Model, StopReason: parsed.Choices[0].FinishReason}, nil
}
