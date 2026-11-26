package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/capture"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/scrub"
)

const (
	testAWSKey = "AKIA47CR2N3P5Q7R6S2T"
	testHFKey  = "hf_AbCdEfGhIjKlMnOpQrStUvWxYzAbCdEfGh"
)

func attachScrubber(t *testing.T, e *env) *scrub.Scrubber {
	t.Helper()
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 7)
	}
	sc, err := scrub.New(k, scrub.Config{})
	if err != nil {
		t.Fatal(err)
	}
	e.proxy.Scrub = sc
	return sc
}

func TestScrubRedactCaptureLiveMetricsAndLogs(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	attachScrubber(t, e)
	capStore := attachCapture(t, e, 0)

	var logBuf bytes.Buffer
	e.proxy.Log = slog.New(slog.NewJSONHandler(&logBuf, nil))

	events, cancel := e.live.Subscribe()
	defer cancel()

	secret, _, err := e.keys.Create(ctx, "agent-redact", 0, nil, true, "redact")
	if err != nil {
		t.Fatal(err)
	}

	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		// Upstream attempts to spoof X-Raidho-Scrubbed; proxy must overwrite/strip it.
		w.Header().Set("X-Raidho-Scrubbed", "99")
		anthropicOK(w)
	})

	reqBody := `{"model":"claude-x","messages":[{"role":"user","content":"aws=` + testAWSKey + ` hf=` + testHFKey + `"}]}`
	resp := e.post(t, "/v1/messages", reqBody, "Authorization", "Bearer "+secret)
	_ = read(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Raidho-Scrubbed"); got != "2" {
		t.Fatalf("X-Raidho-Scrubbed = %q, want 2", got)
	}

	// Upstream received ONLY scrubbed bytes.
	e.mu.Lock()
	upBody := string(e.bodies[len(e.bodies)-1])
	e.mu.Unlock()
	if strings.Contains(upBody, testAWSKey) || strings.Contains(upBody, testHFKey) {
		t.Fatalf("raw secret reached upstream: %s", upBody)
	}
	if !strings.Contains(upBody, "[REDACTED:aws_access_key_id:") || !strings.Contains(upBody, "[REDACTED:huggingface_token:") {
		t.Fatalf("upstream missing placeholders: %s", upBody)
	}

	// captures.db received ONLY scrubbed bytes + metadata.
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	reqID := resp.Header.Get("X-Raidho-Request-Id")
	caps, err := capStore.GetByRequestID(ctx, reqID, false)
	if err != nil || len(caps) != 1 {
		t.Fatalf("captures = %d, %v", len(caps), err)
	}
	if strings.Contains(string(caps[0].Request), testAWSKey) || strings.Contains(string(caps[0].Request), testHFKey) {
		t.Fatalf("raw secret stored in captures.db: %s", caps[0].Request)
	}
	if caps[0].ScrubHits != 2 || caps[0].ScrubRules["aws_access_key_id"] != 1 || caps[0].ScrubRules["huggingface_token"] != 1 {
		t.Fatalf("capture scrub metadata = hits:%d rules:%v", caps[0].ScrubHits, caps[0].ScrubRules)
	}

	// Ledger persisted hits + rules; public Attempt JSON omits rules.
	attempts, err := e.ledger.Attempts(ctx, ledger.Filter{Since: t0.Add(-time.Hour), RequestID: reqID}, 0, 10)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("attempts = %+v, %v", attempts, err)
	}
	if attempts[0].ScrubHits != 2 || attempts[0].ScrubRules["aws_access_key_id"] != 1 || attempts[0].ScrubRules["huggingface_token"] != 1 {
		t.Fatalf("ledger scrub = hits:%d rules:%v", attempts[0].ScrubHits, attempts[0].ScrubRules)
	}

	// Live events carry scrub_hits + scrub_action="redact" and NEVER rule names.
	evStart := <-events
	evOut := <-events
	evEnd := <-events
	if evStart.Type != "start" || evStart.Entry.ScrubHits != 2 || evStart.Entry.ScrubAction != "redact" {
		t.Fatalf("live start = %+v", evStart)
	}
	if evOut.Type != "output" || evOut.Entry.ScrubHits != 2 || evOut.Entry.ScrubAction != "redact" {
		t.Fatalf("live output = %+v", evOut)
	}
	if evEnd.Type != "end" || evEnd.Entry.ScrubHits != 2 || evEnd.Entry.ScrubAction != "redact" {
		t.Fatalf("live end = %+v", evEnd)
	}
	rawLive, _ := json.Marshal(evEnd)
	if strings.Contains(string(rawLive), "aws_access_key_id") || strings.Contains(string(rawLive), testAWSKey) {
		t.Fatalf("live event leaked rule or secret: %s", rawLive)
	}

	// Structured log has rule IDs, NEVER raw secret values.
	logText := logBuf.String()
	if !strings.Contains(logText, "aws_access_key_id") || !strings.Contains(logText, "huggingface_token") {
		t.Fatalf("attempt log missing rule IDs: %s", logText)
	}
	if strings.Contains(logText, testAWSKey) || strings.Contains(logText, testHFKey) {
		t.Fatalf("attempt log leaked secret value: %s", logText)
	}

	// Metrics record redact + 2 redactions, no rule label.
	var mbuf bytes.Buffer
	if err := e.reg.Write(&mbuf, nil); err != nil {
		t.Fatal(err)
	}
	m := mbuf.String()
	if !strings.Contains(m, `raidho_scrub_requests_total{action="redact"} 1`) ||
		!strings.Contains(m, `raidho_scrub_redactions_total{action="redact"} 2`) ||
		strings.Contains(m, "aws_access_key_id") {
		t.Fatalf("unexpected metrics:\n%s", m)
	}
}

func TestScrubBlockUnrewritableErrorSpoofAndCountTokens(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	attachScrubber(t, e)
	capStore := attachCapture(t, e, 0)

	blockSecret, _, err := e.keys.Create(ctx, "agent-block", 0, nil, true, "block")
	if err != nil {
		t.Fatal(err)
	}
	redactSecret, _, err := e.keys.Create(ctx, "agent-redact", 0, nil, true, "redact")
	if err != nil {
		t.Fatal(err)
	}

	var upCalls atomic.Int32
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		upCalls.Add(1)
		w.Header().Set("X-Raidho-Scrubbed", "42")
		if r.URL.Path == "/v1/messages/count_tokens" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"input_tokens":7}`)
			return
		}
		anthropicOK(w)
	})

	events, cancel := e.live.Subscribe()
	defer cancel()

	// 1. Block mode returns HTTP 400 secret_blocked + X-Should-Retry: false, never forwards or captures.
	resp := e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"`+testHFKey+` `+testAWSKey+`"}]}`,
		"Authorization", "Bearer "+blockSecret)
	body := read(t, resp)
	reqID := resp.Header.Get("X-Raidho-Request-Id")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("block status = %d, want 400; body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Should-Retry") != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", resp.Header.Get("X-Should-Retry"))
	}
	if resp.Header.Get("X-Raidho-Scrubbed") != "" {
		t.Fatalf("blocked response should not set X-Raidho-Scrubbed: %q", resp.Header.Get("X-Raidho-Scrubbed"))
	}
	if strings.Contains(body, testAWSKey) || strings.Contains(body, testHFKey) {
		t.Fatalf("block error leaked secret value: %s", body)
	}
	if !strings.Contains(body, "aws_access_key_id, huggingface_token") || !strings.Contains(body, reqID) {
		t.Fatalf("block error missing sorted rules or request_id: %s", body)
	}
	if upCalls.Load() != 0 {
		t.Fatalf("upstream called %d times on block", upCalls.Load())
	}

	ev := <-events
	if ev.Type != "end" || ev.Entry.Outcome != ledger.Rejected || ev.Entry.ErrorCode != codeSecretBlocked ||
		ev.Entry.ScrubHits != 2 || ev.Entry.ScrubAction != "block" {
		t.Fatalf("blocked live event = %+v", ev)
	}
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if list, _ := capStore.List(ctx, capture.Filter{}); len(list) != 0 {
		t.Fatalf("blocked request wrote captures: %+v", list)
	}
	atts, err := e.ledger.Attempts(ctx, ledger.Filter{Since: t0.Add(-time.Hour), RequestID: reqID}, 0, 5)
	if err != nil || len(atts) != 1 || atts[0].Upstream != "" || atts[0].Outcome != ledger.Rejected ||
		atts[0].ErrorCode != codeSecretBlocked || atts[0].ScrubHits != 2 {
		t.Fatalf("blocked ledger row = %+v, %v", atts, err)
	}

	// 2. Unrewritable object-key finding in redact mode fails closed with 400 secret_blocked.
	resp = e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"ok"}],"metadata":{"`+testAWSKey+`":"v"}}`,
		"Authorization", "Bearer "+redactSecret)
	body = read(t, resp)
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("X-Should-Retry") != "false" || strings.Contains(body, testAWSKey) {
		t.Fatalf("unrewritable status=%d retry=%q body=%s", resp.StatusCode, resp.Header.Get("X-Should-Retry"), body)
	}
	if upCalls.Load() != 0 {
		t.Fatalf("upstream called on unrewritable finding")
	}

	// 3. Clean request strips upstream's spoofed X-Raidho-Scrubbed header and counts clean metric.
	resp = e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"hello world"}]}`,
		"Authorization", "Bearer "+redactSecret)
	_ = read(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Raidho-Scrubbed") != "" {
		t.Fatalf("clean request status=%d X-Raidho-Scrubbed=%q", resp.StatusCode, resp.Header.Get("X-Raidho-Scrubbed"))
	}

	// 4. count_tokens is scrubbed in redact mode (and never captured) and blocked in block mode.
	resp = e.post(t, "/v1/messages/count_tokens", `{"model":"claude-x","messages":[{"role":"user","content":"`+testAWSKey+`"}]}`,
		"Authorization", "Bearer "+redactSecret)
	_ = read(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Raidho-Scrubbed") != "1" {
		t.Fatalf("count_tokens redact status=%d header=%q", resp.StatusCode, resp.Header.Get("X-Raidho-Scrubbed"))
	}
	e.mu.Lock()
	ctBody := string(e.bodies[len(e.bodies)-1])
	e.mu.Unlock()
	if strings.Contains(ctBody, testAWSKey) || !strings.Contains(ctBody, "[REDACTED:aws_access_key_id:") {
		t.Fatalf("count_tokens body not scrubbed: %s", ctBody)
	}

	beforeBlockCT := upCalls.Load()
	resp = e.post(t, "/v1/messages/count_tokens", `{"model":"claude-x","messages":[{"role":"user","content":"`+testAWSKey+`"}]}`,
		"Authorization", "Bearer "+blockSecret)
	_ = read(t, resp)
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("X-Should-Retry") != "false" || upCalls.Load() != beforeBlockCT {
		t.Fatalf("count_tokens block failed: status=%d retry=%q calls=%d", resp.StatusCode, resp.Header.Get("X-Should-Retry"), upCalls.Load())
	}

	// 5. scrub_error (nesting > 512) returns HTTP 400 scrub_error + X-Should-Retry: false.
	deep := `{"model":"claude-x","messages":` + strings.Repeat("[", 600) + `1` + strings.Repeat("]", 600) + `}`
	resp = e.post(t, "/v1/messages", deep, "Authorization", "Bearer "+redactSecret)
	body = read(t, resp)
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("X-Should-Retry") != "false" || !strings.Contains(body, "could not inspect request body") {
		t.Fatalf("scrub_error status=%d retry=%q body=%s", resp.StatusCode, resp.Header.Get("X-Should-Retry"), body)
	}
	var mbuf bytes.Buffer
	_ = e.reg.Write(&mbuf, nil)
	if !strings.Contains(mbuf.String(), `raidho_scrub_requests_total{action="error"} 1`) ||
		!strings.Contains(mbuf.String(), `raidho_scrub_requests_total{action="clean"} 1`) {
		t.Fatalf("missing clean/error scrub metrics:\n%s", mbuf.String())
	}
}

func TestScrubRedactFailoverDeduplication(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 2)
	attachScrubber(t, e)
	capStore := attachCapture(t, e, 0)

	secret, _, err := e.keys.Create(ctx, "agent-retry", 0, nil, true, "redact")
	if err != nil {
		t.Fatal(err)
	}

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

	resp := e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"`+testAWSKey+`"}]}`,
		"Authorization", "Bearer "+secret)
	_ = read(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("X-Raidho-Scrubbed") != "1" {
		t.Fatalf("status=%d header=%q", resp.StatusCode, resp.Header.Get("X-Raidho-Scrubbed"))
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 upstream attempts, got %d", calls.Load())
	}

	// Both upstream attempts and both captures saw ONLY scrubbed bytes.
	e.mu.Lock()
	for i, b := range e.bodies {
		if strings.Contains(string(b), testAWSKey) {
			t.Fatalf("attempt %d leaked secret to upstream: %s", i, b)
		}
	}
	e.mu.Unlock()

	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	reqID := resp.Header.Get("X-Raidho-Request-Id")
	caps, err := capStore.GetByRequestID(ctx, reqID, false)
	if err != nil || len(caps) != 2 {
		t.Fatalf("failover captures = %d, %v", len(caps), err)
	}
	for i, c := range caps {
		if strings.Contains(string(c.Request), testAWSKey) || c.ScrubHits != 1 {
			t.Fatalf("capture %d leaked or missing hits: hits=%d req=%s", i, c.ScrubHits, c.Request)
		}
	}

	// ScrubStats and Overview deduplicate by request_id (1 request, 1 hit, not 2).
	st, err := e.ledger.ScrubStats(ctx, ledger.StartOfDay(t0), ledger.StartOfMonth(t0))
	if err != nil {
		t.Fatal(err)
	}
	if st.TodayRequests != 1 || st.TodayHits != 1 || len(st.ByRule) != 1 || st.ByRule[0].Hits != 1 {
		t.Fatalf("ScrubStats double-counted failover: %+v", st)
	}
	ov, err := e.ledger.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Today.ScrubbedRequests != 1 {
		t.Fatalf("Overview ScrubbedRequests = %d, want 1", ov.Today.ScrubbedRequests)
	}
}

func TestScrubNilScrubberFailsClosed(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	// Leave e.proxy.Scrub == nil intentionally.
	var upCalls atomic.Int32
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		upCalls.Add(1)
		anthropicOK(w)
	})

	for _, mode := range []string{"redact", "block"} {
		secret, _, err := e.keys.Create(ctx, "nil-"+mode, 0, nil, false, mode)
		if err != nil {
			t.Fatal(err)
		}
		resp := e.post(t, "/v1/messages", `{"model":"claude-x","messages":[{"role":"user","content":"hi"}]}`,
			"Authorization", "Bearer "+secret)
		body := read(t, resp)
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("X-Should-Retry") != "false" {
			t.Fatalf("mode %s: status=%d retry=%q body=%s", mode, resp.StatusCode, resp.Header.Get("X-Should-Retry"), body)
		}
		reqID := resp.Header.Get("X-Raidho-Request-Id")
		atts, err := e.ledger.Attempts(ctx, ledger.Filter{Since: t0.Add(-time.Hour), RequestID: reqID}, 0, 5)
		if err != nil || len(atts) != 1 || atts[0].Outcome != ledger.Rejected || atts[0].ErrorCode != codeScrubError {
			t.Fatalf("mode %s ledger = %+v, %v", mode, atts, err)
		}
	}
	if upCalls.Load() != 0 {
		t.Fatalf("upstream called %d times with nil scrubber", upCalls.Load())
	}
	var mbuf bytes.Buffer
	_ = e.reg.Write(&mbuf, nil)
	if !strings.Contains(mbuf.String(), `raidho_scrub_requests_total{action="error"} 2`) {
		t.Fatalf("missing scrub error metrics:\n%s", mbuf.String())
	}
}
