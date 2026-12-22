package usage

import (
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// feed writes body to a tap in one piece, byte by byte, and in uneven
// chunks, and checks that all three report the same.
func feed(t *testing.T, d Dialect, stream bool, body string, end End) Report {
	t.Helper()
	whole := NewTap(d, stream)
	whole.Write([]byte(body))
	want := whole.Report(end)

	bytewise := NewTap(d, stream)
	for i := range len(body) {
		bytewise.Write([]byte{body[i]})
	}
	if got := bytewise.Report(end); !reflect.DeepEqual(got, want) {
		t.Fatalf("byte-by-byte report differs:\n got %+v\nwant %+v", got, want)
	}
	chunked := NewTap(d, stream)
	for rest := body; rest != ""; {
		k := min(len(rest), 7+len(rest)%13)
		chunked.Write([]byte(rest[:k]))
		rest = rest[k:]
	}
	if got := chunked.Report(end); !reflect.DeepEqual(got, want) {
		t.Fatalf("chunked report differs:\n got %+v\nwant %+v", got, want)
	}
	return want
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRecordedStreams(t *testing.T) {
	tests := []struct {
		file    string
		dialect Dialect
		want    Report
	}{
		{
			file: "anthropic_stream.sse", dialect: Anthropic,
			want: Report{
				Tokens: Tokens{
					Input: new(int64(12)), CacheRead: new(int64(30000)), CacheWrite: new(int64(512)), CacheWriteLong: new(int64(1536)),
					Output: new(int64(87)), Reasoning: new(int64(40)),
				},
				Outcome: Completed, Tier: "standard", SawOutput: true,
			},
		},
		{
			// message_delta usage replaces message_start's input count.
			file: "anthropic_web_search.sse", dialect: Anthropic,
			want: Report{
				Tokens:  Tokens{Input: new(int64(10682)), CacheRead: new(int64(0)), CacheWrite: new(int64(0)), Output: new(int64(510))},
				Outcome: Completed, SawOutput: true,
			},
		},
		{
			file: "responses_stream.sse", dialect: Responses,
			want: Report{
				Tokens: Tokens{
					Input: new(int64(1000)), CacheRead: new(int64(4000)), CacheWrite: new(int64(3000)), CacheWriteLong: new(int64(4000)),
					Output: new(int64(900)), Reasoning: new(int64(600)),
				},
				Outcome: Completed, Tier: "priority", SawOutput: true,
			},
		},
		{
			// api.x.ai, recorded 2026-11-23: reasoning summary events and
			// usage fields of its own.
			file: "xai_responses_stream.sse", dialect: Responses,
			want: Report{
				Tokens:  Tokens{Input: new(int64(71)), CacheRead: new(int64(128)), Output: new(int64(105)), Reasoning: new(int64(104))},
				Outcome: Completed, Tier: "default", SawOutput: true,
			},
		},
		{
			file: "chat_stream.sse", dialect: Chat,
			want: Report{
				Tokens:  Tokens{Input: new(int64(93)), CacheRead: new(int64(1024)), Output: new(int64(46)), Reasoning: new(int64(10))},
				Outcome: Completed, Tier: "default", SawOutput: true,
			},
		},
		{
			file: "llamacpp_chat_stream.sse", dialect: Chat,
			want: Report{
				Tokens:  Tokens{Input: new(int64(11)), Output: new(int64(2))},
				Outcome: Completed, SawOutput: true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			got := feed(t, tt.dialect, true, fixture(t, tt.file), EOF)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %s\nwant %s", show(got), show(tt.want))
			}
		})
	}
}

func TestStreamOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		dialect Dialect
		body    string
		end     End
		outcome string
		code    string
		output  bool
	}{
		{
			name: "anthropic overload before output", dialect: Anthropic,
			body:    "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
			outcome: Failed, code: "overloaded_error",
		},
		{
			name: "anthropic max_tokens", dialect: Anthropic,
			body:    "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":5}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			outcome: Incomplete, code: "max_tokens",
		},
		{
			name: "anthropic compaction stop", dialect: Anthropic,
			body: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"compaction\",\"content\":null}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"compaction_delta\",\"content\":\"summary\"}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"compaction\"},\"usage\":{\"output_tokens\":42}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "anthropic compaction block without delta sets output", dialect: Anthropic,
			body: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"compaction\",\"content\":\"summary\"}}\n\n" +
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"compaction\"}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "anthropic refusal", dialect: Anthropic,
			body:    "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"}}\n\n",
			outcome: Failed, code: "refusal",
		},
		{
			name: "anthropic cut after output", dialect: Anthropic,
			body:    "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n",
			outcome: Truncated, output: true,
		},
		{
			name: "responses failed with capacity", dialect: Responses,
			body:    "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_is_overloaded\",\"message\":\"Selected model is at capacity.\"}}}\n\n",
			outcome: Failed, code: "server_is_overloaded",
		},
		{
			name: "responses error event uses the nested code", dialect: Responses,
			body:    "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"service_unavailable_error\",\"code\":\"server_is_overloaded\",\"message\":\"x\"}}\n\n",
			outcome: Failed, code: "server_is_overloaded",
		},
		{
			name: "responses incomplete", dialect: Responses,
			body:    "data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n",
			outcome: Incomplete, code: "max_output_tokens", output: true,
		},
		{
			name: "responses upstream broke", dialect: Responses,
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n",
			end:  UpstreamBroke, outcome: UpstreamError, output: true,
		},
		{
			name: "responses client went away", dialect: Responses,
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n",
			end:  ClientGone, outcome: ClientClosed, output: true,
		},
		{
			name: "chat error chunk", dialect: Chat,
			body:    "data: {\"error\":{\"code\":\"model_overloaded\",\"message\":\"busy\"}}\n\n",
			outcome: Failed, code: "model_overloaded",
		},
		{
			name: "chat length", dialect: Chat,
			body:    "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n",
			outcome: Incomplete, code: "length", output: false,
		},
		{
			name: "chat empty preamble before error does not mark output", dialect: Chat,
			body:    "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\ndata: {\"error\":{\"code\":\"server_error\"}}\n\n",
			outcome: Failed, code: "server_error", output: false,
		},
		{
			name: "chat reasoning sets output", dialect: Chat,
			body:    "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning\":\"hmm\"}}]}\n\ndata: [DONE]\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "chat reasoning_content sets output", dialect: Chat,
			body:    "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"think\"}}]}\n\ndata: [DONE]\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "chat refusal sets output", dialect: Chat,
			body:    "data: {\"choices\":[{\"index\":0,\"delta\":{\"refusal\":\"no\"}}]}\n\ndata: [DONE]\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "chat tool_calls sets output and finishes without DONE", dialect: Chat,
			body:    "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\"}]}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "chat empty tool_calls array does not set output", dialect: Chat,
			body:    "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[]}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
			outcome: Completed, output: false,
		},
		{
			name: "chat stop without DONE is completed", dialect: Chat,
			body:    "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "chat stop followed by upstream break stays upstream_error", dialect: Chat,
			body: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
			end:  UpstreamBroke, outcome: UpstreamError, output: true,
		},
		{
			name: "responses empty output_item.added before failure does not set output", dialect: Responses,
			body:    "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"rate_limit_exceeded\"}}}\n\n",
			outcome: Failed, code: "rate_limit_exceeded", output: false,
		},
		{
			name: "responses empty reasoning item.added and item.done before failure does not set output", dialect: Responses,
			body:    "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"reasoning\",\"summary\":[]}}\n\nevent: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"reasoning\",\"summary\":[]}}\n\nevent: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\"}}}\n\n",
			outcome: Failed, code: "server_error", output: false,
		},
		{
			name: "responses cancelled stream", dialect: Responses,
			body:    "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\nevent: response.cancelled\ndata: {\"type\":\"response.cancelled\",\"response\":{\"status\":\"cancelled\"}}\n\n",
			outcome: Incomplete, code: "cancelled", output: true,
		},
		{
			name: "responses zero-arg function_call output_item.done sets output", dialect: Responses,
			body:    "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"status\":\"in_progress\",\"name\":\"now\",\"arguments\":\"\"}}\n\nevent: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"status\":\"completed\",\"name\":\"now\",\"arguments\":\"{}\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "anthropic zero-arg tool_use sets output", dialect: Anthropic,
			body:    "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"get_time\",\"input\":{}}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			outcome: Completed, output: true,
		},
		{
			name: "anthropic empty text block_start before error does not set output", dialect: Anthropic,
			body:    "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n",
			outcome: Failed, code: "overloaded_error", output: false,
		},
		{
			name: "crlf lines and no final blank line", dialect: Chat,
			body:    "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r\n\r\ndata: [DONE]",
			outcome: Completed, output: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := feed(t, tt.dialect, true, tt.body, tt.end)
			if got.Outcome != tt.outcome || got.ErrorCode != tt.code || got.SawOutput != tt.output {
				t.Errorf("got %s/%s output=%v, want %s/%s output=%v",
					got.Outcome, got.ErrorCode, got.SawOutput, tt.outcome, tt.code, tt.output)
			}
		})
	}
}

func TestOversizedTerminalEventKeepsItsName(t *testing.T) {
	body := "event: response.completed\ndata: {\"pad\":\"" + strings.Repeat("x", maxEvent) + "\"}\n\n"
	got := feed(t, Responses, true, body, EOF)
	if got.Outcome != Completed || got.Tokens.Known() {
		t.Errorf("got %s", show(got))
	}

	// Oversized data line before event name in the same SSE event must not
	// prematurely dispatch mid-event on a single Write.
	reversed := "data: {\"pad\":\"" + strings.Repeat("x", maxEvent) + "\"}\nevent: response.completed\n\n"
	got = feed(t, Responses, true, reversed, EOF)
	if got.Outcome != Completed || got.Tokens.Known() {
		t.Errorf("reversed oversized event got %s", show(got))
	}
}

func TestResponsesCacheWriteDetailsEdgeCases(t *testing.T) {
	// Details present without cache_write_tokens must not double-count input.
	body := `{"status":"completed","usage":{"input_tokens":12000,"input_tokens_details":{"cached_tokens":4000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}},"output_tokens":900}}`
	got := feed(t, Responses, false, body, EOF)
	want := Report{
		Tokens: Tokens{
			Input: new(int64(1000)), CacheRead: new(int64(4000)),
			CacheWrite: new(int64(3000)), CacheWriteLong: new(int64(4000)), Output: new(int64(900)),
		},
		Outcome: Completed,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("details without total:\n got %s\nwant %s", show(got), show(want))
	}

	// Empty cache_write_tokens_details {} must not drop cache_write_tokens.
	bodyEmpty := `{"status":"completed","usage":{"input_tokens":12000,"input_tokens_details":{"cached_tokens":4000,"cache_write_tokens":7000,"cache_write_tokens_details":{}},"output_tokens":900}}`
	got = feed(t, Responses, false, bodyEmpty, EOF)
	wantEmpty := Report{
		Tokens: Tokens{
			Input: new(int64(1000)), CacheRead: new(int64(4000)),
			CacheWrite: new(int64(7000)), Output: new(int64(900)),
		},
		Outcome: Completed,
	}
	if !reflect.DeepEqual(got, wantEmpty) {
		t.Errorf("empty details object:\n got %s\nwant %s", show(got), show(wantEmpty))
	}
}

func TestAnthropicMultiDeltaAndStaleCacheCreation(t *testing.T) {
	// Multiple message_delta events accumulate non-nil fields; an updated
	// cache_creation_input_tokens without a breakdown invalidates the stale breakdown.
	stream := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":2048,"cache_read_input_tokens":100,"cache_creation":{"ephemeral_5m_input_tokens":512,"ephemeral_1h_input_tokens":1536},"output_tokens":1,"service_tier":"standard"}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{},"usage":{"input_tokens":500,"cache_creation_input_tokens":4096,"output_tokens":40,"output_tokens_details":{"thinking_tokens":15}}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":80}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
	got := feed(t, Anthropic, true, stream, EOF)
	want := Report{
		Tokens: Tokens{
			Input: new(int64(500)), CacheRead: new(int64(100)), CacheWrite: new(int64(4096)),
			Output: new(int64(80)), Reasoning: new(int64(15)),
		},
		Outcome: Completed, Tier: "standard", SawOutput: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("multi-delta + stale cache_creation:\n got %s\nwant %s", show(got), show(want))
	}

	// Repeating the same cache_creation_input_tokens total without resending
	// cache_creation keeps the existing 5m/1h breakdown.
	sameTotal := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":2048,"cache_creation":{"ephemeral_5m_input_tokens":512,"ephemeral_1h_input_tokens":1536},"output_tokens":1}}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"cache_creation_input_tokens":2048,"output_tokens":20}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
	got = feed(t, Anthropic, true, sameTotal, EOF)
	wantSame := Report{
		Tokens: Tokens{
			Input: new(int64(10)), CacheWrite: new(int64(512)), CacheWriteLong: new(int64(1536)), Output: new(int64(20)),
		},
		Outcome: Completed,
	}
	if !reflect.DeepEqual(got, wantSame) {
		t.Errorf("unchanged cache_creation_input_tokens:\n got %s\nwant %s", show(got), show(wantSame))
	}
}

func TestBodies(t *testing.T) {
	tests := []struct {
		name    string
		dialect Dialect
		body    string
		want    Report
	}{
		{
			name: "anthropic message", dialect: Anthropic,
			body: `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":38,"cache_creation_input_tokens":100,"cache_read_input_tokens":0,"output_tokens":13,"service_tier":"standard","speed":"fast"}}`,
			want: Report{
				Tokens:  Tokens{Input: new(int64(38)), CacheRead: new(int64(0)), CacheWrite: new(int64(100)), Output: new(int64(13))},
				Outcome: Completed, Tier: "fast",
			},
		},
		{
			name: "anthropic compaction", dialect: Anthropic,
			body: `{"id":"msg_cmp","type":"message","role":"assistant","content":[{"type":"compaction","content":"summary"}],"stop_reason":"compaction","usage":{"input_tokens":500,"output_tokens":42}}`,
			want: Report{
				Tokens:  Tokens{Input: new(int64(500)), Output: new(int64(42))},
				Outcome: Completed,
			},
		},
		{
			name: "anthropic count_tokens", dialect: Anthropic,
			body: `{"input_tokens":2095}`,
			want: Report{Outcome: Completed},
		},
		{
			name: "responses incomplete", dialect: Responses,
			body: `{"id":"resp_1","object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"service_tier":"default","usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":0},"output_tokens":20,"output_tokens_details":{"reasoning_tokens":20}}}`,
			want: Report{
				Tokens:  Tokens{Input: new(int64(50)), CacheRead: new(int64(0)), Output: new(int64(20)), Reasoning: new(int64(20))},
				Outcome: Incomplete, ErrorCode: "max_output_tokens", Tier: "default",
			},
		},
		{
			name: "responses cancelled", dialect: Responses,
			body: `{"id":"resp_2","object":"response","status":"cancelled","usage":{"input_tokens":50,"output_tokens":3}}`,
			want: Report{
				Tokens:  Tokens{Input: new(int64(50)), Output: new(int64(3))},
				Outcome: Incomplete, ErrorCode: "cancelled",
			},
		},
		{
			name: "chat completion", dialect: Chat,
			body: `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`,
			want: Report{Tokens: Tokens{Input: new(int64(20)), Output: new(int64(5))}, Outcome: Completed},
		},
		{
			name: "chat error object", dialect: Chat,
			body: `{"error":{"message":"bad","type":"invalid_request_error","code":"context_length_exceeded"}}`,
			want: Report{Outcome: Failed, ErrorCode: "context_length_exceeded"},
		},
		{
			name: "not json", dialect: Chat,
			body: `<html>`,
			want: Report{Outcome: Completed},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := feed(t, tt.dialect, false, tt.body, EOF); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got  %s\nwant %s", show(got), show(tt.want))
			}
		})
	}
	tap := NewTap(Chat, false)
	tap.Write([]byte(`{"usage":{"prompt_tokens":1`))
	if got := tap.Report(ClientGone); got.Outcome != ClientClosed || got.Tokens.Known() {
		t.Errorf("cut body: got %s", show(got))
	}
}

func TestErrorCode(t *testing.T) {
	tests := map[string]string{
		`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`:       "overloaded_error",
		`{"error":{"message":"x","type":"invalid_request_error","code":"model_not_found"}}`: "model_not_found",
		`{"error":{"type":"usage_limit_reached","resets_at":1763900000}}`:                   "usage_limit_reached",
		`{"code":"slow_down"}`:                                "slow_down",
		`{"error":{"code":"Selected model is at capacity."}}`: "Selectedmodelisatcapacity.",
		`not json`: "",
		`{"error":{"code":` + `"` + strings.Repeat("a", 100) + `"}}`: strings.Repeat("a", 64),
	}
	for body, want := range tests {
		if got := ErrorCode([]byte(body)); got != want {
			t.Errorf("ErrorCode(%s) = %q, want %q", body, got, want)
		}
	}
	for code, want := range map[string]bool{
		"server_is_overloaded": true, "overloaded_error": true, "slow_down": true,
		"model_at_capacity": true, "rate_limit_exceeded": false, "": false,
	} {
		if IsOverloadCode(code) != want {
			t.Errorf("IsOverloadCode(%q) = %v", code, !want)
		}
	}
}

func show(r Report) string {
	v := func(p *int64) string {
		if p == nil {
			return "nil"
		}
		return strconv.FormatInt(*p, 10)
	}
	t := r.Tokens
	return fmt.Sprintf("%s/%s tier=%q output=%v in=%s cr=%s cw=%s cwl=%s out=%s rs=%s",
		r.Outcome, r.ErrorCode, r.Tier, r.SawOutput, v(t.Input), v(t.CacheRead), v(t.CacheWrite),
		v(t.CacheWriteLong), v(t.Output), v(t.Reasoning))
}
