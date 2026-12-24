package capture

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func openTestStore(t *testing.T, opts Options) (*Store, string) {
	t.Helper()
	if opts.Log == nil {
		opts.Log = quietLogger()
	}
	path := filepath.Join(t.TempDir(), "captures.db")
	st, err := Open(context.Background(), path, opts)
	if err != nil {
		t.Fatalf("Open(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

func TestOpenPermissionsAndPragmas(t *testing.T) {
	ctx := context.Background()
	st, path := openTestStore(t, Options{})

	// Enqueue one capture and flush so WAL/SHM files are created.
	ok := st.Enqueue(Pending{
		TS:              time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC),
		RequestID:       "req-perm",
		KeyID:           1,
		KeyName:         "laptop",
		Route:           "messages",
		Format:          "messages",
		Model:           "claude-opus-5-5",
		Upstream:        "claude",
		Account:         "acct-1",
		Status:          200,
		Outcome:         "completed",
		ReqBody:         []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`),
		RespContentType: "application/json",
		RespBody:        []byte(`{"id":"msg_1","type":"message","content":[{"type":"text","text":"hello"}]}`),
	})
	if !ok {
		t.Fatal("Enqueue returned false")
	}
	if err := st.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	for _, suffix := range []string{"", "-wal", "-shm"} {
		fi, err := os.Stat(path + suffix)
		if err != nil {
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("stat %s: %v", path+suffix, err)
		}
		if got := fi.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", path+suffix, got)
		}
	}

	var userVersion, autoVacuum, foreignKeys, walAutocheckpoint int
	var journalMode string
	if err := st.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVersion); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint").Scan(&walAutocheckpoint); err != nil {
		t.Fatal(err)
	}
	if userVersion != len(migrations) {
		t.Fatalf("user_version = %d, want %d", userVersion, len(migrations))
	}
	if autoVacuum != 2 {
		t.Fatalf("auto_vacuum = %d, want 2 (INCREMENTAL)", autoVacuum)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
	if strings.ToLower(journalMode) != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}
	if walAutocheckpoint != 4000 {
		t.Fatalf("wal_autocheckpoint = %d, want 4000", walAutocheckpoint)
	}

	// Ensure FK child lookups use idx_captures_env.
	var planDetail string
	rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT 1 FROM captures WHERE req_envelope_hash = X'00'")
	if err != nil {
		t.Fatalf("explain query plan: %v", err)
	}
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		planDetail += detail + "\n"
	}
	rows.Close()
	if !strings.Contains(planDetail, "idx_captures_env") {
		t.Fatalf("expected idx_captures_env in query plan, got:\n%s", planDetail)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close before reopen: %v", err)
	}
	st2, err := Open(ctx, path, Options{Log: quietLogger()})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	if !st2.Enqueue(Pending{
		RequestID: "req-reopen",
		Format:    "messages",
		Status:    200,
		Outcome:   "completed",
		ReqBody:   []byte(`{"model":"m","messages":[{"role":"user","content":"reopened"}]}`),
		RespBody:  []byte(`{"id":"m2"}`),
	}) {
		t.Fatal("reopened Enqueue failed")
	}
	if err := st2.Flush(ctx); err != nil {
		t.Fatalf("reopened Flush: %v", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		fi, err := os.Stat(path + suffix)
		if err != nil {
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("stat after reopen %s: %v", path+suffix, err)
		}
		if got := fi.Mode().Perm(); got != 0o600 {
			t.Fatalf("after reopen %s mode = %04o, want 0600", path+suffix, got)
		}
	}
}

func TestMultiTurnDedupAndRetrySharing(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, Options{})

	stableSys := map[string]any{
		"type":          "text",
		"text":          "<system-reminder>" + strings.Repeat("You are Claude Code. ", 40) + "</system-reminder>",
		"cache_control": map[string]any{"type": "ephemeral"},
	}
	toolBash := map[string]any{
		"name":         "Bash",
		"description":  strings.Repeat("Run shell commands safely. ", 30),
		"input_schema": map[string]any{"type": "object"},
	}
	toolRead := map[string]any{
		"name":         "Read",
		"description":  strings.Repeat("Read files from disk. ", 30),
		"input_schema": map[string]any{"type": "object"},
	}
	imgData := strings.Repeat("iVBORw0KGgoAAAANSUhEUg==", 25)
	msg0 := map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text", "text": "Inspect screenshot"},
			map[string]any{
				"type":        "tool_result",
				"tool_use_id": "toolu_1",
				"content": []any{
					map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": "image/png",
							"data":       imgData,
						},
					},
				},
			},
		},
	}
	msg1 := map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Looks good."}}}
	msg2 := map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Now fix it."}}}

	turn1Body, err := marshalNoEscape(map[string]any{
		"model": "claude-opus-5-5",
		"system": []any{
			map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.325; cch=turn1;"},
			stableSys,
		},
		"tools":    []any{toolBash, toolRead},
		"messages": []any{msg0},
		"stream":   true,
	})
	if err != nil {
		t.Fatal(err)
	}

	turn2Body, err := marshalNoEscape(map[string]any{
		"model": "claude-opus-5-5",
		"system": []any{
			map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.325; cch=turn2;"},
			stableSys,
		},
		"tools":    []any{toolBash, toolRead},
		"messages": []any{msg0, msg1, msg2},
		"stream":   true,
	})
	if err != nil {
		t.Fatal(err)
	}

	sseResp := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":100,"output_tokens":1}}}`,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Done <ok>"}}`,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12}}`,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	baseTS := time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)

	st.Enqueue(Pending{
		TS: baseTS, RequestID: "req-turn1", KeyID: 1, KeyName: "laptop",
		Route: "messages", Format: "messages", Model: "claude-opus-5-5",
		Upstream: "claude", Account: "acct-a", StickyKey: "sess-1", Stream: true,
		Status: 429, Outcome: "failed", ErrorCode: "rate_limit_error", DurationMS: 120,
		ReqHeaders: http.Header{
			"Authorization":             []string{"Bearer super-secret"},
			"X-Api-Key":                 []string{"sk-secret"},
			"Anthropic-Organization-Id": []string{"org-secret"},
			"Anthropic-Beta":            []string{"interleaved-thinking-2025-05-14"},
		},
		ReqBody: turn1Body,
		RespHeaders: http.Header{
			"Set-Cookie":   []string{"sid=secret"},
			"Content-Type": []string{"application/json"},
		},
		RespContentType: "application/json",
		RespBody:        []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"try again"}}`),
	})

	// Exact retry hits bodyCache.
	st.Enqueue(Pending{
		TS: baseTS.Add(time.Second), RequestID: "req-turn1", KeyID: 1, KeyName: "laptop",
		Route: "messages", Format: "messages", Model: "claude-opus-5-5",
		Upstream: "claude", Account: "acct-b", StickyKey: "sess-1", Stream: true,
		Status: 200, Outcome: "completed", TTFTMS: 80, DurationMS: 450,
		InTok: 100, OutTok: 12, CostMicros: 500,
		ReqBody:         turn1Body,
		RespContentType: "text/event-stream",
		RespBody:        []byte(sseResp),
	})

	// Turn 2 shares system[1], tools, msg0, and attachment.
	st.Enqueue(Pending{
		TS: baseTS.Add(2 * time.Second), RequestID: "req-turn2", KeyID: 1, KeyName: "laptop",
		Route: "messages", Format: "messages", Model: "claude-opus-5-5",
		Upstream: "claude", Account: "acct-b", StickyKey: "sess-1", Stream: true,
		Status: 200, Outcome: "completed", TTFTMS: 75, DurationMS: 400,
		InTok: 150, OutTok: 15, CostMicros: 700,
		ReqBody:         turn2Body,
		RespContentType: "text/event-stream",
		RespBody:        []byte(sseResp),
	})

	if err := st.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	kindCounts := map[string]int{}
	rows, err := st.db.QueryContext(ctx, `SELECT kind, COUNT(*) FROM blobs GROUP BY kind`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		var c int
		if err := rows.Scan(&k, &c); err != nil {
			t.Fatal(err)
		}
		kindCounts[k] = c
	}
	rows.Close()

	wantCounts := map[string]int{
		blobKindSystem:     3, // 2 billing headers + 1 shared stableSys
		blobKindTool:       2, // shared toolBash, toolRead
		blobKindMessage:    3, // shared msg0 + msg1, msg2
		blobKindAttachment: 1, // shared across all 3 captures
		blobKindEnvelope:   2, // turn1 retry reuses envelope + turn2
	}
	if !reflect.DeepEqual(kindCounts, wantCounts) {
		t.Fatalf("dedup blob counts mismatch:\ngot:  %#v\nwant: %#v", kindCounts, wantCounts)
	}

	attempts, err := st.GetByRequestID(ctx, "req-turn1", true)
	if err != nil {
		t.Fatalf("GetByRequestID: %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("len(attempts) = %d, want 2", len(attempts))
	}
	if attempts[0].Status != 429 || attempts[1].Status != 200 {
		t.Fatalf("statuses = [%d, %d], want [429, 200]", attempts[0].Status, attempts[1].Status)
	}
	if attempts[0].ReqHeaders.Get("Authorization") != "" || attempts[0].ReqHeaders.Get("X-Api-Key") != "" || attempts[0].ReqHeaders.Get("Anthropic-Organization-Id") != "" {
		t.Fatalf("req headers leaked secrets: %#v", attempts[0].ReqHeaders)
	}
	if attempts[0].RespHeaders.Get("Set-Cookie") != "" {
		t.Fatalf("resp headers leaked Set-Cookie: %#v", attempts[0].RespHeaders)
	}
	if attempts[0].ReqHeaders.Get("Anthropic-Beta") != "interleaved-thinking-2025-05-14" {
		t.Fatalf("Anthropic-Beta missing: %#v", attempts[0].ReqHeaders)
	}
	if !reflect.DeepEqual(decodeCanonical(t, attempts[1].Request), decodeCanonical(t, turn1Body)) {
		t.Fatal("rehydrated attempt 2 request mismatch")
	}
	respObj := decodeCanonical(t, attempts[1].Response).(map[string]any)
	if respObj["content"].([]any)[0].(map[string]any)["text"] != "Done <ok>" {
		t.Fatalf("assembled response mismatch: %#v", respObj)
	}
	if attempts[1].RawResponse != sseResp {
		t.Fatal("includeRaw=true did not return exact raw SSE response")
	}

	recNoRaw, err := st.Get(ctx, attempts[1].ID, false)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if recNoRaw.RawResponse != "" {
		t.Fatal("includeRaw=false returned non-empty RawResponse")
	}
	if _, err := st.Get(ctx, 999999, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get unknown ID err = %v, want ErrNotFound", err)
	}

	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if stats.Captures != 3 || stats.Blobs != 11 || stats.Dropped != 0 || stats.RawBytes <= 0 || stats.StoredBytes <= 0 || stats.DBBytes <= 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if !stats.OldestAt.Equal(baseTS) || !stats.NewestAt.Equal(baseTS.Add(2*time.Second)) {
		t.Fatalf("timestamps mismatch: oldest=%v newest=%v", stats.OldestAt, stats.NewestAt)
	}
	statsJSON, err := json.Marshal(stats)
	if err != nil {
		t.Fatal(err)
	}
	var statsMap map[string]any
	if err := json.Unmarshal(statsJSON, &statsMap); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"captures", "blobs", "raw_bytes", "stored_bytes", "db_bytes", "oldest_at", "newest_at", "dropped"} {
		if _, exists := statsMap[key]; !exists {
			t.Fatalf("Stats JSON missing key %q: %s", key, string(statsJSON))
		}
	}
}

func TestEmptyStatsOmitsTimestamps(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, Options{})
	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	b, err := json.Marshal(stats)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, exists := m["oldest_at"]; exists {
		t.Fatalf("expected oldest_at omitted on empty DB, got %s", string(b))
	}
	if _, exists := m["newest_at"]; exists {
		t.Fatalf("expected newest_at omitted on empty DB, got %s", string(b))
	}
}

func TestQueueSaturationAndLateEnqueueAfterClose(t *testing.T) {
	var onDropCalls atomic.Int64
	st, _ := openTestStore(t, Options{
		MaxQueueBytes: 4096,
		OnDrop: func() {
			onDropCalls.Add(1)
		},
	})

	oversized := Pending{
		RequestID: "req-too-big",
		ReqBody:   []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("x", 5000) + `"}]}`),
	}
	if st.Enqueue(oversized) {
		t.Fatal("expected Enqueue to drop item exceeding MaxQueueBytes")
	}
	overCapBuf := make([]byte, 16, 8192)
	copy(overCapBuf, `{"model":"m"}`)
	if st.Enqueue(Pending{RequestID: "req-overcap", ReqBody: overCapBuf}) {
		t.Fatal("expected Enqueue to count slice cap against MaxQueueBytes")
	}
	if st.Dropped() != 2 || onDropCalls.Load() != 2 {
		t.Fatalf("dropped=%d onDrop=%d, want 2/2", st.Dropped(), onDropCalls.Load())
	}

	small := Pending{
		RequestID: "req-fits",
		KeyName:   "laptop",
		Format:    "messages",
		Model:     "claude-opus-5-5",
		Status:    200,
		Outcome:   "completed",
		ReqBody:   []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"ok"}]}`),
		RespBody:  []byte(`{"id":"m1"}`),
	}
	if !st.Enqueue(small) {
		t.Fatal("expected small item to enqueue")
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if st.Enqueue(small) {
		t.Fatal("expected Enqueue after Close to return false")
	}
	if st.Dropped() != 3 || onDropCalls.Load() != 3 {
		t.Fatalf("after late enqueue: dropped=%d onDrop=%d, want 3/3", st.Dropped(), onDropCalls.Load())
	}

	if _, err := st.Prune(context.Background(), time.Now(), 0); !errors.Is(err, ErrClosed) {
		t.Fatalf("Prune after Close err = %v, want ErrClosed", err)
	}
}

func TestKeysetExportAndListFilters(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, Options{})

	const total = 235 // > 2 export batches of 100
	base := time.Date(2026, 11, 26, 3, 0, 0, 0, time.UTC)
	for i := range total {
		keyName := "laptop"
		if i%2 == 1 {
			keyName = "bot"
		}
		st.Enqueue(Pending{
			TS:              base.Add(time.Duration(i) * time.Second),
			RequestID:       fmt.Sprintf("req-%03d", i),
			KeyID:           int64(i%2 + 1),
			KeyName:         keyName,
			Route:           "chat",
			Format:          "chat",
			Model:           "gpt-5.4",
			Upstream:        "openai",
			Account:         "a1",
			Status:          200,
			Outcome:         "completed",
			ReqBody:         []byte(fmt.Sprintf(`{"model":"gpt-5.4","messages":[{"role":"user","content":"msg-%d"}]}`, i)),
			RespContentType: "application/json",
			RespBody:        []byte(fmt.Sprintf(`{"id":"cmpl-%d"}`, i)),
		})
	}
	if err := st.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	var exportedIDs []int64
	err := st.Export(ctx, Filter{}, false, func(r Record) error {
		exportedIDs = append(exportedIDs, r.ID)
		return nil
	})
	if err != nil {
		t.Fatalf("Export all: %v", err)
	}
	if len(exportedIDs) != total {
		t.Fatalf("exported %d rows, want %d", len(exportedIDs), total)
	}
	for i := 1; i < len(exportedIDs); i++ {
		if exportedIDs[i] <= exportedIDs[i-1] {
			t.Fatalf("Export IDs not strictly ascending at %d: %d <= %d", i, exportedIDs[i], exportedIDs[i-1])
		}
	}

	var filtered []Record
	err = st.Export(ctx, Filter{Key: "laptop", AfterID: exportedIDs[10], Limit: 25}, false, func(r Record) error {
		filtered = append(filtered, r)
		return nil
	})
	if err != nil {
		t.Fatalf("Export filtered: %v", err)
	}
	if len(filtered) != 25 {
		t.Fatalf("filtered export len = %d, want 25", len(filtered))
	}
	for _, r := range filtered {
		if r.KeyName != "laptop" || r.ID <= exportedIDs[10] {
			t.Fatalf("unexpected filtered row: id=%d key=%s", r.ID, r.KeyName)
		}
	}

	stopErr := errors.New("stop early")
	seen := 0
	err = st.Export(ctx, Filter{}, false, func(Record) error {
		seen++
		if seen == 5 {
			return stopErr
		}
		return nil
	})
	if !errors.Is(err, stopErr) || seen != 5 {
		t.Fatalf("early stop: err=%v seen=%d", err, seen)
	}

	page1, err := st.List(ctx, Filter{Key: "bot", Limit: 20})
	if err != nil {
		t.Fatalf("List page1: %v", err)
	}
	if len(page1) != 20 {
		t.Fatalf("page1 len = %d, want 20", len(page1))
	}
	page2, err := st.List(ctx, Filter{Key: "bot", BeforeID: page1[len(page1)-1].ID, Limit: 20})
	if err != nil {
		t.Fatalf("List page2: %v", err)
	}
	if len(page2) != 20 || page2[0].ID >= page1[len(page1)-1].ID {
		t.Fatalf("BeforeID pagination broken: page1.last=%d page2.first=%d", page1[len(page1)-1].ID, page2[0].ID)
	}
}

func TestPruneAgeSizeOrphanGCAndCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, Options{})

	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	sharedSys := `{"type":"text","text":"` + strings.Repeat("shared system prompt ", 20) + `"}`
	oldBody := []byte(`{"model":"m","system":[` + sharedSys + `],"messages":[{"role":"user","content":"old-only-msg"}]}`)
	newBody := []byte(`{"model":"m","system":[` + sharedSys + `],"messages":[{"role":"user","content":"new-only-msg"}]}`)

	st.Enqueue(Pending{TS: base, RequestID: "old-1", Format: "messages", Status: 200, Outcome: "completed", ReqBody: oldBody, RespBody: []byte(`{"id":"1"}`)})
	st.Enqueue(Pending{TS: base.Add(30 * 24 * time.Hour), RequestID: "new-1", Format: "messages", Status: 200, Outcome: "completed", ReqBody: newBody, RespBody: []byte(`{"id":"2"}`)})
	if err := st.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	res, err := st.Prune(ctx, base.Add(10*24*time.Hour), 0)
	if err != nil {
		t.Fatalf("Prune age: %v", err)
	}
	if res.CapturesDeleted != 1 {
		t.Fatalf("CapturesDeleted = %d, want 1", res.CapturesDeleted)
	}
	if res.BlobsDeleted != 2 { // old envelope + old-only-msg
		t.Fatalf("BlobsDeleted = %d, want 2", res.BlobsDeleted)
	}

	recs, err := st.GetByRequestID(ctx, "new-1", false)
	if err != nil || len(recs) != 1 {
		t.Fatalf("new-1 lookup after prune: len=%d err=%v", len(recs), err)
	}
	if !reflect.DeepEqual(decodeCanonical(t, recs[0].Request), decodeCanonical(t, newBody)) {
		t.Fatal("new-1 rehydration corrupted after pruning old-1")
	}

	// Re-inserting oldBody after Prune must succeed (bodyCache invalidated).
	st.Enqueue(Pending{TS: base.Add(31 * 24 * time.Hour), RequestID: "old-replayed", Format: "messages", Status: 200, Outcome: "completed", ReqBody: oldBody, RespBody: []byte(`{"id":"3"}`)})
	if err := st.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	replayed, err := st.GetByRequestID(ctx, "old-replayed", false)
	if err != nil || len(replayed) != 1 {
		t.Fatalf("replayed capture missing after prune: len=%d err=%v", len(replayed), err)
	}

	// Size-based prune with incompressible blobs so DB size grows.
	for i := range 30 {
		rnd := make([]byte, 16*1024)
		if _, err := rand.Read(rnd); err != nil {
			t.Fatal(err)
		}
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + hex.EncodeToString(rnd) + `"}]}`)
		st.Enqueue(Pending{
			TS:        base.Add(time.Duration(40+i) * 24 * time.Hour),
			RequestID: fmt.Sprintf("big-%02d", i),
			Format:    "messages",
			Status:    200,
			Outcome:   "completed",
			ReqBody:   body,
			RespBody:  []byte(`{"id":"big"}`),
		})
	}
	if err := st.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	beforeStats, err := st.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	targetMax := beforeStats.DBBytes / 2
	if targetMax < 64*1024 {
		targetMax = 64 * 1024
	}
	sizeRes, err := st.Prune(ctx, time.Time{}, targetMax)
	if err != nil {
		t.Fatalf("Prune maxBytes: %v", err)
	}
	if sizeRes.CapturesDeleted == 0 || sizeRes.BlobsDeleted == 0 {
		t.Fatalf("expected size prune to delete captures & blobs, got %+v", sizeRes)
	}
	if sizeRes.BytesAfter > targetMax {
		t.Fatalf("BytesAfter (%d) > targetMax (%d)", sizeRes.BytesAfter, targetMax)
	}
}

func TestConcurrentInsertPruneAndReadRace(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, Options{MaxQueueBytes: 32 << 20})

	sharedPrompt := strings.Repeat("shared prompt block ", 30)
	base := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	for p := range 4 {
		wg.Add(1)
		go func(producer int) {
			defer wg.Done()
			for i := range 40 {
				body := []byte(fmt.Sprintf(
					`{"model":"claude-opus-5-5","system":[{"type":"text","text":%q}],"messages":[{"role":"user","content":"p%d-m%d"}]}`,
					sharedPrompt, producer, i%10,
				))
				st.Enqueue(Pending{
					TS:              base.Add(time.Duration(i) * time.Second),
					RequestID:       fmt.Sprintf("req-p%d-%d", producer, i),
					KeyID:           1,
					KeyName:         "laptop",
					Route:           "messages",
					Format:          "messages",
					Model:           "claude-opus-5-5",
					Upstream:        "claude",
					Account:         "acct-1",
					Status:          200,
					Outcome:         "completed",
					ReqHeaders:      http.Header{"Authorization": []string{"Bearer secret"}, "User-Agent": []string{"test"}},
					ReqBody:         body,
					RespContentType: "application/json",
					RespBody:        []byte(`{"id":"msg_ok","type":"message","content":[{"type":"text","text":"ok"}]}`),
				})
			}
		}(p)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 8 {
			cutoff := base.Add(time.Duration(i*3) * time.Second)
			if _, err := st.Prune(ctx, cutoff, 0); err != nil {
				t.Errorf("concurrent Prune: %v", err)
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 12 {
			sums, err := st.List(ctx, Filter{Limit: 10})
			if err != nil {
				t.Errorf("concurrent List: %v", err)
				return
			}
			if len(sums) > 0 {
				_, err := st.Get(ctx, sums[0].ID, false)
				if err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("concurrent Get: %v", err)
					return
				}
			}
			if _, err := st.Stats(ctx); err != nil {
				t.Errorf("concurrent Stats: %v", err)
				return
			}
			if err := st.Export(ctx, Filter{Limit: 15}, false, func(Record) error { return nil }); err != nil {
				t.Errorf("concurrent Export: %v", err)
				return
			}
		}
	}()

	wg.Wait()
	if err := st.Flush(ctx); err != nil {
		t.Fatalf("final Flush: %v", err)
	}

	if err := st.Export(ctx, Filter{}, true, func(r Record) error {
		if len(r.Request) == 0 || !json.Valid(r.Request) {
			return fmt.Errorf("capture %d invalid request JSON", r.ID)
		}
		if len(r.Response) == 0 || !json.Valid(r.Response) {
			return fmt.Errorf("capture %d invalid response JSON", r.ID)
		}
		return nil
	}); err != nil {
		t.Fatalf("post-stress Export integrity check failed: %v", err)
	}

	rows, err := st.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("PRAGMA foreign_key_check reported foreign key violation")
	}
}

func TestExportByteCappedBatchesAndStatsCache(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	st, _ := openTestStore(t, Options{
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	})

	s0, err := st.Stats(ctx)
	if err != nil || s0.Captures != 0 {
		t.Fatalf("initial Stats = %+v, %v", s0, err)
	}

	// Capture 3 (10 KiB) exceeds the 6 KiB batch cap below.
	for i := range 7 {
		size := 4096
		if i == 3 {
			size = 10240
		}
		body := []byte(`{"model":"m","messages":[{"role":"user","content":"` + fmt.Sprintf("%02d-", i) + strings.Repeat("z", size) + `"}]}`)
		if !st.Enqueue(Pending{
			TS:              now.Add(time.Duration(i) * time.Second),
			RequestID:       fmt.Sprintf("req-cap-%d", i),
			Format:          "messages",
			Status:          200,
			Outcome:         "completed",
			ReqBody:         body,
			RespContentType: "application/json",
			RespBody:        []byte(`{"id":"ok"}`),
		}) {
			t.Fatalf("Enqueue %d failed", i)
		}
	}
	if err := st.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	sCached, err := st.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nowMu.Lock()
	now = now.Add(statsCacheTTL + time.Second)
	nowMu.Unlock()
	sFresh, err := st.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sCached.Captures != sFresh.Captures || sCached.Blobs != sFresh.Blobs ||
		sCached.RawBytes != sFresh.RawBytes || sCached.StoredBytes != sFresh.StoredBytes ||
		!sCached.OldestAt.Equal(sFresh.OldestAt) || !sCached.NewestAt.Equal(sFresh.NewestAt) {
		t.Fatalf("cached stats drifted from fresh scan:\ncached: %+v\nfresh:  %+v", sCached, sFresh)
	}

	origCap := exportMaxBatchBytes
	exportMaxBatchBytes = 6 * 1024
	t.Cleanup(func() { exportMaxBatchBytes = origCap })

	var got []string
	if err := st.Export(ctx, Filter{}, false, func(r Record) error {
		got = append(got, r.RequestID)
		return nil
	}); err != nil {
		t.Fatalf("byte-capped Export: %v", err)
	}
	if len(got) != 7 {
		t.Fatalf("byte-capped Export emitted %d rows (%v), want 7", len(got), got)
	}
	for i := range 7 {
		wantID := fmt.Sprintf("req-cap-%d", i)
		if got[i] != wantID {
			t.Fatalf("row %d = %q, want %q", i, got[i], wantID)
		}
	}
}

func TestScrubMetadataAndV2Migration(t *testing.T) {
	ctx := context.Background()
	all := migrations
	defer func() { migrations = all }()
	migrations = all[:1]
	path := filepath.Join(t.TempDir(), "captures.db")
	st1, err := Open(ctx, path, Options{Log: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	// Seed a v1 row directly before running migration v2.
	envHash := make([]byte, 32)
	envHash[0] = 1
	envData := []byte(`{"model":"m","messages":[{"role":"user","content":"clean"}]}`)
	if _, err := st1.db.ExecContext(ctx, `
		INSERT INTO blobs (hash, codec, kind, media_type, raw_bytes, stored_bytes, data, first_seen_ms)
		VALUES (?, 0, 'envelope', '', ?, ?, ?, 1000)`, envHash, len(envData), len(envData), envData); err != nil {
		t.Fatal(err)
	}
	if _, err := st1.db.ExecContext(ctx, `
		INSERT INTO captures (
			ts, request_id, key_id, key_name, route, format, model, upstream, account, sticky_key,
			stream, status, outcome, error_code, ttft_ms, duration_ms,
			in_tok, cache_read_tok, cache_write_tok, out_tok, reasoning_tok, cost_micros,
			req_headers, req_headers_codec, req_envelope_hash, req_raw_bytes,
			resp_headers, resp_headers_codec, resp_content_type, resp_body, resp_codec, resp_raw_bytes, resp_truncated
		) VALUES (
			?, 'legacy-cap', 1, 'k', 'messages', 'messages', 'm', 'u', 'a', '',
			0, 200, 'completed', '', 0, 10,
			0, 0, 0, 0, 0, 0,
			X'7b7d', 0, ?, ?,
			X'7b7d', 0, 'application/json', X'7b7d', 0, 2, 0
		)`, time.Date(2026, 11, 26, 5, 0, 0, 0, time.UTC).UnixMilli(), envHash, len(envData)); err != nil {
		t.Fatal(err)
	}
	if err := st1.Close(); err != nil {
		t.Fatal(err)
	}

	migrations = all
	st, err := Open(ctx, path, Options{Log: quietLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	rules := map[string]int{"github_pat": 2, "aws_access_key": 1}
	if !st.Enqueue(Pending{
		TS: time.Date(2026, 11, 26, 5, 1, 0, 0, time.UTC), RequestID: "scrub-cap",
		Format: "messages", Status: 200, Outcome: "completed",
		ReqBody:    []byte(`{"model":"m","messages":[{"role":"user","content":"[REDACTED:github_pat:01020304]"}]}`),
		RespBody:   []byte(`{"id":"2"}`),
		ScrubHits:  3,
		ScrubRules: rules,
	}) {
		t.Fatal("v2 Enqueue failed")
	}
	// Mutating caller's map after Enqueue must not race or affect persisted data.
	rules["github_pat"] = 999
	if err := st.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	sums, err := st.List(ctx, Filter{})
	if err != nil || len(sums) != 2 {
		t.Fatalf("List = %+v, %v", sums, err)
	}
	if sums[0].RequestID != "scrub-cap" || sums[0].ScrubHits != 3 || !reflect.DeepEqual(sums[0].ScrubRules, map[string]int{"github_pat": 2, "aws_access_key": 1}) {
		t.Fatalf("scrubbed summary = %+v", sums[0])
	}
	if sums[1].RequestID != "legacy-cap" || sums[1].ScrubHits != 0 || sums[1].ScrubRules != nil {
		t.Fatalf("legacy summary = %+v", sums[1])
	}
	rawLegacy, _ := json.Marshal(sums[1])
	if strings.Contains(string(rawLegacy), "scrub_hits") || strings.Contains(string(rawLegacy), "scrub_rules") {
		t.Fatalf("clean summary should omit scrub fields: %s", rawLegacy)
	}

	rec, err := st.Get(ctx, sums[0].ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if rec.ScrubHits != 3 || !reflect.DeepEqual(rec.ScrubRules, map[string]int{"github_pat": 2, "aws_access_key": 1}) {
		t.Fatalf("scrubbed record = %+v", rec.Summary)
	}
}

func TestKnownBlobsSelfHealOnExternalDelete(t *testing.T) {
	ctx := context.Background()
	st, _ := openTestStore(t, Options{})

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	sys := `{"type":"text","text":"stable system prompt for self-heal test"}`
	turn1 := []byte(`{"model":"claude-opus-5-5","system":[` + sys + `],"messages":[{"role":"user","content":"turn-1"}]}`)
	turn2 := []byte(`{"model":"claude-opus-5-5","system":[` + sys + `],"messages":[{"role":"user","content":"turn-1"},{"role":"assistant","content":"reply-1"}]}`)
	turn3 := []byte(`{"model":"claude-opus-5-5","system":[` + sys + `],"messages":[{"role":"user","content":"turn-1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"turn-3"}]}`)

	enqueue := func(id string, ts time.Time, body []byte) {
		t.Helper()
		if !st.Enqueue(Pending{
			TS: ts, RequestID: id, Format: "messages", Status: 200, Outcome: "completed",
			ReqBody: body, RespContentType: "application/json", RespBody: []byte(`{"id":"ok"}`),
		}) {
			t.Fatalf("Enqueue %s failed", id)
		}
		if err := st.Flush(ctx); err != nil {
			t.Fatalf("Flush %s: %v", id, err)
		}
	}

	// Populate knownBlobs via turn1 and turn2.
	enqueue("req-t1", base, turn1)
	enqueue("req-t2", base.Add(time.Second), turn2)

	// Simulate an external deletion that bypasses Store.Prune, leaving knownBlobs
	// and bodyCache stale.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM captures; DELETE FROM blobs;`); err != nil {
		t.Fatalf("external wipe: %v", err)
	}

	// Turn 3 misses bodyCache but hits stale knownBlobs for sys/turn-1/reply-1.
	// writeCapture must self-heal on CONSTRAINT_FOREIGNKEY and commit cleanly.
	enqueue("req-t3", base.Add(2*time.Second), turn3)
	recs, err := st.GetByRequestID(ctx, "req-t3", false)
	if err != nil || len(recs) != 1 {
		t.Fatalf("GetByRequestID(req-t3) = %d, %v", len(recs), err)
	}
	if !reflect.DeepEqual(decodeCanonical(t, recs[0].Request), decodeCanonical(t, turn3)) {
		t.Fatal("req-t3 rehydration mismatch after knownBlobs self-heal")
	}

	// External wipe again, then replay exact turn3 (hits stale bodyCache -> falls
	// through -> self-heals).
	if _, err := st.db.ExecContext(ctx, `DELETE FROM captures; DELETE FROM blobs;`); err != nil {
		t.Fatalf("second external wipe: %v", err)
	}
	enqueue("req-t3-replay", base.Add(3*time.Second), turn3)
	replayed, err := st.GetByRequestID(ctx, "req-t3-replay", false)
	if err != nil || len(replayed) != 1 {
		t.Fatalf("GetByRequestID(req-t3-replay) = %d, %v", len(replayed), err)
	}
	if !reflect.DeepEqual(decodeCanonical(t, replayed[0].Request), decodeCanonical(t, turn3)) {
		t.Fatal("req-t3-replay rehydration mismatch after bodyCache self-heal")
	}

	rows, err := st.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("PRAGMA foreign_key_check reported foreign key violation")
	}
}
