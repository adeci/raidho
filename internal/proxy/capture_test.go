package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adeci/raidho/internal/capture"
)

func attachCapture(t *testing.T, e *env, maxQueueBytes int64) *capture.Store {
	t.Helper()
	st, err := capture.Open(context.Background(), filepath.Join(t.TempDir(), "captures.db"), capture.Options{
		MaxQueueBytes: maxQueueBytes,
		Log:           slog.New(slog.DiscardHandler),
		Now:           e.clock.Now,
		OnDrop:        e.reg.CaptureDropped,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.proxy.Capture = st
	return st
}

func TestCaptureStreamingAndNonStreamingAndSkip(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	e.addStatic(t)
	capStore := attachCapture(t, e, 0)

	capSecret, _, err := e.keys.Create(ctx, "captured", 0, nil, true, "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Capture-off key ("laptop") produces zero captures.
	resp := e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"off"}]}`)
	_ = read(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("capture-off status = %d", resp.StatusCode)
	}
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	list, err := capStore.List(ctx, capture.Filter{})
	if err != nil || len(list) != 0 {
		t.Fatalf("capture-off wrote captures: %+v, %v", list, err)
	}

	// 2. count_tokens is skipped even for capture-on keys.
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"input_tokens":42}`)
	})
	resp = e.post(t, "/v1/messages/count_tokens", `{"model":"claude-x","messages":[{"role":"user","content":"count"}]}`,
		"Authorization", "Bearer "+capSecret)
	_ = read(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("count_tokens status = %d", resp.StatusCode)
	}
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	list, err = capStore.List(ctx, capture.Filter{})
	if err != nil || len(list) != 0 {
		t.Fatalf("count_tokens was captured: %+v, %v", list, err)
	}

	// 3. Streaming 2xx Messages capture with SSE assembly, raw wire preservation,
	// session/sticky_key, tokens, cost, and header sanitization.
	sse := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_cap1","type":"message","role":"assistant","model":"claude-x","content":[],"usage":{"input_tokens":100,"cache_read_input_tokens":20,"cache_creation_input_tokens":10,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello <world>!"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
		``,
	}, "\n")
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Set-Cookie", "secret=cookie")
		w.Header().Set("Anthropic-Organization-Id", "org_secret")
		w.Header().Set("X-Request-Id", "up-req-1")
		w.WriteHeader(200)
		io.WriteString(w, sse)
	})

	reqBody := `{"model":"claude-x","stream":true,"messages":[{"role":"user","content":"<system-reminder>hi</system-reminder>"}]}`
	resp = e.post(t, "/v1/messages", reqBody,
		"Authorization", "Bearer "+capSecret,
		"X-Api-Key", "should-not-capture",
		"Cookie", "client=cookie",
		"X-Claude-Code-Session-Id", "sess-stream-1",
		"X-Custom-Client", "kept",
	)
	gotBody := read(t, resp)
	if resp.StatusCode != 200 || gotBody != sse {
		t.Fatalf("stream status=%d body mismatch", resp.StatusCode)
	}
	reqID := resp.Header.Get("X-Raidho-Request-Id")
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	recs, err := capStore.GetByRequestID(ctx, reqID, true)
	if err != nil || len(recs) != 1 {
		t.Fatalf("GetByRequestID(%q) = %d, %v", reqID, len(recs), err)
	}
	rec := recs[0]
	if rec.KeyName != "captured" || rec.Model != "claude-x" || rec.Route != "messages" || rec.Format != "messages" ||
		rec.Upstream != "fake" || rec.Account != "a1" || rec.StickyKey != "sess-stream-1" ||
		!rec.Stream || rec.Status != 200 || rec.Outcome != "completed" {
		t.Fatalf("summary = %+v", rec.Summary)
	}
	if rec.InTok != 100 || rec.CacheReadTok != 20 || rec.CacheWriteTok != 10 || rec.OutTok != 5 || rec.CostMicros == 0 {
		t.Fatalf("tokens/cost = in:%d cr:%d cw:%d out:%d cost:%d", rec.InTok, rec.CacheReadTok, rec.CacheWriteTok, rec.OutTok, rec.CostMicros)
	}
	if rec.ReqHeaders.Get("Authorization") != "" || rec.ReqHeaders.Get("X-Api-Key") != "" || rec.ReqHeaders.Get("Cookie") != "" {
		t.Fatalf("client credentials leaked into req_headers: %v", rec.ReqHeaders)
	}
	if rec.ReqHeaders.Get("X-Custom-Client") != "kept" {
		t.Fatalf("expected custom client header, got %v", rec.ReqHeaders)
	}
	if rec.RespHeaders.Get("Set-Cookie") != "" || rec.RespHeaders.Get("Anthropic-Organization-Id") != "" {
		t.Fatalf("sensitive response headers leaked: %v", rec.RespHeaders)
	}
	if rec.RespHeaders.Get("X-Request-Id") != "up-req-1" {
		t.Fatalf("expected X-Request-Id in resp_headers, got %v", rec.RespHeaders)
	}
	if !strings.Contains(string(rec.Request), "<system-reminder>hi</system-reminder>") {
		t.Fatalf("rehydrated request lost/escaped content: %s", rec.Request)
	}
	if !strings.Contains(string(rec.Response), "Hello <world>!") {
		t.Fatalf("assembled response missing text: %s", rec.Response)
	}
	if rec.RawResponse != sse {
		t.Fatalf("raw_response mismatch: len=%d want=%d", len(rec.RawResponse), len(sse))
	}
}

func TestCaptureNon2xxLargeReturnAndFailoverAndFail(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 2)
	capStore := attachCapture(t, e, 0)

	capSecret, _, err := e.keys.Create(ctx, "cap-err", 0, nil, true, "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. upstream.Return with response body larger than maxErrorBody (1 MiB)
	// must be teed past maxErrorBody without premature truncation.
	bigMsg := strings.Repeat("A", maxErrorBody+4096)
	bigJSON, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "invalid_request_error", "message": bigMsg},
	})
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write(bigJSON)
	})
	resp := e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"bigerr"}]}`,
		"Authorization", "Bearer "+capSecret)
	clientGot := read(t, resp)
	if resp.StatusCode != 400 || len(clientGot) != len(bigJSON) {
		t.Fatalf("client got status=%d len=%d want=%d", resp.StatusCode, len(clientGot), len(bigJSON))
	}
	reqIDBig := resp.Header.Get("X-Raidho-Request-Id")
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	recs, err := capStore.GetByRequestID(ctx, reqIDBig, true)
	if err != nil || len(recs) != 1 {
		t.Fatalf("big error capture = %d, %v", len(recs), err)
	}
	if recs[0].RespTruncated || recs[0].RespRawBytes != int64(len(bigJSON)) || recs[0].RawResponse != string(bigJSON) {
		t.Fatalf("big error body was truncated: truncated=%v rawBytes=%d want=%d rawLen=%d",
			recs[0].RespTruncated, recs[0].RespRawBytes, len(bigJSON), len(recs[0].RawResponse))
	}
	if recs[0].Status != 400 || recs[0].Outcome != "failed" {
		t.Fatalf("big error summary = %+v", recs[0].Summary)
	}

	// 2. Failover: first attempt returns 503 (non-Return), second succeeds 200;
	// both attempts are captured under the same request_id.
	var calls atomic.Int32
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"type":"overloaded_error","message":"busy"}}`)
			return
		}
		anthropicOK(w)
	})
	resp = e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"retry"}]}`,
		"Authorization", "Bearer "+capSecret)
	_ = read(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("failover status = %d", resp.StatusCode)
	}
	reqIDRetry := resp.Header.Get("X-Raidho-Request-Id")
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	recs, err = capStore.GetByRequestID(ctx, reqIDRetry, false)
	if err != nil || len(recs) != 2 {
		t.Fatalf("failover captures = %d, %v", len(recs), err)
	}
	if recs[0].Status != 503 || recs[0].Outcome != "failed" || recs[0].ErrorCode != "overloaded_error" {
		t.Fatalf("attempt 1 = %+v", recs[0].Summary)
	}
	if recs[1].Status != 200 || recs[1].Outcome != "completed" {
		t.Fatalf("attempt 2 = %+v", recs[1].Summary)
	}

	// 3. Prepare failure calls fail() -> captured with status 0 & prepare_failed.
	e.kind.BaseURL = "http://[::1]:badport"
	resp = e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"prep"}]}`,
		"Authorization", "Bearer "+capSecret)
	_ = read(t, resp)
	reqIDFail := resp.Header.Get("X-Raidho-Request-Id")
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	recs, err = capStore.GetByRequestID(ctx, reqIDFail, false)
	if err != nil || len(recs) != 2 {
		t.Fatalf("prepare-fail captures = %d, %v", len(recs), err)
	}
	if recs[0].Status != 0 || recs[0].Outcome != "upstream_error" || recs[0].ErrorCode != codePrepareFailed || len(recs[0].Response) != 0 {
		t.Fatalf("prepare-fail record = %+v resp=%s", recs[0].Summary, recs[0].Response)
	}
}

func TestCaptureDropMetricCountedOnceAndLiveToggle(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	// Tiny 1-byte queue forces every Enqueue to drop via budget check.
	capStore := attachCapture(t, e, 1)

	capSecret, _, err := e.keys.Create(ctx, "cap-drop", 0, nil, true, "")
	if err != nil {
		t.Fatal(err)
	}
	resp := e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"drop me"}]}`,
		"Authorization", "Bearer "+capSecret)
	_ = read(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := capStore.Dropped(); got != 1 {
		t.Fatalf("capStore.Dropped() = %d, want 1", got)
	}
	var buf bytes.Buffer
	if err := e.reg.Write(&buf, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "raidho_capture_dropped_total 1\n") {
		t.Fatalf("expected exactly 1 drop in metrics (no double-count):\n%s", buf.String())
	}

	// Verify live SetCapture toggle applies to new requests while an in-flight
	// request finishes with its request-start snapshot.
	capStore2 := attachCapture(t, e, 0)
	started := make(chan struct{})
	release := make(chan struct{})
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		anthropicOK(w)
	})
	done := make(chan *http.Response, 1)
	go func() {
		done <- e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"inflight"}]}`,
			"Authorization", "Bearer "+capSecret)
	}()
	<-started
	if err := e.keys.SetCapture(ctx, "cap-drop", false); err != nil {
		t.Fatal(err)
	}
	close(release)
	resp1 := <-done
	_ = read(t, resp1)
	reqID1 := resp1.Header.Get("X-Raidho-Request-Id")

	e.setHandler(func(w http.ResponseWriter, r *http.Request) { anthropicOK(w) })
	resp2 := e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"after-off"}]}`,
		"Authorization", "Bearer "+capSecret)
	_ = read(t, resp2)

	if err := capStore2.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	list, err := capStore2.List(ctx, capture.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].RequestID != reqID1 {
		t.Fatalf("captures after live toggle = %+v, want only in-flight %q", list, reqID1)
	}
}
