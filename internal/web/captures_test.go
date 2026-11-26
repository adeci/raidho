package web

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/adeci/raidho/internal/capture"
)

func attachCaptureStore(t *testing.T, e *env, retentionDays int, maxGB float64) *capture.Store {
	t.Helper()
	st, err := capture.Open(context.Background(), filepath.Join(t.TempDir(), "captures.db"), capture.Options{
		Log:    slog.New(slog.DiscardHandler),
		Now:    e.clock.Now,
		OnDrop: e.server.Metrics.CaptureDropped,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.server.Capture = st
	e.server.CaptureRetentionDays = retentionDays
	e.server.CaptureMaxGB = maxGB
	e.server.Proxy.Capture = st
	return st
}

func TestCaptureAuthAndUnavailable(t *testing.T) {
	e := newEnv(t)

	// Every new admin endpoint must reject unauthenticated callers with 401.
	for _, c := range []call{
		{method: "GET", path: "/api/admin/keys"},
		{method: "POST", path: "/api/admin/keys/demo/capture", body: `{"capture":true}`},
		{method: "GET", path: "/api/admin/captures"},
		{method: "GET", path: "/api/admin/captures/stats"},
		{method: "GET", path: "/api/admin/captures/export"},
		{method: "GET", path: "/api/admin/captures/1"},
		{method: "GET", path: "/api/admin/captures/req-abc"},
		{method: "POST", path: "/api/admin/captures/prune", body: `{}`},
	} {
		if w := e.do(c); w.Code != 401 {
			t.Errorf("%s %s without auth = %d, want 401", c.method, c.path, w.Code)
		}
	}

	// With Capture == nil, authenticated capture endpoints return 503.
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/admin/captures", ""},
		{"GET", "/api/admin/captures/stats", ""},
		{"GET", "/api/admin/captures/export", ""},
		{"GET", "/api/admin/captures/1", ""},
		{"POST", "/api/admin/captures/prune", `{}`},
	} {
		if w := e.admin(c.method, c.path, c.body); w.Code != 503 {
			t.Errorf("%s %s with nil Capture = %d, want 503 (%s)", c.method, c.path, w.Code, w.Body)
		}
	}
}

func TestAdminKeysCaptureAndPublicRedaction(t *testing.T) {
	e := newEnv(t)
	_ = attachCaptureStore(t, e, 90, 0)

	// Add static upstream so we can generate usage for the key.
	if w := e.admin("POST", "/api/admin/upstreams", `{"name":"local","base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"free"}`); w.Code != 201 {
		t.Fatalf("add upstream: %d %s", w.Code, w.Body)
	}

	// Create key with capture=true and one with default capture=false.
	w1 := e.admin("POST", "/api/admin/keys", `{"name":"cap-on","capture":true}`)
	if w1.Code != 201 {
		t.Fatalf("create cap-on: %d %s", w1.Code, w1.Body)
	}
	k1 := decode[CreateKeyResponse](t, w1)
	if !k1.Key.Capture {
		t.Fatalf("cap-on create response missing capture=true: %+v", k1)
	}

	w2 := e.admin("POST", "/api/admin/keys", `{"name":"cap-off"}`)
	if w2.Code != 201 {
		t.Fatalf("create cap-off: %d %s", w2.Code, w2.Body)
	}
	k2 := decode[CreateKeyResponse](t, w2)
	if k2.Key.Capture {
		t.Fatalf("cap-off create response had capture=true: %+v", k2)
	}

	// Send one request on cap-on so today/month/last_used_at are populated.
	if w := e.do(call{
		method: "POST", path: "/v1/chat/completions",
		body:   `{"model":"local/qwen3","messages":[{"role":"user","content":"hi"}]}`,
		header: map[string]string{"Authorization": "Bearer " + k1.Secret},
	}); w.Code != 200 {
		t.Fatalf("chat: %d %s", w.Code, w.Body)
	}

	// Public GET /api/keys MUST NEVER include "capture" anywhere in raw JSON.
	pub := e.do(call{method: "GET", path: "/api/keys"})
	if pub.Code != 200 {
		t.Fatalf("GET /api/keys: %d", pub.Code)
	}
	if strings.Contains(pub.Body.String(), `"capture"`) {
		t.Fatalf("public GET /api/keys leaked capture field: %s", pub.Body.String())
	}

	// Admin GET /api/admin/keys returns exact KeyInfo fields + capture.
	adm := e.admin("GET", "/api/admin/keys", "")
	if adm.Code != 200 {
		t.Fatalf("GET /api/admin/keys: %d %s", adm.Code, adm.Body)
	}
	list := decode[AdminKeysResponse](t, adm)
	if len(list.Keys) != 2 {
		t.Fatalf("admin keys len = %d", len(list.Keys))
	}
	byName := map[string]AdminKey{}
	for _, k := range list.Keys {
		byName[k.Name] = k
	}
	if !byName["cap-on"].Capture || byName["cap-on"].Today.Requests != 1 || byName["cap-on"].Month.Requests != 1 || byName["cap-on"].LastUsedAt.IsZero() {
		t.Fatalf("admin key cap-on = %+v", byName["cap-on"])
	}
	if byName["cap-off"].Capture {
		t.Fatalf("admin key cap-off = %+v", byName["cap-off"])
	}

	// Toggle capture via POST /api/admin/keys/{name}/capture.
	tog := e.admin("POST", "/api/admin/keys/cap-off/capture", `{"capture":true}`)
	if tog.Code != 200 {
		t.Fatalf("toggle capture on: %d %s", tog.Code, tog.Body)
	}
	got := decode[AdminKeyResponse](t, tog)
	if got.Key.Name != "cap-off" || !got.Key.Capture {
		t.Fatalf("toggle response = %+v", got)
	}
	togOff := e.admin("POST", "/api/admin/keys/cap-off/capture", `{"capture":false}`)
	if togOff.Code != 200 || decode[AdminKeyResponse](t, togOff).Key.Capture {
		t.Fatalf("toggle capture off: %d %s", togOff.Code, togOff.Body)
	}

	// Unknown or revoked key -> 404.
	if w := e.admin("POST", "/api/admin/keys/missing/capture", `{"capture":true}`); w.Code != 404 {
		t.Fatalf("unknown key capture = %d, want 404", w.Code)
	}
	if w := e.admin("POST", "/api/admin/keys/cap-off/revoke", `{}`); w.Code != 204 {
		t.Fatalf("revoke: %d", w.Code)
	}
	if w := e.admin("POST", "/api/admin/keys/cap-off/capture", `{"capture":true}`); w.Code != 404 {
		t.Fatalf("revoked key capture = %d, want 404", w.Code)
	}
}

func TestAdminCapturesEndpoints(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	capStore := attachCaptureStore(t, e, 30, 0)

	if w := e.admin("POST", "/api/admin/upstreams", `{"name":"local","base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"free"}`); w.Code != 201 {
		t.Fatalf("add upstream: %d %s", w.Code, w.Body)
	}
	kCap := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"alice","capture":true}`))
	kOff := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"bob"}`))

	// Old capture (60 days before e.clock.Now()) to test age pruning.
	oldTS := e.clock.Now().AddDate(0, 0, -60)
	if !capStore.Enqueue(capture.Pending{
		TS: oldTS, RequestID: "req-old", KeyID: kCap.Key.ID, KeyName: "alice",
		Route: "chat", Format: "chat", Model: "local/qwen3", Upstream: "local", Account: "local",
		StickyKey: "sess-old", Status: 200, Outcome: "completed",
		ReqBody:         []byte(`{"model":"local/qwen3","messages":[{"role":"user","content":"old"}]}`),
		RespContentType: "application/json",
		RespBody:        []byte(`{"choices":[{"finish_reason":"stop"}]}`),
	}) {
		t.Fatal("enqueue old capture failed")
	}

	// Two attempts sharing one request_id to verify GetByRequestID path.
	for i, stCode := range []int{503, 200} {
		outcome := "failed"
		if stCode == 200 {
			outcome = "completed"
		}
		if !capStore.Enqueue(capture.Pending{
			TS: e.clock.Now().Add(time.Duration(i) * time.Second), RequestID: "req-multi",
			KeyID: kCap.Key.ID, KeyName: "alice", Route: "chat", Format: "chat", Model: "local/qwen3",
			Upstream: "local", Account: "local", StickyKey: "sess-multi", Status: stCode, Outcome: outcome,
			ReqBody:         []byte(`{"model":"local/qwen3","messages":[{"role":"user","content":"<system-reminder>multi</system-reminder>"}]}`),
			RespContentType: "application/json",
			RespBody:        []byte(`{"ok":true}`),
		}) {
			t.Fatal("enqueue multi capture failed")
		}
	}

	// Live proxied request with capture-on key and one with capture-off key.
	e.clock.Add(5 * time.Second)
	chatResp := e.do(call{
		method: "POST", path: "/v1/chat/completions",
		body:   `{"model":"local/qwen3","messages":[{"role":"user","content":"<system-reminder>live</system-reminder>"}]}`,
		header: map[string]string{"Authorization": "Bearer " + kCap.Secret, "Session-Id": "sess-live"},
	})
	if chatResp.Code != 200 {
		t.Fatalf("live chat: %d %s", chatResp.Code, chatResp.Body)
	}
	liveReqID := chatResp.Header().Get("X-Raidho-Request-Id")

	if w := e.do(call{
		method: "POST", path: "/v1/chat/completions",
		body:   `{"model":"local/qwen3","messages":[{"role":"user","content":"ignored"}]}`,
		header: map[string]string{"Authorization": "Bearer " + kOff.Secret},
	}); w.Code != 200 {
		t.Fatalf("bob chat: %d", w.Code)
	}

	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Stats
	stW := e.admin("GET", "/api/admin/captures/stats", "")
	if stW.Code != 200 {
		t.Fatalf("stats: %d %s", stW.Code, stW.Body)
	}
	stats := decode[capture.Stats](t, stW)
	if stats.Captures != 4 || stats.Blobs == 0 || stats.DBBytes == 0 || stats.OldestAt.IsZero() || stats.NewestAt.IsZero() {
		t.Fatalf("stats = %+v", stats)
	}

	// 2. Paginated list & filters
	page1W := e.admin("GET", "/api/admin/captures?key=alice&limit=2", "")
	if page1W.Code != 200 {
		t.Fatalf("list page1: %d %s", page1W.Code, page1W.Body)
	}
	page1 := decode[CapturesResponse](t, page1W)
	if len(page1.Captures) != 2 || page1.NextBefore == 0 {
		t.Fatalf("page1 = %+v", page1)
	}
	page2W := e.admin("GET", "/api/admin/captures?key=alice&limit=2&before="+strconv.FormatInt(page1.NextBefore, 10), "")
	page2 := decode[CapturesResponse](t, page2W)
	if len(page2.Captures) != 2 || page2.NextBefore != 0 {
		t.Fatalf("page2 = %+v", page2)
	}

	sessW := e.admin("GET", "/api/admin/captures?session=sess-live&outcome=completed", "")
	sessList := decode[CapturesResponse](t, sessW)
	if len(sessList.Captures) != 1 || sessList.Captures[0].RequestID != liveReqID {
		t.Fatalf("session filter = %+v", sessList)
	}

	// Invalid filter params -> 400.
	if w := e.admin("GET", "/api/admin/captures?limit=0", ""); w.Code != 400 {
		t.Errorf("limit=0 = %d, want 400", w.Code)
	}
	if w := e.admin("GET", "/api/admin/captures?before=nope", ""); w.Code != 400 {
		t.Errorf("before=nope = %d, want 400", w.Code)
	}

	// 3. Get by numeric ID (with unescaped HTML + raw=1) and by request_id.
	liveID := sessList.Captures[0].ID
	byIDW := e.admin("GET", "/api/admin/captures/"+strconv.FormatInt(liveID, 10)+"?raw=1", "")
	if byIDW.Code != 200 {
		t.Fatalf("get by id: %d %s", byIDW.Code, byIDW.Body)
	}
	if !strings.Contains(byIDW.Body.String(), "<system-reminder>live</system-reminder>") {
		t.Fatalf("get by id HTML-escaped prompt: %s", byIDW.Body.String())
	}
	byID := decode[CaptureResponse](t, byIDW)
	if byID.Capture.ID != liveID || byID.Capture.RawResponse == "" {
		t.Fatalf("byID = %+v", byID)
	}
	if w := e.admin("GET", "/api/admin/captures/999999", ""); w.Code != 404 {
		t.Errorf("missing numeric id = %d, want 404", w.Code)
	}

	byReqW := e.admin("GET", "/api/admin/captures/req-multi", "")
	if byReqW.Code != 200 {
		t.Fatalf("get by request_id: %d %s", byReqW.Code, byReqW.Body)
	}
	byReq := decode[RequestCapturesResponse](t, byReqW)
	if byReq.RequestID != "req-multi" || len(byReq.Captures) != 2 || byReq.Captures[0].Status != 503 || byReq.Captures[1].Status != 200 {
		t.Fatalf("byReq = %+v", byReq)
	}
	if w := e.admin("GET", "/api/admin/captures/req-missing", ""); w.Code != 404 {
		t.Errorf("missing request_id = %d, want 404", w.Code)
	}

	// 4. Streaming NDJSON export with filters & raw=1.
	expW := e.admin("GET", "/api/admin/captures/export?session=sess-multi&raw=1", "")
	if expW.Code != 200 {
		t.Fatalf("export: %d %s", expW.Code, expW.Body)
	}
	if ct := expW.Header().Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("export content-type = %q", ct)
	}
	if cc := expW.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("export cache-control = %q", cc)
	}
	sc := bufio.NewScanner(expW.Body)
	var exported []capture.Record
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, "<system-reminder>multi</system-reminder>") {
			t.Errorf("export line escaped/missing prompt: %s", line)
		}
		var rec capture.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode export line: %v", err)
		}
		exported = append(exported, rec)
	}
	if len(exported) != 2 || exported[0].RawResponse == "" || exported[0].ID >= exported[1].ID {
		t.Fatalf("exported = %+v", exported)
	}

	// 5. Prune: empty body uses server's default CaptureRetentionDays (30d),
	// deleting only req-old (60d old).
	pruneW := e.admin("POST", "/api/admin/captures/prune", "")
	if pruneW.Code != 200 {
		t.Fatalf("prune default: %d %s", pruneW.Code, pruneW.Body)
	}
	pruneRes := decode[capture.PruneResult](t, pruneW)
	if pruneRes.CapturesDeleted != 1 {
		t.Fatalf("prune default deleted %d captures, want 1", pruneRes.CapturesDeleted)
	}

	// Invalid prune args -> 400.
	if w := e.admin("POST", "/api/admin/captures/prune", `{"older_than_days":-1}`); w.Code != 400 {
		t.Errorf("negative older_than_days = %d, want 400", w.Code)
	}
	if w := e.admin("POST", "/api/admin/captures/prune", `{"max_gb":-0.5}`); w.Code != 400 {
		t.Errorf("negative max_gb = %d, want 400", w.Code)
	}
	if w := e.admin("POST", "/api/admin/captures/prune", `{"unknown":1}`); w.Code != 400 {
		t.Errorf("unknown prune field = %d, want 400", w.Code)
	}
}

func TestAdminCapturesExportMidStreamError(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	dbPath := filepath.Join(t.TempDir(), "captures.db")
	capStore, err := capture.Open(ctx, dbPath, capture.Options{
		Log: slog.New(slog.DiscardHandler),
		Now: e.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = capStore.Close() })
	e.server.Capture = capStore

	for _, reqID := range []string{"ok-1", "bad-2"} {
		if !capStore.Enqueue(capture.Pending{
			TS: e.clock.Now(), RequestID: reqID, KeyID: 1, KeyName: "alice",
			Route: "chat", Format: "chat", Model: "local/qwen3", Upstream: "local", Account: "local",
			Status: 200, Outcome: "completed",
			ReqBody:         []byte(`{"model":"local/qwen3","messages":[{"role":"user","content":"hi"}]}`),
			RespContentType: "application/json",
			RespBody:        []byte(`{"ok":true}`),
		}) {
			t.Fatalf("enqueue %s failed", reqID)
		}
	}
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// Corrupt the second capture's codec so hydrateRecord fails mid-export after
	// capture #1 has already streamed out with HTTP 200.
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	if _, err := rawDB.ExecContext(ctx, `UPDATE captures SET resp_codec = 99 WHERE request_id = 'bad-2'`); err != nil {
		t.Fatal(err)
	}

	w := e.admin("GET", "/api/admin/captures/export", "")
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var lines []string
	sc := bufio.NewScanner(w.Body)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2 (1 record + 1 error sentinel): %q", len(lines), lines)
	}
	var rec capture.Record
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil || rec.RequestID != "ok-1" {
		t.Fatalf("line 0 = %q (%v)", lines[0], err)
	}
	var errLine map[string]string
	if err := json.Unmarshal([]byte(lines[1]), &errLine); err != nil || errLine["error"] != "export failed" {
		t.Fatalf("line 1 = %q, want {\"error\":\"export failed\"}", lines[1])
	}
}
