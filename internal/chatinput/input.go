package chatinput

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"
)

const (
	MaxMessages       = 100
	MaxTextBytes      = 32 * 1024
	MaxTotalTextBytes = 256 * 1024
	// MaxBodyBytes allows a conversation to carry images. Text alone is capped at
	// 256 KiB; the rest is headroom for base64 image payloads.
	MaxBodyBytes = 8 * 1024 * 1024
	// MaxImageBytes is the decoded size of one image. It exists so a single
	// message cannot exhaust the memory of every process that relays it.
	MaxImageBytes = 1024 * 1024
	// MaxTotalImageBytes bounds all images in one request, because each one is
	// carried through the task row, the stored transcript and the model request.
	MaxTotalImageBytes = 4 * 1024 * 1024
	// MaxImagesPerMessage keeps one message from being a photo album.
	MaxImagesPerMessage = 8
)

var ErrInvalidInput = errors.New("invalid chat input")

// Message is one turn of the conversation.
//
// Content is the words; Images holds pictures the person attached, as data: or
// http(s) URLs. They are kept apart so a reader that only wants text still has
// it without knowing about media.
type Message struct {
	Role    string
	Content string
	Images  []string
}

// Input is one validated chat request.
type Input struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	Stream   bool      `json:"stream"`
}

// messageWire is the wire shape a Message serializes to: content is a JSON
// string when the message is text only, and a list of parts when it has images,
// matching what OpenAI-compatible clients send.
type messageWire struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

func (m Message) wire() (messageWire, error) {
	if len(m.Images) == 0 {
		content, err := json.Marshal(m.Content)
		if err != nil {
			return messageWire{}, err
		}
		return messageWire{Role: m.Role, Content: content}, nil
	}
	parts := make([]map[string]any, 0, len(m.Images)+1)
	if m.Content != "" {
		parts = append(parts, map[string]any{"type": "text", "text": m.Content})
	}
	for _, image := range m.Images {
		parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}})
	}
	content, err := json.Marshal(parts)
	if err != nil {
		return messageWire{}, err
	}
	return messageWire{Role: m.Role, Content: content}, nil
}

// MarshalJSON writes the wire shape: a plain string for text, parts for media.
func (m Message) MarshalJSON() ([]byte, error) {
	w, err := m.wire()
	if err != nil {
		return nil, err
	}
	return json.Marshal(w)
}

// UnmarshalJSON reads the wire shape back, single-validated through Parse's rules.
func (m *Message) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	message, _, err := parseFields(fields, 0)
	if err != nil {
		return err
	}
	*m = message
	return nil
}

// sameAlias reports whether two spellings of a bot alias name the same bot.
//
// An alias is free-form and the conventional `bot/` prefix is optional, so the
// body the client sent and the alias Sun resolved may differ only in that
// prefix: `murasame` and `bot/murasame` are the same bot. Every other difference
// is still a mismatch, because a request naming a different model must not be
// silently answered by this bot.
func sameAlias(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return strings.TrimPrefix(a, "bot/") == strings.TrimPrefix(b, "bot/")
}

// Parse accepts only bounded, native OpenAI Chat requests. Text and image
// content are supported; client-provided tools and opaque provider state are not.
// Reasoning a client echoes back is accepted as text and kept out of the prompt.
func Parse(raw json.RawMessage, requestedAlias string) (Input, error) {
	var in Input
	if len(raw) == 0 || len(raw) > MaxBodyBytes {
		return in, fmt.Errorf("%w: body size outside limits", ErrInvalidInput)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var wire struct {
		Model               json.RawMessage `json:"model"`
		Messages            json.RawMessage `json:"messages"`
		Stream              json.RawMessage `json:"stream"`
		StreamOptions       json.RawMessage `json:"stream_options"`
		MaxTokens           json.RawMessage `json:"max_tokens"`
		MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
	}
	if err := dec.Decode(&wire); err != nil {
		return in, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if err := ensureEOF(dec); err != nil {
		return in, err
	}
	// Client completion limits do not limit a multi-generation agent task or
	// override the local Pi model configuration. Validate compatibility hints.
	for _, limit := range []json.RawMessage{wire.MaxTokens, wire.MaxCompletionTokens} {
		if len(limit) == 0 || bytes.Equal(bytes.TrimSpace(limit), []byte("null")) {
			continue
		}
		var n int64
		if json.Unmarshal(limit, &n) != nil || n <= 0 {
			return Input{}, fmt.Errorf("%w: completion limit must be a positive integer", ErrInvalidInput)
		}
	}
	if len(wire.Model) == 0 || len(wire.Messages) == 0 {
		return in, fmt.Errorf("%w: model and messages are required", ErrInvalidInput)
	}
	if err := json.Unmarshal(wire.Model, &in.Model); err != nil || in.Model == "" || !sameAlias(in.Model, requestedAlias) {
		return Input{}, fmt.Errorf("%w: model must match the requested alias", ErrInvalidInput)
	}
	if len(wire.Stream) != 0 {
		if bytes.Equal(wire.Stream, []byte("null")) {
			return Input{}, fmt.Errorf("%w: stream must be boolean", ErrInvalidInput)
		}
		if err := json.Unmarshal(wire.Stream, &in.Stream); err != nil {
			return Input{}, fmt.Errorf("%w: stream must be boolean", ErrInvalidInput)
		}
	}
	// Validate the standard client usage preference here; the bridge emits
	// task totals from observed Pi generations rather than forwarding it to Pi.
	if len(wire.StreamOptions) != 0 && !bytes.Equal(bytes.TrimSpace(wire.StreamOptions), []byte("null")) {
		var options struct {
			IncludeUsage json.RawMessage `json:"include_usage"`
		}
		d := json.NewDecoder(bytes.NewReader(wire.StreamOptions))
		d.DisallowUnknownFields()
		if err := d.Decode(&options); err != nil {
			return Input{}, fmt.Errorf("%w: invalid stream_options: %v", ErrInvalidInput, err)
		}
		if len(options.IncludeUsage) != 0 {
			var include bool
			if bytes.Equal(bytes.TrimSpace(options.IncludeUsage), []byte("null")) || json.Unmarshal(options.IncludeUsage, &include) != nil {
				return Input{}, fmt.Errorf("%w: include_usage must be boolean", ErrInvalidInput)
			}
		}
	}
	var messages []json.RawMessage
	if err := json.Unmarshal(wire.Messages, &messages); err != nil || len(messages) == 0 || len(messages) > MaxMessages {
		return Input{}, fmt.Errorf("%w: messages must contain 1..%d entries", ErrInvalidInput, MaxMessages)
	}
	totalText, totalImages := 0, 0
	for i, rawMessage := range messages {
		var fields map[string]json.RawMessage
		md := json.NewDecoder(bytes.NewReader(rawMessage))
		if err := md.Decode(&fields); err != nil {
			return Input{}, fmt.Errorf("%w: message %d: %v", ErrInvalidInput, i, err)
		}
		if err := ensureEOF(md); err != nil {
			return Input{}, err
		}
		message, imageBytes, err := parseFields(fields, i)
		if err != nil {
			return Input{}, err
		}
		totalText += len(message.Content)
		totalImages += imageBytes
		if totalText > MaxTotalTextBytes {
			return Input{}, fmt.Errorf("%w: total message text exceeds limit", ErrInvalidInput)
		}
		if totalImages > MaxTotalImageBytes {
			return Input{}, fmt.Errorf("%w: total image size exceeds limit", ErrInvalidInput)
		}
		in.Messages = append(in.Messages, message)
	}
	return in, nil
}

// parseFields validates one message object and reports the decoded image bytes.
func parseFields(fields map[string]json.RawMessage, index int) (Message, int, error) {
	var message Message
	// Accept only a minimal allow-list of benign, human-readable echo-back fields
	// that multi-turn clients replay in history. Everything else stays strict so
	// tool-call and tool-role state can never enter the bot path. Reasoning is
	// accepted as text or as blocks and dropped: the model does not read its own
	// earlier thinking back.
	for k, v := range fields {
		switch k {
		case "role", "content":
		case "reasoning", "reasoning_content", "reasoning_details", "name":
			if _, err := reasoningText(k, v); err != nil {
				return Message{}, 0, fmt.Errorf("%w: message %d: %v", ErrInvalidInput, index, err)
			}
		default:
			return Message{}, 0, fmt.Errorf("%w: message %d: unknown field %q", ErrInvalidInput, index, k)
		}
	}
	if len(fields["role"]) == 0 {
		return Message{}, 0, fmt.Errorf("%w: message %d: role required", ErrInvalidInput, index)
	}
	if err := json.Unmarshal(fields["role"], &message.Role); err != nil {
		return Message{}, 0, fmt.Errorf("%w: message %d: role must be a string", ErrInvalidInput, index)
	}
	if message.Role != "system" && message.Role != "developer" && message.Role != "user" && message.Role != "assistant" {
		return Message{}, 0, fmt.Errorf("%w: unsupported role %q", ErrInvalidInput, message.Role)
	}
	text, images, imageBytes, err := contentParts(fields["content"], index)
	if err != nil {
		return Message{}, 0, err
	}
	if !utf8.ValidString(text) || len(text) > MaxTextBytes {
		return Message{}, 0, fmt.Errorf("%w: message %d text exceeds limits or is invalid UTF-8", ErrInvalidInput, index)
	}
	message.Content = text
	message.Images = images
	return message, imageBytes, nil
}

// contentParts reads a message body in both shapes OpenAI clients use: a plain
// string, or a list of text and image parts.
func contentParts(raw json.RawMessage, index int) (string, []string, int, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", nil, 0, fmt.Errorf("%w: message %d content is required", ErrInvalidInput, index)
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil, 0, nil
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return "", nil, 0, fmt.Errorf("%w: message %d content must be text or a list of parts", ErrInvalidInput, index)
	}
	var b strings.Builder
	var images []string
	imageBytes := 0
	for i, part := range parts {
		kind := ""
		if len(part["type"]) > 0 {
			_ = json.Unmarshal(part["type"], &kind)
		}
		switch kind {
		case "text", "input_text":
			var value string
			if json.Unmarshal(part["text"], &value) != nil {
				return "", nil, 0, fmt.Errorf("%w: message %d part %d text must be a string", ErrInvalidInput, index, i)
			}
			b.WriteString(value)
		case "image_url", "input_image":
			u, size, err := imagePart(part)
			if err != nil {
				return "", nil, 0, fmt.Errorf("%w: message %d part %d: %v", ErrInvalidInput, index, i, err)
			}
			if len(images) >= MaxImagesPerMessage {
				return "", nil, 0, fmt.Errorf("%w: message %d has more than %d images", ErrInvalidInput, index, MaxImagesPerMessage)
			}
			images = append(images, u)
			imageBytes += size
		case "thinking", "redacted_thinking":
			// Reasoning blocks a client replays in history are accepted and dropped.
		default:
			return "", nil, 0, fmt.Errorf("%w: message %d part %d: unsupported content part %q", ErrInvalidInput, index, i, kind)
		}
	}
	return b.String(), images, imageBytes, nil
}

// imagePart validates one image reference and reports its decoded size. A data
// URL is checked for a real image payload and counted; a remote URL is accepted
// as an address only.
func imagePart(part map[string]json.RawMessage) (string, int, error) {
	raw := part["image_url"]
	if len(raw) == 0 {
		raw = part["image"]
	}
	if len(raw) == 0 {
		return "", 0, errors.New("image part has no image_url")
	}
	var u string
	if json.Unmarshal(raw, &u) != nil {
		var wrapper struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(raw, &wrapper) != nil || wrapper.URL == "" {
			return "", 0, errors.New("image_url must carry a url")
		}
		u = wrapper.URL
	}
	u = strings.TrimSpace(u)
	if u == "" {
		return "", 0, errors.New("image_url is empty")
	}
	if strings.HasPrefix(strings.ToLower(u), "data:") {
		size, err := validateDataImage(u)
		if err != nil {
			return "", 0, err
		}
		return u, size, nil
	}
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", 0, errors.New("image_url must be a data: or http(s) URL")
	}
	return u, 0, nil
}

// validateDataImage checks the media type and decoded payload size of a data URL.
func validateDataImage(u string) (int, error) {
	head, data, ok := strings.Cut(strings.TrimPrefix(u, "data:"), ",")
	if !ok {
		return 0, errors.New("data URL must be comma separated")
	}
	media, encoded := head, false
	if strings.HasSuffix(strings.ToLower(head), ";base64") {
		media, encoded = head[:len(head)-len(";base64")], true
	}
	media = strings.ToLower(strings.TrimSpace(media))
	switch media {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return 0, fmt.Errorf("unsupported image media type %q", media)
	}
	if !encoded {
		decoded, err := url.QueryUnescape(data)
		if err != nil {
			return 0, errors.New("image data is not valid")
		}
		if len(decoded) == 0 || len(decoded) > MaxImageBytes {
			return 0, errors.New("image size outside limits")
		}
		return len(decoded), nil
	}
	// The encoded text is a third larger than the bytes it carries, so the length
	// can be rejected before decoding anything.
	if base64.StdEncoding.DecodedLen(len(data)) > MaxImageBytes+3 {
		return 0, errors.New("image exceeds limit")
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return 0, errors.New("image data is not valid base64")
	}
	if len(decoded) == 0 {
		return 0, errors.New("image data is empty")
	}
	if len(decoded) > MaxImageBytes {
		return 0, errors.New("image exceeds limit")
	}
	return len(decoded), nil
}

// reasoningText reads a reasoning echo field as plain text. Clients send it as a
// string, a list of text blocks, or a provider details object; all that is read
// is the readable thinking, never a signature or opaque token.
func reasoningText(key string, raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var text string
	if json.Unmarshal(trimmed, &text) == nil {
		if !utf8.ValidString(text) || len(text) > MaxTextBytes {
			return "", fmt.Errorf("%s exceeds limits", key)
		}
		return text, nil
	}
	if key == "name" {
		return "", errors.New("name must be plain text")
	}
	var blocks []json.RawMessage
	if json.Unmarshal(trimmed, &blocks) != nil {
		return "", fmt.Errorf("%s must be text or a list of text blocks", key)
	}
	var b strings.Builder
	for _, block := range blocks {
		var item struct {
			Text   string `json:"text"`
			Think  string `json:"thinking"`
			Detail string `json:"detail"`
		}
		if json.Unmarshal(block, &item) != nil {
			return "", fmt.Errorf("%s must contain text blocks", key)
		}
		for _, piece := range []string{item.Text, item.Think, item.Detail} {
			b.WriteString(piece)
		}
	}
	if b.Len() > MaxTextBytes {
		return "", fmt.Errorf("%s exceeds limits", key)
	}
	return b.String(), nil
}

func ensureEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: trailing or invalid JSON", ErrInvalidInput)
	}
	return nil
}

// Prompt renders each message separately, preserving role and boundaries.
func (in Input) Prompt() string {
	var b strings.Builder
	for _, m := range in.Messages {
		fmt.Fprintf(&b, "<|%s|>\n%s\n", m.Role, m.Content)
	}
	return b.String()
}
