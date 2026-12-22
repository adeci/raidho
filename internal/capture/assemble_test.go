package capture

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBodyTapBounds(t *testing.T) {
	tap := NewBodyTap(10)
	if _, err := tap.Write([]byte("123456")); err != nil {
		t.Fatal(err)
	}
	if tap.Truncated() || tap.RawBytes() != 6 || string(tap.Bytes()) != "123456" {
		t.Fatalf("after 6 bytes: bytes=%q raw=%d trunc=%v", tap.Bytes(), tap.RawBytes(), tap.Truncated())
	}
	if _, err := tap.Write([]byte("7890abcd")); err != nil {
		t.Fatal(err)
	}
	if !tap.Truncated() || tap.RawBytes() != 14 || string(tap.Bytes()) != "1234567890" {
		t.Fatalf("after overflow: bytes=%q raw=%d trunc=%v", tap.Bytes(), tap.RawBytes(), tap.Truncated())
	}

	bigTap := NewBodyTap(1 << 20)
	chunk := bytes.Repeat([]byte("a"), 1024)
	for range 200 {
		_, _ = bigTap.Write(chunk)
	}
	got := bigTap.Bytes()
	if len(got) != 200*1024 || cap(got) != len(got) {
		t.Fatalf("BodyTap.Bytes() len=%d cap=%d, want equal (%d)", len(got), cap(got), 200*1024)
	}
}

func TestAssembleRealUsageFixtures(t *testing.T) {
	readFixture := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("..", "usage", "testdata", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return b
	}

	t.Run("anthropic_stream", func(t *testing.T) {
		raw := readFixture("anthropic_stream.sse")
		out := AssembleResponse("messages", true, "text/event-stream", 200, raw, false)
		m := decodeCanonical(t, out).(map[string]any)
		if m["id"] != "msg_01XFDUDYJgAACzvnptvVoYEL" || m["stop_reason"] != "end_turn" {
			t.Fatalf("unexpected header fields: %#v", m)
		}
		content := m["content"].([]any)
		if len(content) != 2 {
			t.Fatalf("len(content) = %d, want 2", len(content))
		}
		tb := content[0].(map[string]any)
		if tb["type"] != "thinking" || tb["thinking"] != "The user wants a greeting." || tb["signature"] != "EqQBCgIYAhIM1gbcDa9GJwZA2b3hGgxBdjrkzLoky3dl1pkiMOYds" {
			t.Fatalf("thinking block mismatch: %#v", tb)
		}
		txt := content[1].(map[string]any)
		if txt["type"] != "text" || txt["text"] != "Hello! How can I help?" {
			t.Fatalf("text block mismatch: %#v", txt)
		}
		u := m["usage"].(map[string]any)
		if u["input_tokens"].(json.Number).String() != "12" || u["output_tokens"].(json.Number).String() != "87" {
			t.Fatalf("usage overlay mismatch: %#v", u)
		}
	})

	t.Run("anthropic_web_search", func(t *testing.T) {
		raw := readFixture("anthropic_web_search.sse")
		out := AssembleResponse("messages", true, "text/event-stream", 200, raw, false)
		m := decodeCanonical(t, out).(map[string]any)
		u := m["usage"].(map[string]any)
		if u["input_tokens"].(json.Number).String() != "10682" || u["output_tokens"].(json.Number).String() != "510" {
			t.Fatalf("usage mismatch: %#v", u)
		}
		if u["server_tool_use"].(map[string]any)["web_search_requests"].(json.Number).String() != "1" {
			t.Fatalf("missing server_tool_use in usage: %#v", u)
		}
	})

	t.Run("anthropic_compaction", func(t *testing.T) {
		sse := strings.Join([]string{
			"event: message_start",
			`data: {"type":"message_start","message":{"id":"msg_cmp","type":"message","role":"assistant","content":[],"stop_reason":null,"usage":{"input_tokens":100,"output_tokens":1}}}`,
			"",
			"event: content_block_start",
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"compaction","content":null}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":"Summary part 1. ","encrypted_content":"enc_1"}}`,
			"",
			"event: content_block_delta",
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":"Part 2.","encrypted_content":"_2"}}`,
			"",
			"event: content_block_stop",
			`data: {"type":"content_block_stop","index":0}`,
			"",
			"event: message_delta",
			`data: {"type":"message_delta","delta":{"stop_reason":"compaction"},"usage":{"output_tokens":42}}`,
			"",
			"event: message_stop",
			`data: {"type":"message_stop"}`,
			"",
		}, "\n")
		out := AssembleResponse("messages", true, "text/event-stream", 200, []byte(sse), false)
		m := decodeCanonical(t, out).(map[string]any)
		if m["stop_reason"] != "compaction" {
			t.Fatalf("stop_reason = %#v, want compaction", m["stop_reason"])
		}
		content := m["content"].([]any)
		if len(content) != 1 {
			t.Fatalf("len(content) = %d, want 1", len(content))
		}
		cb := content[0].(map[string]any)
		if cb["type"] != "compaction" || cb["content"] != "Summary part 1. Part 2." || cb["encrypted_content"] != "enc_1_2" {
			t.Fatalf("compaction block mismatch: %#v", cb)
		}
	})

	t.Run("responses_stream_without_output_item_done_for_msg", func(t *testing.T) {
		raw := readFixture("responses_stream.sse")
		out := AssembleResponse("responses", true, "text/event-stream", 200, raw, false)
		m := decodeCanonical(t, out).(map[string]any)
		if m["status"] != "completed" || m["id"] != "resp_68a1" {
			t.Fatalf("unexpected responses meta: %#v", m)
		}
		output := m["output"].([]any)
		if len(output) != 2 {
			t.Fatalf("len(output) = %d, want 2 (%#v)", len(output), output)
		}
		msg := output[1].(map[string]any)
		part := msg["content"].([]any)[0].(map[string]any)
		if part["text"] != "Hi there" {
			t.Fatalf("expected 'Hi there' from output_text deltas, got %#v", msg)
		}
	})

	t.Run("xai_responses_stream", func(t *testing.T) {
		raw := readFixture("xai_responses_stream.sse")
		out := AssembleResponse("responses", true, "text/event-stream", 200, raw, false)
		m := decodeCanonical(t, out).(map[string]any)
		output := m["output"].([]any)
		if len(output) != 2 {
			t.Fatalf("len(output) = %d, want 2", len(output))
		}
		rs := output[0].(map[string]any)
		if rs["summary"].([]any)[0].(map[string]any)["text"] != "The user requested a single-word reply." {
			t.Fatalf("reasoning summary mismatch: %#v", rs)
		}
		msg := output[1].(map[string]any)
		if msg["content"].([]any)[0].(map[string]any)["text"] != "ok" {
			t.Fatalf("message content mismatch: %#v", msg)
		}
	})

	t.Run("chat_stream", func(t *testing.T) {
		raw := readFixture("chat_stream.sse")
		out := AssembleResponse("chat", true, "text/event-stream", 200, raw, false)
		m := decodeCanonical(t, out).(map[string]any)
		if m["object"] != "chat.completion" {
			t.Fatalf("object = %v", m["object"])
		}
		ch := m["choices"].([]any)[0].(map[string]any)
		if ch["finish_reason"] != "stop" || ch["message"].(map[string]any)["content"] != "Hello" {
			t.Fatalf("choice mismatch: %#v", ch)
		}
		if m["usage"].(map[string]any)["total_tokens"].(json.Number).String() != "1163" {
			t.Fatalf("usage mismatch: %#v", m["usage"])
		}
	})

	t.Run("llamacpp_chat_stream", func(t *testing.T) {
		raw := readFixture("llamacpp_chat_stream.sse")
		out := AssembleResponse("chat", true, "text/event-stream", 200, raw, false)
		m := decodeCanonical(t, out).(map[string]any)
		ch := m["choices"].([]any)[0].(map[string]any)
		if ch["message"].(map[string]any)["content"] != "Hi" {
			t.Fatalf("content mismatch: %#v", ch)
		}
		if m["timings"] == nil {
			t.Fatal("expected llama.cpp timings preserved")
		}
	})
}

func TestAssembleAnthropicRichAndTruncated(t *testing.T) {
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_rich","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":100,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Step 1. "}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Step 2."}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_part1"}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"_part2"}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"EroBCgREDACTED"}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"query\":"}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"go <zstd>\"}"}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":2}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":3,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://example.com","title":"Docs"}]}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":3}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":4,"content_block":{"type":"text","text":""}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":4,"delta":{"type":"text_delta","text":"Found docs."}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":4,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":"https://example.com","cited_text":"zstd"}}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":4}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":5,"content_block":{"type":"tool_use","id":"toolu_zero","name":"Ping","input":{}}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":5}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":6,"content_block":{"type":"tool_use","id":"toolu_trunc","name":"Bash","input":{}}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":6,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"echo hi"}}`,
		``,
		`event: error`,
		`data: {"type":"error","error":{"type":"overloaded_error","message":"upstream overloaded"}}`,
		``,
	}, "\n")

	out := AssembleResponse("messages", true, "text/event-stream; charset=utf-8", 200, []byte(sse), true)
	if bytes.Contains(out, []byte(`\u003c`)) {
		t.Fatalf("HTML escaped '<': %s", string(out))
	}

	m := decodeCanonical(t, out).(map[string]any)
	if m["truncated"] != true {
		t.Fatal("expected truncated=true")
	}
	if m["error"].(map[string]any)["type"] != "overloaded_error" {
		t.Fatalf("missing stream error: %#v", m["error"])
	}

	content := m["content"].([]any)
	if len(content) != 7 {
		t.Fatalf("len(content) = %d, want 7", len(content))
	}
	b0 := content[0].(map[string]any)
	if b0["thinking"] != "Step 1. Step 2." || b0["signature"] != "sig_part1_part2" {
		t.Fatalf("block 0: %#v", b0)
	}
	b1 := content[1].(map[string]any)
	if b1["type"] != "redacted_thinking" || b1["data"] != "EroBCgREDACTED" {
		t.Fatalf("block 1: %#v", b1)
	}
	b2 := content[2].(map[string]any)
	if b2["input"].(map[string]any)["query"] != "go <zstd>" {
		t.Fatalf("block 2 input: %#v", b2)
	}
	b3 := content[3].(map[string]any)
	if b3["type"] != "web_search_tool_result" || len(b3["content"].([]any)) != 1 {
		t.Fatalf("block 3: %#v", b3)
	}
	b4 := content[4].(map[string]any)
	if b4["text"] != "Found docs." || len(b4["citations"].([]any)) != 1 {
		t.Fatalf("block 4: %#v", b4)
	}
	b5 := content[5].(map[string]any)
	if b5["name"] != "Ping" || len(b5["input"].(map[string]any)) != 0 {
		t.Fatalf("block 5 zero-arg tool_use = %#v", b5)
	}
	b6 := content[6].(map[string]any)
	if b6["input"] != `{"cmd":"echo hi` {
		t.Fatalf("block 6 truncated input = %#v, want raw partial JSON string", b6["input"])
	}
}

func TestAssembleCodexResponsesEmptyCompletedOutput(t *testing.T) {
	// Codex streams as text/plain and frequently leaves response.completed.output empty
	// while delivering all items via response.output_item.done.
	sse := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_codex","object":"response","status":"in_progress","model":"gpt-6-codex","output":[]}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"Analyzing code..."}`,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"Analyzing code..."}]}}`,
		``,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"shell","arguments":""}}`,
		`event: response.function_call_arguments.delta`,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"cmd\":\"ls\"}"}`,
		`event: response.output_item.done`,
		`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"shell","arguments":"{\"cmd\":\"ls\"}","status":"completed"}}`,
		``,
		`event: response.completed`,
		`data: {"type":"response.completed","response":{"id":"resp_codex","object":"response","status":"completed","model":"gpt-6-codex","output":[],"usage":{"input_tokens":500,"output_tokens":42}}}`,
		``,
	}, "\n")

	out := AssembleResponse("responses", true, "text/plain; charset=utf-8", 200, []byte(sse), false)
	m := decodeCanonical(t, out).(map[string]any)
	if m["status"] != "completed" {
		t.Fatalf("status = %v, want completed", m["status"])
	}
	output := m["output"].([]any)
	if len(output) != 2 {
		t.Fatalf("expected 2 output items from output_item.done despite empty completed.output, got %d (%#v)", len(output), output)
	}
	if output[0].(map[string]any)["type"] != "reasoning" {
		t.Fatalf("output[0] = %#v", output[0])
	}
	fc := output[1].(map[string]any)
	if fc["type"] != "function_call" || fc["arguments"] != `{"cmd":"ls"}` {
		t.Fatalf("output[1] = %#v", fc)
	}
	if m["usage"].(map[string]any)["output_tokens"].(json.Number).String() != "42" {
		t.Fatalf("usage = %#v", m["usage"])
	}

	incompleteSSE := strings.Join([]string{
		`event: response.created`,
		`data: {"type":"response.created","response":{"id":"resp_inc","status":"in_progress"}}`,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_2","type":"reasoning","summary":[]}}`,
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"Half "}`,
		`event: response.reasoning_summary_text.delta`,
		`data: {"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"thought"}`,
		`event: response.output_item.added`,
		`data: {"type":"response.output_item.added","output_index":1,"item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"edit","arguments":""}}`,
		`event: response.function_call_arguments.delta`,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"path\":"}`,
		`event: response.function_call_arguments.delta`,
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"\"a.go\"}"}`,
		`event: response.incomplete`,
		`data: {"type":"response.incomplete","response":{"id":"resp_inc","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":20}}}`,
		``,
	}, "\n")
	outInc := AssembleResponse("responses", true, "text/event-stream", 200, []byte(incompleteSSE), false)
	mInc := decodeCanonical(t, outInc).(map[string]any)
	if mInc["status"] != "incomplete" || mInc["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete details missing: %#v", mInc)
	}
	incOut := mInc["output"].([]any)
	if incOut[0].(map[string]any)["summary"].([]any)[0].(map[string]any)["text"] != "Half thought" {
		t.Fatalf("in-progress reasoning delta lost: %#v", incOut[0])
	}
	if incOut[1].(map[string]any)["arguments"] != `{"path":"a.go"}` {
		t.Fatalf("in-progress function_call delta lost: %#v", incOut[1])
	}
}

func TestAssembleChatMultiChoiceToolCallsAndReasoning(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-multi","object":"chat.completion.chunk","created":1763800000,"model":"deepseek-r1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"Think 0. ","content":null},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-multi","object":"chat.completion.chunk","created":1763800000,"model":"deepseek-r1","choices":[{"index":1,"delta":{"role":"assistant","reasoning":"Grok think. ","content":"Alt "},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-multi","object":"chat.completion.chunk","created":1763800000,"model":"deepseek-r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read","arguments":"{\"p\":"}},{"index":1,"id":"call_b","type":"function","function":{"name":"ls","arguments":"{"}}]},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-multi","object":"chat.completion.chunk","created":1763800000,"model":"deepseek-r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}},{"index":1,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"chatcmpl-multi","object":"chat.completion.chunk","created":1763800000,"model":"deepseek-r1","choices":[{"index":1,"delta":{"content":"answer"},"finish_reason":"stop"}]}`,
		`data: {"id":"chatcmpl-multi","object":"chat.completion.chunk","created":1763800000,"model":"deepseek-r1","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":30,"total_tokens":80}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	out := AssembleResponse("chat", true, "text/event-stream", 200, []byte(sse), false)
	m := decodeCanonical(t, out).(map[string]any)
	choices := m["choices"].([]any)
	if len(choices) != 2 {
		t.Fatalf("len(choices) = %d, want 2", len(choices))
	}

	c0 := choices[0].(map[string]any)
	msg0 := c0["message"].(map[string]any)
	if msg0["reasoning_content"] != "Think 0. " || msg0["content"] != nil || c0["finish_reason"] != "tool_calls" {
		t.Fatalf("choice 0 mismatch: %#v", c0)
	}
	tcs := msg0["tool_calls"].([]any)
	if len(tcs) != 2 {
		t.Fatalf("len(tool_calls) = %d, want 2", len(tcs))
	}
	tc0 := tcs[0].(map[string]any)
	tc1 := tcs[1].(map[string]any)
	if tc0["id"] != "call_a" || tc0["function"].(map[string]any)["name"] != "read" || tc0["function"].(map[string]any)["arguments"] != `{"p":"a.go"}` {
		t.Fatalf("tool_call 0 mismatch: %#v", tc0)
	}
	if tc1["id"] != "call_b" || tc1["function"].(map[string]any)["name"] != "ls" || tc1["function"].(map[string]any)["arguments"] != `{}` {
		t.Fatalf("tool_call 1 mismatch: %#v", tc1)
	}

	c1 := choices[1].(map[string]any)
	msg1 := c1["message"].(map[string]any)
	if msg1["reasoning"] != "Grok think. " || msg1["content"] != "Alt answer" || c1["finish_reason"] != "stop" {
		t.Fatalf("choice 1 mismatch: %#v", c1)
	}
	if m["usage"].(map[string]any)["total_tokens"].(json.Number).String() != "80" {
		t.Fatalf("usage mismatch: %#v", m["usage"])
	}
}

func TestAssembleNon2xxNonStreamAndFallbacks(t *testing.T) {
	errJSON := `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`
	out := AssembleResponse("messages", true, "application/json", 429, []byte(errJSON), false)
	m := decodeCanonical(t, out).(map[string]any)
	if m["error"].(map[string]any)["type"] != "rate_limit_error" {
		t.Fatalf("non-2xx JSON failed: %s", string(out))
	}

	out = AssembleResponse("messages", true, "text/plain", 502, []byte("Bad Gateway"), false)
	m = decodeCanonical(t, out).(map[string]any)
	if m["raw"] != "Bad Gateway" || m["truncated"] != false {
		t.Fatalf("non-2xx raw fallback mismatch: %#v", m)
	}

	out = AssembleResponse("messages", true, "text/event-stream", 200, nil, true)
	m = decodeCanonical(t, out).(map[string]any)
	if m["raw"] != "" || m["truncated"] != true {
		t.Fatalf("empty SSE fallback mismatch: %#v", m)
	}

	garbage := "event: weird\ndata: not-json-at-all\n\n"
	out = AssembleResponse("responses", true, "text/event-stream", 200, []byte(garbage), false)
	m = decodeCanonical(t, out).(map[string]any)
	if m["raw"] != garbage || m["truncated"] != false {
		t.Fatalf("unparseable SSE fallback mismatch: %#v", m)
	}
}
