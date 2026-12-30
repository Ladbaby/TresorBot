package chatinput

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseAcceptsClientCompletionLimitHints(t *testing.T) {
	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		for _, value := range []string{"1", "4096", "null"} {
			raw := json.RawMessage(`{"model":"a","` + field + `":` + value + `,"messages":[{"role":"user","content":"hello"}]}`)
			got, err := Parse(raw, "a")
			if err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(got)
			if strings.Contains(string(b), field) {
				t.Fatal("client hint leaked into Pi task", string(b))
			}
		}
		for _, value := range []string{"0", "-1", "1.5", `"4096"`, "true"} {
			if _, err := Parse(json.RawMessage(`{"model":"a","`+field+`":`+value+`,"messages":[{"role":"user","content":"hello"}]}`), "a"); err == nil {
				t.Fatal("invalid limit accepted", value)
			}
		}
	}
}

func TestParsePreservesTextRolesAndStream(t *testing.T) {
	raw := json.RawMessage(`{"model":"alias-x","stream":true,"messages":[{"role":"system","content":"rules"},{"role":"user","content":"hello"},{"role":"assistant","content":"answer"}]}`)
	got, err := Parse(raw, "alias-x")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Stream || len(got.Messages) != 3 {
		t.Fatalf("unexpected parsed input: %#v", got)
	}
	want := "<|system|>\nrules\n<|user|>\nhello\n<|assistant|>\nanswer\n"
	if got.Prompt() != want {
		t.Fatalf("Prompt() = %q, want %q", got.Prompt(), want)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip Input
	if err := json.Unmarshal(encoded, &roundTrip); err != nil || roundTrip.Prompt() != want {
		t.Fatalf("serialization failed: %v", err)
	}
}

func TestParseAcceptsStandardStreamUsagePreference(t *testing.T) {
	for _, options := range []string{`{"include_usage":true}`, `{"include_usage":false}`, `{}`, `null`} {
		raw := json.RawMessage(`{"model":"a","stream":true,"stream_options":` + options + `,"messages":[{"role":"user","content":"test message"}]}`)
		got, err := Parse(raw, "a")
		if err != nil {
			t.Fatal(options, err)
		}
		if !got.Stream || len(got.Messages) != 1 || got.Messages[0].Content != "test message" {
			t.Fatal(got)
		}
		serialized, _ := json.Marshal(got)
		if strings.Contains(string(serialized), "stream_options") {
			t.Fatal("client usage preference forwarded into task")
		}
	}
	for _, options := range []string{`{"include_usage":"true"}`, `{"include_usage":null}`, `{"include_usage":1}`, `{"unexpected":true}`, `[]`, `true`} {
		raw := json.RawMessage(`{"model":"a","stream_options":` + options + `,"messages":[{"role":"user","content":"x"}]}`)
		if _, err := Parse(raw, "a"); err == nil {
			t.Fatal("accepted invalid options", options)
		}
	}
}

func TestParseAcceptsBenignEchoFields(t *testing.T) {
	// Multi-turn clients replay assistant reasoning/name fields in history. The
	// gate accepts the benign text-only fields but drops them; only role+content
	// are retained and rendered.
	raw := json.RawMessage(`{"model":"a","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"hello","reasoning_content":"thinking...","reasoning":"more","name":"bot"},
		{"role":"assistant","content":"again","reasoning_content":null,"reasoning":null,"name":null},
		{"role":"user","content":"next"}
	]}`)
	in, err := Parse(raw, "a")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(in.Messages) != 4 {
		t.Fatalf("messages=%d", len(in.Messages))
	}
	for _, m := range in.Messages {
		if m.Role == "" || m.Content == "" && m.Role != "assistant" {
			t.Fatalf("unexpected message %+v", m)
		}
	}
	// The extras must not leak into the rendered prompt.
	prompt := in.Prompt()
	for _, bad := range []string{"thinking...", "reasoning", "name", "bot"} {
		if strings.Contains(prompt, bad) {
			t.Fatalf("prompt leaked %q: %q", bad, prompt)
		}
	}
	if !strings.Contains(prompt, "<|assistant|>\nhello") {
		t.Fatalf("prompt missing assistant content: %q", prompt)
	}
}

func TestParseRejectsUnsupportedSemantics(t *testing.T) {
	cases := []struct{ name, body string }{
		{"null stream", `{"model":"a","stream":null,"messages":[{"role":"user","content":"x"}]}`},
		{"null content", `{"model":"a","messages":[{"role":"user","content":null}]}`},
		{"malformed trailing", `{"model":"a","messages":[{"role":"user","content":"x"}]} garbage`},
		{"wrong model", `{"model":"other","messages":[{"role":"user","content":"x"}]}`},
		{"tools", `{"model":"a","tools":[],"messages":[{"role":"user","content":"x"}]}`},
		{"unknown message field", `{"model":"a","messages":[{"role":"assistant","tool_calls":[],"content":"x"}]}`},
		{"unknown field foo", `{"model":"a","messages":[{"role":"assistant","foo":"bar","content":"x"}]}`},
		{"image without url", `{"model":"a","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`},
		{"unknown content part", `{"model":"a","messages":[{"role":"user","content":[{"type":"input_audio","data":"x"}]}]}`},
		{"unsupported image media", `{"model":"a","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/svg+xml;base64,AAAA"}}]}]}`},
		{"oversized image", `{"model":"a","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", 2*1024*1024) + `"}}]}]}`},
		{"unsupported role", `{"model":"a","messages":[{"role":"tool","content":"x"}]}`},
		{"bad stream", `{"model":"a","stream":"yes","messages":[{"role":"user","content":"x"}]}`},
		{"trailing value", `{"model":"a","messages":[{"role":"user","content":"x"}]} {}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(json.RawMessage(tc.body), "a"); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestParseAcceptsImagesAndReasoningBlocks(t *testing.T) {
	raw := json.RawMessage(`{"model":"a","messages":[
		{"role":"user","content":[{"type":"text","text":"what is this"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"a cat"}],"reasoning_content":[{"type":"text","text":"hmm"}],"reasoning_details":[{"type":"reasoning.text","text":"hmm"}]},
		{"role":"user","content":"and this?","reasoning_content":"ignored"}
	]}`)
	in, err := Parse(raw, "a")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(in.Messages) != 3 {
		t.Fatalf("messages=%d", len(in.Messages))
	}
	if in.Messages[0].Content != "what is this" || len(in.Messages[0].Images) != 1 {
		t.Fatalf("image message = %+v", in.Messages[0])
	}
	if in.Messages[1].Content != "a cat" {
		t.Fatalf("assistant content = %q", in.Messages[1].Content)
	}
	encoded, err := json.Marshal(in.Messages[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "image_url") {
		t.Fatalf("image lost in round trip: %s", encoded)
	}
	var back Message
	if err := json.Unmarshal(encoded, &back); err != nil || len(back.Images) != 1 {
		t.Fatalf("unmarshal round trip: %v %+v", err, back)
	}
	// Reasoning text must never reach the rendered prompt.
	if strings.Contains(in.Prompt(), "hmm") {
		t.Fatalf("prompt leaked reasoning: %q", in.Prompt())
	}
}

func TestParseBoundsMessagesAndText(t *testing.T) {
	tooLong := strings.Repeat("x", MaxTextBytes+1)
	body, _ := json.Marshal(map[string]any{"model": "a", "messages": []any{map[string]string{"role": "user", "content": tooLong}}})
	if _, err := Parse(body, "a"); err == nil {
		t.Fatal("expected text bound rejection")
	}
	many := make([]any, MaxMessages+1)
	for i := range many {
		many[i] = map[string]string{"role": "user", "content": "x"}
	}
	body, _ = json.Marshal(map[string]any{"model": "a", "messages": many})
	if _, err := Parse(body, "a"); err == nil {
		t.Fatal("expected message bound rejection")
	}
}

func TestParseMatchesAliasWithOrWithoutBotPrefix(t *testing.T) {
	// A bot alias is free-form: the model name a client sends and the alias Sun
	// resolved can differ only by the optional `bot/` prefix. Both spellings
	// identify the same bot, so the body is accepted rather than refused.
	for _, tc := range []struct{ model, requested string }{
		{"murasame", "murasame"},
		{"murasame", "bot/murasame"},
		{"bot/murasame", "murasame"},
	} {
		raw := json.RawMessage(`{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}]}`)
		if _, err := Parse(raw, tc.requested); err != nil {
			t.Fatalf("model %q requested %q: %v", tc.model, tc.requested, err)
		}
	}
	// A genuinely different model is still a mismatch: the prefix is the only
	// difference tolerated.
	raw := json.RawMessage(`{"model":"other","messages":[{"role":"user","content":"hi"}]}`)
	if _, err := Parse(raw, "murasame"); err == nil {
		t.Fatal("unrelated model accepted")
	}
	raw = json.RawMessage(`{"model":"bot/other","messages":[{"role":"user","content":"hi"}]}`)
	if _, err := Parse(raw, "murasame"); err == nil {
		t.Fatal("unrelated prefixed model accepted")
	}
}
