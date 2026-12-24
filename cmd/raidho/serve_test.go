package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/capture"
	"github.com/adeci/raidho/internal/catalog"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/live"
	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/upstream/static"
	"github.com/adeci/raidho/internal/upstream/upstreamtest"
	"github.com/adeci/raidho/internal/usage"
)

func TestParseConfigSecrets(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "pw.txt")
	tokFile := filepath.Join(dir, "tok.txt")
	emptyFile := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(pwFile, []byte("  $argon2id$file-pw \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokFile, []byte("file-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyFile, []byte("  \n\t "), 0o600); err != nil {
		t.Fatal(err)
	}
	credDir := filepath.Join(dir, "creds")
	if err := os.Mkdir(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "admin_password_hash"), []byte("$argon2id$cred-pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "admin_token_hash"), []byte("cred-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	getenv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	t.Run("direct env wins over file and credentials dir", func(t *testing.T) {
		cfg, err := parseConfigEnv(nil, getenv(map[string]string{
			"RAIDHO_ADMIN_PASSWORD_HASH":      "$argon2id$env-pw",
			"RAIDHO_ADMIN_PASSWORD_HASH_FILE": pwFile,
			"RAIDHO_ADMIN_TOKEN_HASH":         "env-tok",
			"RAIDHO_ADMIN_TOKEN_HASH_FILE":    tokFile,
			"CREDENTIALS_DIRECTORY":           credDir,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.adminPasswordHash != "$argon2id$env-pw" || cfg.adminTokenHash != "env-tok" {
			t.Fatalf("got pw=%q tok=%q", cfg.adminPasswordHash, cfg.adminTokenHash)
		}
	})

	t.Run("*_FILE wins over CREDENTIALS_DIRECTORY", func(t *testing.T) {
		cfg, err := parseConfigEnv(nil, getenv(map[string]string{
			"RAIDHO_ADMIN_PASSWORD_HASH_FILE": pwFile,
			"RAIDHO_ADMIN_TOKEN_HASH_FILE":    tokFile,
			"CREDENTIALS_DIRECTORY":           credDir,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.adminPasswordHash != "$argon2id$file-pw" || cfg.adminTokenHash != "file-tok" {
			t.Fatalf("got pw=%q tok=%q", cfg.adminPasswordHash, cfg.adminTokenHash)
		}
	})

	t.Run("CREDENTIALS_DIRECTORY fallback", func(t *testing.T) {
		cfg, err := parseConfigEnv(nil, getenv(map[string]string{
			"CREDENTIALS_DIRECTORY": credDir,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.adminPasswordHash != "$argon2id$cred-pw" || cfg.adminTokenHash != "cred-tok" {
			t.Fatalf("got pw=%q tok=%q", cfg.adminPasswordHash, cfg.adminTokenHash)
		}
	})

	t.Run("partial CREDENTIALS_DIRECTORY allowed", func(t *testing.T) {
		partial := filepath.Join(dir, "partial-creds")
		if err := os.Mkdir(partial, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(partial, "admin_token_hash"), []byte("only-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := parseConfigEnv(nil, getenv(map[string]string{
			"CREDENTIALS_DIRECTORY": partial,
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.adminPasswordHash != "" || cfg.adminTokenHash != "only-tok" {
			t.Fatalf("got pw=%q tok=%q", cfg.adminPasswordHash, cfg.adminTokenHash)
		}
	})

	t.Run("missing *_FILE fails", func(t *testing.T) {
		_, err := parseConfigEnv(nil, getenv(map[string]string{
			"RAIDHO_ADMIN_PASSWORD_HASH_FILE": filepath.Join(dir, "missing"),
		}))
		if err == nil || !strings.Contains(err.Error(), "RAIDHO_ADMIN_PASSWORD_HASH_FILE") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("empty *_FILE fails", func(t *testing.T) {
		_, err := parseConfigEnv(nil, getenv(map[string]string{
			"RAIDHO_ADMIN_TOKEN_HASH_FILE": emptyFile,
		}))
		if err == nil || !strings.Contains(err.Error(), "empty file") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("empty credential file fails", func(t *testing.T) {
		badCred := filepath.Join(dir, "empty-creds")
		if err := os.Mkdir(badCred, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badCred, "admin_password_hash"), []byte("\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := parseConfigEnv(nil, getenv(map[string]string{
			"CREDENTIALS_DIRECTORY": badCred,
		}))
		if err == nil || !strings.Contains(err.Error(), "empty file") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestHTTPClients(t *testing.T) {
	var targetAuth, targetKey, targetAE string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		targetKey = r.Header.Get("X-Api-Key")
		targetAE = r.Header.Get("Accept-Encoding")
		if strings.Contains(targetAE, "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			io.WriteString(gz, `{"ok":true}`)
			gz.Close()
			return
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/final", http.StatusFound)
	}))
	defer redirector.Close()

	t.Run("upstreamClient does not follow redirects or decompress gzip", func(t *testing.T) {
		c := upstreamClient()
		resp, err := c.Get(redirector.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("status = %d, want 302", resp.StatusCode)
		}

		resp, err = c.Get(target.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if targetAE != "" {
			t.Fatalf("upstreamClient sent Accept-Encoding = %q, want empty", targetAE)
		}
	})

	t.Run("controlClient follows redirects, decompresses gzip, and strips cross-host auth", func(t *testing.T) {
		c := controlClient()
		req, _ := http.NewRequest(http.MethodGet, redirector.URL, nil)
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("X-Api-Key", "sk-secret")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if string(body) != `{"ok":true}` {
			t.Fatalf("body = %q", body)
		}
		if !strings.Contains(targetAE, "gzip") {
			t.Fatalf("controlClient Accept-Encoding = %q, want gzip", targetAE)
		}
		if targetAuth != "" || targetKey != "" {
			t.Fatalf("cross-host redirect leaked headers: auth=%q key=%q", targetAuth, targetKey)
		}
	})

	t.Run("controlClient strips auth headers on same-host scheme downgrade", func(t *testing.T) {
		c := controlClient()
		orig, _ := http.NewRequest(http.MethodGet, "https://api.example.com/v1/models", nil)
		orig.Header.Set("Authorization", "Bearer secret")
		orig.Header.Set("X-Api-Key", "sk-secret")

		downgraded, _ := http.NewRequest(http.MethodGet, "http://api.example.com/v1/models", nil)
		downgraded.Header = orig.Header.Clone()
		if err := c.CheckRedirect(downgraded, []*http.Request{orig}); err != nil {
			t.Fatal(err)
		}
		if downgraded.Header.Get("Authorization") != "" || downgraded.Header.Get("X-Api-Key") != "" {
			t.Fatalf("scheme downgrade leaked headers: auth=%q key=%q",
				downgraded.Header.Get("Authorization"), downgraded.Header.Get("X-Api-Key"))
		}

		sameOrigin, _ := http.NewRequest(http.MethodGet, "https://api.example.com/v2/models", nil)
		sameOrigin.Header = orig.Header.Clone()
		if err := c.CheckRedirect(sameOrigin, []*http.Request{orig}); err != nil {
			t.Fatal(err)
		}
		if sameOrigin.Header.Get("Authorization") != "Bearer secret" || sameOrigin.Header.Get("X-Api-Key") != "sk-secret" {
			t.Fatalf("same-origin redirect dropped headers: auth=%q key=%q",
				sameOrigin.Header.Get("Authorization"), sameOrigin.Header.Get("X-Api-Key"))
		}
	})
}

func TestRunServerGracefulDrain(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("active request finishes cleanly during SIGTERM grace while SSE unblocks immediately", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		turnStarted := make(chan struct{})
		releaseTurn := make(chan struct{})
		sseStarted := make(chan struct{})
		sseClose := make(chan struct{})
		var turnCtxErr atomic.Value

		mux := http.NewServeMux()
		mux.HandleFunc("/turn", func(w http.ResponseWriter, r *http.Request) {
			close(turnStarted)
			<-releaseTurn
			if err := r.Context().Err(); err != nil {
				turnCtxErr.Store(err)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, "finished")
		})
		mux.HandleFunc("/live", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			close(sseStarted)
			select {
			case <-sseClose:
			case <-r.Context().Done():
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		srvDone := make(chan error, 1)
		go func() {
			srvDone <- runServer(ctx, log, ln, mux, func() { close(sseClose) }, 5*time.Second)
		}()

		client := &http.Client{}
		turnRespCh := make(chan *http.Response, 1)
		go func() {
			resp, err := client.Get("http://" + ln.Addr().String() + "/turn")
			if err != nil {
				t.Errorf("turn get: %v", err)
				turnRespCh <- nil
				return
			}
			turnRespCh <- resp
		}()
		sseDone := make(chan struct{})
		go func() {
			resp, err := client.Get("http://" + ln.Addr().String() + "/live")
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			close(sseDone)
		}()

		<-turnStarted
		<-sseStarted

		// Trigger SIGTERM: SSE must unblock immediately, turn must stay alive.
		cancel()
		select {
		case <-sseDone:
		case <-time.After(2 * time.Second):
			t.Fatal("SSE client did not unblock on shutdown")
		}
		select {
		case err := <-srvDone:
			t.Fatalf("runServer returned early while turn was in flight: %v", err)
		case <-time.After(50 * time.Millisecond):
		}

		close(releaseTurn)
		resp := <-turnRespCh
		if resp == nil {
			t.Fatal("turn request failed")
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "finished" {
			t.Fatalf("turn response = %d %q, ctxErr=%v", resp.StatusCode, body, turnCtxErr.Load())
		}
		select {
		case err := <-srvDone:
			if err != nil {
				t.Fatalf("runServer err = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runServer did not return after turn completed")
		}
	})

	t.Run("drain timeout cancels lingering request context and waits for handler cleanup", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		started := make(chan struct{})
		var cleanedUp atomic.Bool
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			time.Sleep(30 * time.Millisecond)
			cleanedUp.Store(true)
		})

		ctx, cancel := context.WithCancel(context.Background())
		srvDone := make(chan error, 1)
		go func() {
			srvDone <- runServer(ctx, log, ln, h, nil, 50*time.Millisecond)
		}()

		reqDone := make(chan struct{})
		go func() {
			resp, err := (&http.Client{}).Get("http://" + ln.Addr().String() + "/slow")
			if err == nil {
				resp.Body.Close()
			}
			close(reqDone)
		}()
		<-started
		cancel()

		select {
		case err := <-srvDone:
			if err != nil {
				t.Fatalf("runServer err = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runServer did not exit after grace timeout")
		}
		if !cleanedUp.Load() {
			t.Fatal("runServer returned before canceled handler finished cleanup")
		}
		<-reqDone
	})
}

type partialErrReader struct {
	data string
	err  error
	sent bool
}

func (r *partialErrReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, r.data)
		return n, r.err
	}
	return 0, r.err
}

func TestHashPassword(t *testing.T) {
	ctx := context.Background()

	t.Run("piped password with newline", func(t *testing.T) {
		var out, errw bytes.Buffer
		if err := hashPassword(ctx, strings.NewReader("correct-horse\n"), &out, &errw); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.String(), "$argon2id$") {
			t.Fatalf("out = %q", out.String())
		}
	})

	t.Run("piped password without newline (EOF)", func(t *testing.T) {
		var out, errw bytes.Buffer
		if err := hashPassword(ctx, strings.NewReader("no-newline"), &out, &errw); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(out.String(), "$argon2id$") {
			t.Fatalf("out = %q", out.String())
		}
	})

	t.Run("empty stdin", func(t *testing.T) {
		var out, errw bytes.Buffer
		err := hashPassword(ctx, strings.NewReader(""), &out, &errw)
		if err == nil || !strings.Contains(err.Error(), "empty password") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("non-EOF read error after partial bytes is not hashed", func(t *testing.T) {
		var out, errw bytes.Buffer
		boom := errors.New("broken pipe")
		err := hashPassword(ctx, &partialErrReader{data: "partial", err: boom}, &out, &errw)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
		if out.Len() != 0 {
			t.Fatalf("wrote hash on read error: %q", out.String())
		}
	})
}

func TestUpkeepLoopUsesInjectedClock(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(ctx, filepath.Join(dir, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Insert one attempt in 2020 and one in 2025. With fake clock in 2025 and
	// retention=30 days, only the 2020 row should be pruned (even though real
	// wall clock may be in 2026).
	fakeNow := time.Date(2025, 6, 15, 12, 0, 0, 0, time.UTC)
	led := ledger.New(st.DB(), func() time.Time { return fakeNow })
	oldRow := ledger.Row{RequestID: "old", TS: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Route: upstream.RouteChat, Status: 200, Outcome: "completed"}
	keepRow := ledger.Row{RequestID: "keep", TS: fakeNow.AddDate(0, 0, -5), Route: upstream.RouteChat, Status: 200, Outcome: "completed"}
	if err := led.Insert(ctx, oldRow); err != nil {
		t.Fatal(err)
	}
	if err := led.Insert(ctx, keepRow); err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pl, err := pool.New(ctx, st, metrics.New(), log, func() time.Time { return fakeNow })
	if err != nil {
		t.Fatal(err)
	}

	capStore, err := capture.Open(ctx, filepath.Join(dir, "captures.db"), capture.Options{
		Log: log,
		Now: func() time.Time { return fakeNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer capStore.Close()
	if !capStore.Enqueue(capture.Pending{
		TS: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), RequestID: "cap-old",
		Route: "chat", Format: "chat", Status: 200, Outcome: "completed",
		ReqBody: []byte(`{"model":"m","messages":[]}`), RespBody: []byte(`{"ok":true}`),
	}) || !capStore.Enqueue(capture.Pending{
		TS: fakeNow.AddDate(0, 0, -5), RequestID: "cap-keep",
		Route: "chat", Format: "chat", Status: 200, Outcome: "completed",
		ReqBody: []byte(`{"model":"m","messages":[]}`), RespBody: []byte(`{"ok":true}`),
	}) {
		t.Fatal("enqueue captures failed")
	}
	if err := capStore.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// Warm headline cache before prune so we can verify invalidation.
	hBefore, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		upkeepLoop(ctx, log, st, capStore, pl, led, 30, 30, 0, func() time.Time { return fakeNow })
		close(done)
	}()

	// Wait briefly for the initial prune() to complete, then cancel the loop.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := led.Attempts(ctx, ledger.Filter{Since: time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), Until: fakeNow.Add(time.Hour)}, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		caps, err := capStore.List(ctx, capture.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 && len(caps) == 1 {
			if rows[0].RequestID != "keep" {
				t.Fatalf("remaining row = %q, want keep", rows[0].RequestID)
			}
			if caps[0].RequestID != "cap-keep" {
				t.Fatalf("remaining capture = %q, want cap-keep", caps[0].RequestID)
			}
			cancel()
			<-done
			hAfter, err := led.Headline(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if hAfter.Seq <= hBefore.Seq {
				t.Fatalf("prune did not invalidate headline cache: before=%d after=%d", hBefore.Seq, hAfter.Seq)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	t.Fatal("upkeepLoop did not prune using injected clock")
}

func TestRefreshLoopSingleBootPriceFetchAndReprice(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fakeNow := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return fakeNow }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	var priceFetches atomic.Int32
	modelsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"llama-3"}]}`)
		case "/api.json":
			priceFetches.Add(1)
			io.WriteString(w, `{"groq":{"models":{"llama-3":{"cost":{"input":1.0,"output":2.0}}}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer modelsSrv.Close()

	st, err := store.Open(ctx, filepath.Join(dir, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg := metrics.New()
	env := upstream.Env{Client: controlClient(), Now: clock, Log: log, Drift: reg.Drift}
	pl, err := pool.New(ctx, st, reg, log, clock)
	if err != nil {
		t.Fatal(err)
	}
	pl.PutStatic(static.New(static.Config{
		Name: "groq", BaseURL: modelsSrv.URL, Auth: static.AuthNone,
		Formats: []upstream.Format{upstream.Chat}, PriceProvider: "groq",
	}, env))

	pr, err := prices.New(ctx, st, controlClient(), modelsSrv.URL+"/api.json", reg, clock)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(ctx, st, pl, pr, reg, log, clock)
	if err != nil {
		t.Fatal(err)
	}
	led := ledger.New(st.DB(), clock)
	if err := led.Insert(ctx, ledger.Row{
		RequestID: "req1", TS: fakeNow, Route: upstream.RouteChat, Upstream: "groq", Model: "groq/llama-3",
		Status: 200, Outcome: "completed",
		Tokens: usage.Tokens{Input: new(int64(1_000_000)), Output: new(int64(500_000))},
	}); err != nil {
		t.Fatal(err)
	}

	costFn := func(upstreamName, model string, route upstream.Route, tier string, tok usage.Tokens) *int64 {
		m := strings.TrimPrefix(model, upstreamName+"/")
		p, ok := cat.Price(upstreamName, m)
		if !ok {
			return nil
		}
		return new(p.Cost(route.Format(), tier, tok))
	}

	done := make(chan struct{})
	go func() {
		refreshLoop(ctx, log, cat, pr, led, costFn)
		close(done)
	}()

	// Wait until repricing completes, then wait briefly to ensure no second boot
	// price fetch fires.
	deadline := time.Now().Add(2 * time.Second)
	repriced := false
	for time.Now().Before(deadline) {
		rows, err := led.Attempts(ctx, ledger.Filter{Since: fakeNow.Add(-time.Hour), Until: fakeNow.Add(time.Hour)}, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 && rows[0].CostMicros != nil {
			// 1M input @ $1/M + 0.5M output @ $2/M = $2.00 = 2_000_000 micros
			if *rows[0].CostMicros != 2_000_000 {
				t.Fatalf("cost_micros = %d, want 2000000", *rows[0].CostMicros)
			}
			repriced = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	if !repriced {
		t.Fatal("refreshLoop did not reprice unpriced ledger row after boot price fetch")
	}
	if got := priceFetches.Load(); got != 1 {
		t.Fatalf("boot price fetches = %d, want 1 (no duplicate boot fetch)", got)
	}
}

func TestUpkeepLoopBootPoll(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fakeNow := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return fakeNow }
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	st, err := store.Open(ctx, filepath.Join(dir, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Seed two OAuth accounts: legacy (no polled_at) and fresh (polled 1m ago).
	legacyID, err := st.InsertAccount(ctx, store.Account{
		Kind: "fake", Alias: "legacy-1",
		Credentials: upstream.Credentials{AccessToken: "at", RefreshToken: "rt", ExpiresAt: fakeNow.Add(24 * time.Hour)},
	}, fakeNow)
	if err != nil {
		t.Fatal(err)
	}
	freshID, err := st.InsertAccount(ctx, store.Account{
		Kind: "fake", Alias: "fresh-1",
		Credentials: upstream.Credentials{AccessToken: "at", RefreshToken: "rt", ExpiresAt: fakeNow.Add(24 * time.Hour)},
	}, fakeNow)
	if err != nil {
		t.Fatal(err)
	}
	freshJSON, _ := json.Marshal(&upstream.Quota{
		ObservedAt: fakeNow.Add(-time.Minute),
		PolledAt:   fakeNow.Add(-time.Minute),
		Windows:    []upstream.Window{{Name: "7d", Used: 0.2, ResetsAt: fakeNow.Add(24 * time.Hour), Shared: true}},
	})
	if err := st.SaveAccountState(ctx, freshID, store.AccountState{Status: store.StatusActive, Quota: freshJSON}); err != nil {
		t.Fatal(err)
	}

	var legacyPolled, freshPolled atomic.Int32
	kind := &upstreamtest.Kind{
		KindName: "fake",
		Serves:   []upstream.Format{upstream.Messages},
		OnFetchQuota: func(acct *upstream.Account) (*upstream.Quota, error) {
			switch acct.ID {
			case legacyID:
				legacyPolled.Add(1)
			case freshID:
				freshPolled.Add(1)
			}
			return &upstream.Quota{
				ObservedAt: fakeNow,
				Windows:    []upstream.Window{{Name: "7d", Used: 0.1, ResetsAt: fakeNow.Add(24 * time.Hour), Shared: true}},
			}, nil
		},
	}
	pl, err := pool.New(ctx, st, metrics.New(), log, clock, kind)
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		upkeepLoop(ctx, log, st, nil, pl, nil, 30, 0, 0, clock)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && legacyPolled.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	cancel()
	<-done

	if got := legacyPolled.Load(); got != 1 {
		t.Fatalf("legacy boot polls = %d, want 1", got)
	}
	if got := freshPolled.Load(); got != 0 {
		t.Fatalf("fresh boot polls = %d, want 0 (skip restart storm)", got)
	}
}

func TestParseConfigCaptureFlags(t *testing.T) {
	getenv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	// Defaults: 90 days, unlimited (0 GiB).
	cfg, err := parseConfigEnv(nil, getenv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.captureRetentionDays != 90 || cfg.captureMaxGB != 0 {
		t.Fatalf("defaults = days:%d maxGB:%v, want 90/0", cfg.captureRetentionDays, cfg.captureMaxGB)
	}

	// Env vars override defaults; flags override env vars.
	cfg, err = parseConfigEnv(nil, getenv(map[string]string{
		"RAIDHO_CAPTURE_RETENTION_DAYS": "0",
		"RAIDHO_CAPTURE_MAX_GB":         "12.5",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.captureRetentionDays != 0 || cfg.captureMaxGB != 12.5 {
		t.Fatalf("env = days:%d maxGB:%v, want 0/12.5", cfg.captureRetentionDays, cfg.captureMaxGB)
	}

	cfg, err = parseConfigEnv([]string{"--capture-retention-days", "14", "--capture-max-gb", "4.25"}, getenv(map[string]string{
		"RAIDHO_CAPTURE_RETENTION_DAYS": "30",
		"RAIDHO_CAPTURE_MAX_GB":         "10",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.captureRetentionDays != 14 || cfg.captureMaxGB != 4.25 {
		t.Fatalf("flags = days:%d maxGB:%v, want 14/4.25", cfg.captureRetentionDays, cfg.captureMaxGB)
	}

	// Reject negative values and non-numeric env vars.
	if _, err := parseConfigEnv([]string{"--capture-retention-days", "-1"}, getenv(nil)); err == nil {
		t.Error("expected error for negative --capture-retention-days")
	}
	if _, err := parseConfigEnv([]string{"--capture-max-gb", "-1"}, getenv(nil)); err == nil {
		t.Error("expected error for negative --capture-max-gb")
	}
	if _, err := parseConfigEnv(nil, getenv(map[string]string{"RAIDHO_CAPTURE_RETENTION_DAYS": "abc"})); err == nil {
		t.Error("expected error for bad RAIDHO_CAPTURE_RETENTION_DAYS")
	}
	if _, err := parseConfigEnv(nil, getenv(map[string]string{"RAIDHO_CAPTURE_MAX_GB": "NaN"})); err == nil {
		t.Error("expected error for NaN RAIDHO_CAPTURE_MAX_GB")
	}
}

func TestParseConfigScrubFlagsAndSecrets(t *testing.T) {
	dir := t.TempDir()
	hexKey := strings.Repeat("ab", 32)
	rawKey := make([]byte, 32)
	rawKey[0] = ' '
	rawKey[31] = '\n'
	for i := 1; i < 31; i++ {
		rawKey[i] = byte(i)
	}
	keyFile := filepath.Join(dir, "scrub.key")
	if err := os.WriteFile(keyFile, rawKey, 0o600); err != nil {
		t.Fatal(err)
	}
	credDir := filepath.Join(dir, "creds")
	if err := os.Mkdir(credDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "scrub_hmac_key"), []byte(hexKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	// Flag overrides env for --scrub-config; direct env overrides file/cred for HMAC key.
	cfg, err := parseConfigEnv([]string{"--scrub-config", "/tmp/flag.json"}, getenv(map[string]string{
		"RAIDHO_SCRUB_CONFIG":        "/tmp/env.json",
		"RAIDHO_SCRUB_HMAC_KEY":      hexKey,
		"RAIDHO_SCRUB_HMAC_KEY_FILE": keyFile,
		"CREDENTIALS_DIRECTORY":      credDir,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.scrubConfig != "/tmp/flag.json" || string(cfg.scrubHMACKey) != hexKey {
		t.Fatalf("cfg = config:%q key:%q", cfg.scrubConfig, cfg.scrubHMACKey)
	}

	// *_FILE preserves exact 32 raw bytes including leading/trailing whitespace.
	cfg, err = parseConfigEnv(nil, getenv(map[string]string{
		"RAIDHO_SCRUB_CONFIG":        "/tmp/env.json",
		"RAIDHO_SCRUB_HMAC_KEY_FILE": keyFile,
		"CREDENTIALS_DIRECTORY":      credDir,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.scrubConfig != "/tmp/env.json" || !bytes.Equal(cfg.scrubHMACKey, rawKey) {
		t.Fatalf("file override corrupted raw key: len=%d", len(cfg.scrubHMACKey))
	}

	// CREDENTIALS_DIRECTORY fallback loads scrub_hmac_key.
	cfg, err = parseConfigEnv(nil, getenv(map[string]string{
		"CREDENTIALS_DIRECTORY": credDir,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(cfg.scrubHMACKey)) != hexKey {
		t.Fatalf("cred key = %q", cfg.scrubHMACKey)
	}

	// RAIDHO_SCRUB_HMAC_KEY env var must be 64 hex chars (reject 32-char passphrases and bad hex).
	if _, err := parseConfigEnv(nil, getenv(map[string]string{
		"RAIDHO_SCRUB_HMAC_KEY": "thirty-two-char-passphrase-12345",
	})); err == nil {
		t.Error("expected error for 32-char non-hex RAIDHO_SCRUB_HMAC_KEY")
	}
	if _, err := parseConfigEnv(nil, getenv(map[string]string{
		"RAIDHO_SCRUB_HMAC_KEY": strings.Repeat("zz", 32),
	})); err == nil {
		t.Error("expected error for invalid-hex RAIDHO_SCRUB_HMAC_KEY")
	}
}

func TestParseConfigTimezone(t *testing.T) {
	getenv := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	t.Run("flag wins over RAIDHO_TZ and TZ", func(t *testing.T) {
		cfg, err := parseConfigEnv([]string{"--tz", "America/Chicago"}, getenv(map[string]string{
			"RAIDHO_TZ": "Europe/London",
			"TZ":        ":America/New_York",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.tz != "America/Chicago" || cfg.tzLoc == nil || cfg.tzLoc.String() != "America/Chicago" {
			t.Fatalf("got tz=%q loc=%v", cfg.tz, cfg.tzLoc)
		}
	})

	t.Run("RAIDHO_TZ wins over TZ", func(t *testing.T) {
		cfg, err := parseConfigEnv(nil, getenv(map[string]string{
			"RAIDHO_TZ": "Europe/London",
			"TZ":        ":America/New_York",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.tz != "Europe/London" || cfg.tzLoc == nil || cfg.tzLoc.String() != "Europe/London" {
			t.Fatalf("got tz=%q loc=%v", cfg.tz, cfg.tzLoc)
		}
	})

	t.Run("TZ POSIX leading colon fallback", func(t *testing.T) {
		cfg, err := parseConfigEnv(nil, getenv(map[string]string{
			"TZ": ":America/New_York",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.tz != "America/New_York" || cfg.tzLoc == nil || cfg.tzLoc.String() != "America/New_York" {
			t.Fatalf("got tz=%q loc=%v", cfg.tz, cfg.tzLoc)
		}
		jan := time.Date(2026, 1, 15, 17, 30, 0, 0, time.UTC).In(cfg.tzLoc)
		if abbr, off := jan.Zone(); abbr != "EST" || off != -5*3600 || jan.Format("15:04 MST") != "12:30 EST" {
			t.Fatalf("jan = %v (%s, %d)", jan, abbr, off)
		}
		jul := time.Date(2026, 7, 15, 17, 30, 0, 0, time.UTC).In(cfg.tzLoc)
		if abbr, off := jul.Zone(); abbr != "EDT" || off != -4*3600 || jul.Format("15:04 MST") != "13:30 EDT" {
			t.Fatalf("jul = %v (%s, %d)", jul, abbr, off)
		}
	})

	t.Run("invalid explicit tz fails fast", func(t *testing.T) {
		if _, err := parseConfigEnv([]string{"--tz", "Mars/Olympus"}, getenv(nil)); err == nil {
			t.Error("expected error for invalid --tz")
		}
		if _, err := parseConfigEnv(nil, getenv(map[string]string{"RAIDHO_TZ": "Mars/Olympus"})); err == nil {
			t.Error("expected error for invalid RAIDHO_TZ")
		}
	})

	t.Run("system detection and Local fallback", func(t *testing.T) {
		noLink := func(string) (string, error) { return "", os.ErrNotExist }
		noFile := func(string) ([]byte, error) { return nil, os.ErrNotExist }

		tz, loc, warn, err := resolveTimezone("", "", func(string) (string, error) {
			return "/nix/store/abc-tzdata/share/zoneinfo/America/New_York", nil
		}, noFile)
		if err != nil || warn != "" || tz != "America/New_York" || loc.String() != "America/New_York" {
			t.Fatalf("localtime detect: tz=%q loc=%v warn=%q err=%v", tz, loc, warn, err)
		}

		tz, loc, warn, err = resolveTimezone("", "", noLink, func(string) ([]byte, error) {
			return []byte("Asia/Tokyo\n"), nil
		})
		if err != nil || warn != "" || tz != "Asia/Tokyo" || loc.String() != "Asia/Tokyo" {
			t.Fatalf("/etc/timezone detect: tz=%q loc=%v warn=%q err=%v", tz, loc, warn, err)
		}

		tz, loc, warn, err = resolveTimezone("", "Mars/Olympus", noLink, func(string) ([]byte, error) {
			return []byte("Asia/Tokyo\n"), nil
		})
		if err != nil || warn == "" || tz != "Asia/Tokyo" || loc.String() != "Asia/Tokyo" {
			t.Fatalf("invalid TZ env warning: tz=%q loc=%v warn=%q err=%v", tz, loc, warn, err)
		}

		tz, loc, warn, err = resolveTimezone("Local", "", noLink, noFile)
		if err != nil || warn != "" || tz == "Local" || loc != time.Local {
			t.Fatalf("Local explicit: tz=%q loc=%v warn=%q err=%v", tz, loc, warn, err)
		}

		tz, loc, warn, err = resolveTimezone("", "", noLink, noFile)
		if err != nil || warn != "" || tz == "Local" || loc != time.Local {
			t.Fatalf("fallback: tz=%q loc=%v warn=%q err=%v", tz, loc, warn, err)
		}
	})
}

func TestSeedLiveFeed(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	keyID, err := st.InsertKey(ctx, store.Key{
		Name: "laptop", Hash: []byte("hash-1"), CreatedAt: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
		Cap: 16, Allow: []string{"*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)
	led := ledger.New(st.DB(), func() time.Time { return t0 })
	inTok, outTok, cost, ttft := int64(1200), int64(340), int64(42000), int64(180)
	rows := []ledger.Row{
		{
			RequestID: "r1", TS: t0.Add(-2 * time.Minute), KeyID: keyID, Route: upstream.RouteMessages,
			Upstream: "claude", Model: "claude-opus-5-5", Status: 200, Outcome: "completed",
			Duration: 900 * time.Millisecond, TTFT: &ttft,
			Tokens: usage.Tokens{Input: &inTok, Output: &outTok}, CostMicros: &cost,
			ScrubHits: 2, ScrubRules: map[string]int{"github_pat": 2},
		},
		{
			RequestID: "r2", TS: t0.Add(-time.Minute), KeyID: keyID, Route: upstream.RouteMessages,
			Model: "claude-opus-5-5", Status: 400, Outcome: ledger.Rejected, ErrorCode: "secret_blocked",
			Duration: 4 * time.Millisecond, ScrubHits: 1, ScrubRules: map[string]int{"aws_access_key_id": 1},
		},
	}
	for _, r := range rows {
		if err := led.Insert(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	feed := live.New(func() time.Time { return t0 })
	seedLiveFeed(ctx, slog.New(slog.DiscardHandler), led, feed)

	active, recent := feed.Snapshot()
	if len(active) != 0 || len(recent) != 2 {
		t.Fatalf("active=%d recent=%d, want 0/2", len(active), len(recent))
	}
	if recent[0].RequestID != "r1" || recent[0].Key != "laptop" || recent[0].ScrubHits != 2 || recent[0].ScrubAction != "redact" || recent[0].CostMicros == nil || *recent[0].CostMicros != cost {
		t.Errorf("recent[0] = %+v", recent[0])
	}
	if recent[1].RequestID != "r2" || recent[1].Outcome != ledger.Rejected || recent[1].ScrubHits != 1 || recent[1].ScrubAction != "block" {
		t.Errorf("recent[1] = %+v", recent[1])
	}

	liveID := feed.Start(live.Entry{RequestID: "r3", Key: "laptop", Model: "claude-opus-5-5"})
	if liveID <= recent[1].ID {
		t.Errorf("liveID=%d <= seeded max ID=%d", liveID, recent[1].ID)
	}
}
