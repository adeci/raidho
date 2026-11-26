package scrub

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func TestAnthropicMessagesSkipZonesAndSplicing(t *testing.T) {
	s := newTestScrubber(t, Config{})
	pat := "ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"
	ant := "sk-ant-api03-aB1cD2eF3gH4iJ5kL6mN7oP8qR9sT0uV1wX2yZ3aB4cD5eF6gH7iJ8kL9mN0oP1qR2sT3uV4wX5yZ6aB7cD8"

	// Reverse key order on thinking/redacted_thinking/base64 too, plus unicode escapes,
	// surrogate pairs, lone surrogate, tool_use args, and tool_result.
	raw := []byte(`{
  "model": "claude-opus-4-6",
  "messages": [
    {
      "role": "assistant",
      "content": [
        {"thinking": "secret inside thinking ` + pat + `", "signature": "sig_` + pat + `", "type": "thinking"},
        {"data": "redacted_` + pat + `", "type": "redacted_thinking"},
        {"type": "tool_use", "id": "toolu_1", "name": "bash", "input": {"cmd": "export GH_TOKEN=` + pat + `"}},
        {"type": "text", "text": "emoji \ud83d\ude00 lone \ud83d escaped \u0067hp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8 end"}
      ]
    },
    {
      "role": "user",
      "content": [
        {"type": "tool_result", "tool_use_id": "toolu_1", "content": "leaked ` + ant + `"},
        {"type": "image", "source": {"data": "iVBORw0KGgo` + pat + `==", "media_type": "image/png", "type": "base64"}}
      ]
    }
  ]
}`)

	res, err := s.ScrubJSON(1, Redact, raw)
	if err != nil {
		t.Fatalf("ScrubJSON: %v", err)
	}
	if !res.Changed || res.Hits != 3 {
		t.Fatalf("changed=%v hits=%d counts=%v\nbody=%s", res.Changed, res.Hits, res.RuleCounts, res.Body)
	}
	if res.RuleCounts["github_pat"] != 2 || res.RuleCounts["anthropic_api_key"] != 1 {
		t.Fatalf("unexpected counts: %v", res.RuleCounts)
	}
	if !json.Valid(res.Body) {
		t.Fatalf("redacted JSON is invalid:\n%s", res.Body)
	}

	out := string(res.Body)
	// Skip zones must remain verbatim.
	if !strings.Contains(out, `"thinking": "secret inside thinking `+pat+`"`) {
		t.Error("thinking block was modified")
	}
	if !strings.Contains(out, `"signature": "sig_`+pat+`"`) {
		t.Error("thinking signature was modified")
	}
	if !strings.Contains(out, `"data": "redacted_`+pat+`"`) {
		t.Error("redacted_thinking data was modified")
	}
	if !strings.Contains(out, `"data": "iVBORw0KGgo`+pat+`=="`) {
		t.Error("base64 image source data was modified")
	}
	// Surrogate pair and lone surrogate preserved byte-for-byte without re-encoding.
	if !strings.Contains(out, `emoji \ud83d\ude00 lone \ud83d escaped [REDACTED:github_pat:`) {
		t.Errorf("surrogates or unicode-escaped secret not preserved/spliced cleanly:\n%s", out)
	}
	// Escaped \u0067hp_... must produce the exact same HMAC tag as plain ghp_...
	tag := s.placeholder(1, "github_pat", []byte(pat))
	if strings.Count(out, tag) != 2 {
		t.Errorf("expected identical tag %s twice (plain + unicode-escaped), body:\n%s", tag, out)
	}
	if strings.Contains(out, ant) {
		t.Error("tool_result anthropic_api_key leaked")
	}
}

func TestOpenAIResponsesAndChatCompletions(t *testing.T) {
	s := newTestScrubber(t, Config{})
	pat := "ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"

	// OpenAI Responses: reasoning.encrypted_content (both key orders), input_image
	// (base64 data URI skipped vs plaintext data:text/plain and credential URL scrubbed),
	// input_file.file_data, function_call_output, and non-reasoning encrypted_content NOT skipped.
	respBody := []byte(`{
  "model": "gpt-5.4",
  "input": [
    {"encrypted_content": "gAAAAAB` + pat + `", "type": "reasoning", "summary": [{"type": "summary_text", "text": "found ` + pat + `"}]},
    {"type": "input_image", "image_url": "data:image/png;base64,iVBOR` + pat + `"},
    {"type": "input_image", "image_url": "data:text/plain,` + pat + `"},
    {"type": "input_image", "image_url": "https://user:Tr0ub4dor99Secret@cdn.example.com/a.png"},
    {"type": "input_file", "file_data": "SGVsbG8` + pat + `"},
    {"type": "function_call_output", "call_id": "call_1", "output": "ok ` + pat + `"},
    {"type": "tool_use", "name": "write", "input": {"encrypted_content": "` + pat + `"}},
    {"type": "reasoning", "encrypted_content": {"nested": "` + pat + `"}},
    {"type": "document", "source": {"type": "base64", "media_type": "text/plain", "data": "` + pat + `"}},
    {"type": "document", "source": {"type": "base64", "media_type": "image/png", "data": "plaintext secret: ` + pat + `"}}
  ]
}`)
	res, err := s.ScrubJSON(7, Redact, respBody)
	if err != nil {
		t.Fatalf("Responses ScrubJSON: %v", err)
	}
	if !res.Changed || res.Hits != 8 || !json.Valid(res.Body) {
		t.Fatalf("Responses unexpected: changed=%v hits=%d counts=%v\n%s", res.Changed, res.Hits, res.RuleCounts, res.Body)
	}
	out := string(res.Body)
	if !strings.Contains(out, `"encrypted_content": "gAAAAAB`+pat+`"`) {
		t.Error("reasoning.encrypted_content was modified")
	}
	if !strings.Contains(out, `"image_url": "data:image/png;base64,iVBOR`+pat+`"`) {
		t.Error("input_image data URI was modified")
	}
	if !strings.Contains(out, `"file_data": "SGVsbG8`+pat+`"`) {
		t.Error("input_file.file_data was modified")
	}
	if strings.Contains(out, "Tr0ub4dor99Secret") {
		t.Error("input_image https credential URL was not scrubbed")
	}
	if strings.Contains(out, `"data:text/plain,`+pat) {
		t.Error("data:text/plain without ;base64, was skipped")
	}
	if strings.Contains(out, `"input": {"encrypted_content": "`+pat) {
		t.Error("tool_use.input.encrypted_content was skipped")
	}
	if strings.Contains(out, `"nested": "`+pat) {
		t.Error("non-string encrypted_content object was skipped")
	}
	if strings.Contains(out, `"media_type": "text/plain", "data": "`+pat) {
		t.Error("base64 source with text/plain media_type was skipped")
	}
	if strings.Contains(out, `"plaintext secret: `+pat) {
		t.Error("base64 source with plaintext whitespace/punctuation was skipped")
	}

	// OpenAI Chat Completions: tool_calls[].function.arguments with double-escaped \\n PEM + image_url data URI.
	chatBody := []byte(`{
  "model": "gpt-5",
  "messages": [
    {
      "role": "assistant",
      "tool_calls": [{
        "id": "call_abc",
        "type": "function",
        "function": {
          "name": "write_file",
          "arguments": "{\"path\":\"/tmp/id\",\"content\":\"-----BEGIN OPENSSH PRIVATE KEY-----\\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZWQyNTUxOQAAACB8\\n-----END OPENSSH PRIVATE KEY-----\"}"
        }
      }]
    },
    {
      "role": "user",
      "content": [
        {"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBOR` + pat + `"}}
      ]
    }
  ]
}`)
	res, err = s.ScrubJSON(7, Redact, chatBody)
	if err != nil {
		t.Fatalf("Chat ScrubJSON: %v", err)
	}
	if !res.Changed || res.Hits != 1 || res.RuleCounts["private_key_pem"] != 1 {
		t.Fatalf("Chat unexpected: changed=%v hits=%d counts=%v\n%s", res.Changed, res.Hits, res.RuleCounts, res.Body)
	}
	if !json.Valid(res.Body) {
		t.Fatalf("Chat outer JSON invalid:\n%s", res.Body)
	}
	// Inner stringified JSON arguments must remain valid JSON after PEM redaction.
	var parsed struct {
		Messages []struct {
			ToolCalls []struct {
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(res.Body, &parsed); err != nil {
		t.Fatalf("unmarshal outer: %v", err)
	}
	var inner map[string]string
	if err := json.Unmarshal([]byte(parsed.Messages[0].ToolCalls[0].Function.Arguments), &inner); err != nil {
		t.Fatalf("inner stringified JSON corrupted: %v (raw=%q)", err, parsed.Messages[0].ToolCalls[0].Function.Arguments)
	}
	if !strings.HasPrefix(inner["content"], "[REDACTED:private_key_pem:") {
		t.Fatalf("inner PEM not redacted: %q", inner["content"])
	}
	if !strings.Contains(string(res.Body), `"url": "data:image/png;base64,iVBOR`+pat+`"`) {
		t.Error("Chat image_url data URI was modified")
	}
}

func TestJSONObjectKeyUnrewritableAndDuplicateKeys(t *testing.T) {
	s := newTestScrubber(t, Config{})
	pat := "ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"

	// Secret in JSON object key -> Unrewritable (fail closed).
	keyBody := []byte(`{"` + pat + `": "hello"}`)
	res, err := s.ScrubJSON(1, Redact, keyBody)
	if err != nil {
		t.Fatalf("ScrubJSON: %v", err)
	}
	if res.Changed || res.Hits != 1 || len(res.Unrewritable) != 1 || res.Unrewritable[0] != "github_pat" {
		t.Fatalf("object key unrewritable unexpected: %+v", res)
	}
	if &res.Body[0] != &keyBody[0] {
		t.Error("unrewritable result should return original body slice")
	}

	// Duplicate "type" key uses last-wins semantics: thinking overridden by text -> scrubbed.
	dupBody := []byte(`{"type":"thinking","thinking":"` + pat + `","type":"text"}`)
	res, err = s.ScrubJSON(1, Redact, dupBody)
	if err != nil {
		t.Fatalf("dup ScrubJSON: %v", err)
	}
	if !res.Changed || res.Hits != 1 {
		t.Fatalf("last-wins duplicate type should scrub thinking field: %+v", res)
	}

	// Escaped forward slash URL in JSON.
	escURL := []byte(`{"url":"https:\/\/user:Tr0ub4dor99Secret@db.example.com\/v1"}`)
	res, err = s.ScrubJSON(1, Redact, escURL)
	if err != nil {
		t.Fatalf("escURL ScrubJSON: %v", err)
	}
	if !res.Changed || res.Hits != 1 || !json.Valid(res.Body) || strings.Contains(string(res.Body), "Tr0ub4dor99Secret") {
		t.Fatalf("escaped-slash URL failed: %+v %s", res, res.Body)
	}
}

func TestCleanZeroCopyInvalidUTF8AndFailClosed(t *testing.T) {
	s := newTestScrubber(t, Config{})

	// 1. Clean body zero-copy identity (including clean URLs, unicode escapes, and skip-zone-only secrets).
	pat := "ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"
	for _, in := range [][]byte{
		[]byte(`{"model":"claude","messages":[{"role":"user","content":"hello https://github.com/adeci/raidho"}]}`),
		[]byte(`{"model":"claude","messages":[{"role":"user","content":"em-dash \u2014 no secrets"}]}`),
		[]byte(`{"type":"thinking","thinking":"` + pat + `","signature":"` + pat + `"}`),
	} {
		res, err := s.ScrubJSON(1, Redact, in)
		if err != nil {
			t.Fatalf("clean ScrubJSON(%s): %v", in, err)
		}
		if res.Changed || res.Hits != 0 || &res.Body[0] != &in[0] {
			t.Fatalf("zero-copy identity failed for %s: changed=%v hits=%d", in, res.Changed, res.Hits)
		}
	}

	// 2. Raw invalid UTF-8 bytes outside matched secret survive verbatim (no U+FFFD re-encoding).
	rawInvalidUTF8 := append([]byte(`{"a":"`), 0xff, 0xfe)
	rawInvalidUTF8 = append(rawInvalidUTF8, []byte(` `+pat+`"}`)...)
	res, err := s.ScrubJSON(1, Redact, rawInvalidUTF8)
	if err != nil {
		t.Fatalf("invalid UTF-8 JSON: %v", err)
	}
	if !res.Changed || !bytes.Contains(res.Body, []byte{0xff, 0xfe}) {
		t.Fatalf("invalid UTF-8 bytes were altered: %x", res.Body)
	}

	// 3. Mode Off skips validation and returns original slice verbatim.
	bad := []byte(`{not json`)
	res, err = s.ScrubJSON(1, Off, bad)
	if err != nil || res.Changed || &res.Body[0] != &bad[0] {
		t.Fatalf("Off mode unexpected: %+v %v", res, err)
	}

	// 4. Fail closed on invalid JSON when mode != Off.
	for _, invalid := range [][]byte{
		[]byte(``),
		[]byte(`   `),
		[]byte(`{bad`),
		[]byte(`{"a":1,}`),
		[]byte(`[1,2,]`),
		[]byte(`{}{}`),
		[]byte(`{"a":"\u123g"}`),
		[]byte(`{"a":"raw` + "\n" + `newline"}`),
		[]byte(`{"a":01}`),
		[]byte(`{"a":tru}`),
	} {
		if _, err := s.ScrubJSON(1, Redact, invalid); err == nil {
			t.Errorf("invalid JSON %q succeeded in Redact mode, want error", invalid)
		}
		if _, err := s.ScrubJSON(1, Block, invalid); err == nil {
			t.Errorf("invalid JSON %q succeeded in Block mode, want error", invalid)
		}
	}

	// 5. Max nesting depth: 512 succeeds, 513 fails closed.
	d512 := append(bytes.Repeat([]byte("["), 512), bytes.Repeat([]byte("]"), 512)...)
	if _, err := s.ScrubJSON(1, Redact, d512); err != nil {
		t.Fatalf("depth 512 failed: %v", err)
	}
	d513 := append(bytes.Repeat([]byte("["), 513), bytes.Repeat([]byte("]"), 513)...)
	if _, err := s.ScrubJSON(1, Redact, d513); err == nil {
		t.Fatal("depth 513 succeeded, want error")
	}

	// 6. Block mode returns hits without modifying body.
	dirty := []byte(`{"text":"` + pat + `"}`)
	res, err = s.ScrubJSON(1, Block, dirty)
	if err != nil || res.Changed || res.Hits != 1 || &res.Body[0] != &dirty[0] {
		t.Fatalf("Block mode unexpected: %+v %v", res, err)
	}
}

func buildSynthetic4MBPrompt() []byte {
	var sb strings.Builder
	words := []string{
		"func", "return", "err", "if", "nil", "package", "import",
		"fmt.Println", "ctx", "context.Context", "\n", "\t", "{", "}",
		"string", "var", "x := y", "// comment about the thing",
		"http.Handler", "sha256-Abc123+/=", "https://github.com/adeci/raidho",
	}
	r := rand.New(rand.NewSource(1))
	for sb.Len() < 4<<20 {
		sb.WriteString(words[r.Intn(len(words))])
		sb.WriteByte(' ')
	}
	text := sb.String()
	msgs := make([]map[string]any, 0, 200)
	for i := range 200 {
		msgs = append(msgs, map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": text[i*len(text)/200 : (i+1)*len(text)/200]},
			},
		})
	}
	body, _ := json.Marshal(map[string]any{"model": "claude-opus-4-6", "messages": msgs})
	return body
}

func BenchmarkScrub4MB(b *testing.B) {
	s, err := New(testKey(), Config{})
	if err != nil {
		b.Fatal(err)
	}
	clean := buildSynthetic4MBPrompt()
	b.Run("Clean", func(b *testing.B) {
		b.SetBytes(int64(len(clean)))
		b.ResetTimer()
		for range b.N {
			res, err := s.ScrubJSON(1, Redact, clean)
			if err != nil || res.Changed || res.Hits != 0 {
				b.Fatalf("unexpected result: changed=%v hits=%d err=%v", res.Changed, res.Hits, err)
			}
		}
	})

	dirty := bytes.Replace(clean, []byte("comment about the thing"), []byte("ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"), 1)
	b.Run("OneHit", func(b *testing.B) {
		b.SetBytes(int64(len(dirty)))
		b.ResetTimer()
		for range b.N {
			res, err := s.ScrubJSON(1, Redact, dirty)
			if err != nil || !res.Changed || res.Hits != 1 {
				b.Fatalf("unexpected result: changed=%v hits=%d err=%v", res.Changed, res.Hits, err)
			}
		}
	})

	for _, adv := range []struct {
		name  string
		chunk string
	}{
		{"AdversarialURL", "a://b:c@"},
		{"AdversarialURLPlaceholder", "https://u:password@"},
		{"AdversarialAnthropic", "sk-ant-api03-"},
		{"AdversarialDiscord", "discord "},
	} {
		rep := strings.Repeat(adv.chunk, (4<<20)/len(adv.chunk))
		body, _ := json.Marshal(map[string]any{"text": rep})
		b.Run(adv.name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for range b.N {
				if _, err := s.ScrubJSON(1, Redact, body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestAdversarial4MBNoDoS(t *testing.T) {
	s := newTestScrubber(t, Config{})
	for _, adv := range []struct {
		name     string
		chunk    string
		wantZero bool
	}{
		{"url_a_b_c", "a://b:c@", true},
		{"url_placeholder", "https://u:password@", true},
		{"anthropic_repeat", "sk-ant-api03-", false},
		{"discord_repeat", "discord ", true},
	} {
		rep := strings.Repeat(adv.chunk, (4<<20)/len(adv.chunk))
		body, _ := json.Marshal(map[string]any{"text": rep})
		start := time.Now()
		res, err := s.ScrubJSON(1, Redact, body)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("%s: err=%v", adv.name, err)
		}
		if adv.wantZero && res.Hits != 0 {
			t.Fatalf("%s: unexpected hits=%d counts=%v", adv.name, res.Hits, res.RuleCounts)
		}
		t.Logf("%s: %v (hits=%d)", adv.name, elapsed, res.Hits)
		if elapsed > 2*time.Second {
			t.Fatalf("%s took %v on 4MB (possible quadratic blowup)", adv.name, elapsed)
		}
	}
}
