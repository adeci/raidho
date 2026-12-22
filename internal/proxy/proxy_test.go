package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/adeci/raidho/internal/catalog"
	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/live"
	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/upstream/claude"
	"github.com/adeci/raidho/internal/upstream/static"
	"github.com/adeci/raidho/internal/upstream/upstreamtest"
	"github.com/adeci/raidho/internal/usage"
)

var t0 = time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)

const modelsDev = `{
	"anthropic": {"models": {"claude-x": {"cost": {"input": 1, "output": 5, "cache_read": 0.1, "cache_write": 1.25}}}},
	"openai": {"models": {"gpt-6-sol": {
		"cost": {"input": 2, "output": 10, "cache_read": 0.2, "cache_write": 2.5,
			"tiers": [{"input": 4, "output": 15, "cache_read": 0.4, "cache_write": 5, "tier": {"type": "context", "size": 272000}}]},
		"experimental": {"modes": {
			"fast": {"cost": {"input": 4, "output": 20, "cache_read": 0.4, "cache_write": 5}, "provider": {"body": {"service_tier": "priority"}}}
		}}
	}}}
}`

// env routes through a test OAuth kind "fake" with accounts a1..aN holding
// tokens at-1..at-N. Every account and static upstream talks to one server.
type env struct {
	clock    *upstreamtest.Clock
	store    *store.Store
	pool     *pool.Pool
	catalog  *catalog.Catalog
	prices   *prices.Prices
	ledger   *ledger.Ledger
	live     *live.Feed
	keys     *keys.Keys
	reg      *metrics.Registry
	kind     *upstreamtest.Kind
	proxy    *Proxy
	upstream *httptest.Server
	router   *httptest.Server
	secret   string
	accounts []pool.Key

	mu     sync.Mutex
	handle http.HandlerFunc
	seen   []*http.Request
	bodies [][]byte
}

func newEnv(t *testing.T, accounts int) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{store: st, clock: upstreamtest.NewClock(t0), reg: metrics.New()}
	e.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.seen = append(e.seen, r)
		e.bodies = append(e.bodies, body)
		h := e.handle
		e.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		h(w, r)
	}))
	t.Cleanup(e.upstream.Close)
	e.handle = func(w http.ResponseWriter, r *http.Request) { anthropicOK(w) }
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, modelsDev) }))
	t.Cleanup(md.Close)

	log := slog.New(slog.DiscardHandler)
	for i := range accounts {
		id, err := st.InsertAccount(ctx, store.Account{
			Kind: "fake", Alias: fmt.Sprintf("a%d", i+1),
			Credentials: upstream.Credentials{
				AccessToken: fmt.Sprintf("at-%d", i+1), RefreshToken: "rt",
				ExpiresAt: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
			},
		}, t0)
		if err != nil {
			t.Fatal(err)
		}
		e.accounts = append(e.accounts, pool.Key{Upstream: "fake", Account: id})
	}
	e.kind = &upstreamtest.Kind{
		KindName: "fake", Serves: []upstream.Format{upstream.Messages}, BaseURL: e.upstream.URL,
		Provider: "anthropic", ModelList: []upstream.Model{{ID: "claude-x"}},
	}
	if e.pool, err = pool.New(ctx, st, e.reg, log, e.clock.Now, e.kind); err != nil {
		t.Fatal(err)
	}
	if e.prices, err = prices.New(ctx, st, http.DefaultClient, md.URL, e.reg, e.clock.Now); err != nil {
		t.Fatal(err)
	}
	if e.catalog, err = catalog.New(ctx, st, e.pool, e.prices, e.reg, log, e.clock.Now); err != nil {
		t.Fatal(err)
	}
	if e.keys, err = keys.New(ctx, st, e.clock.Now); err != nil {
		t.Fatal(err)
	}
	if e.secret, _, err = e.keys.Create(ctx, "laptop", 0, nil, false, ""); err != nil {
		t.Fatal(err)
	}
	e.ledger = ledger.New(st.DB(), e.clock.Now)
	e.live = live.New(e.clock.Now)
	client := &http.Client{
		Transport:     &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	e.proxy = New(Deps{
		Pool: e.pool, Catalog: e.catalog, Ledger: e.ledger, Live: e.live, Keys: e.keys,
		Metrics: e.reg, Client: client, Log: log, Now: e.clock.Now,
	})
	mux := http.NewServeMux()
	e.proxy.Routes(mux)
	e.router = httptest.NewServer(mux)
	t.Cleanup(e.router.Close)
	e.refresh(t)
	return e
}

// addStatic adds a static upstream "local" that serves every format, is
// priced as openai and lists gpt-6-sol.
func (e *env) addStatic(t *testing.T) {
	t.Helper()
	cfg := static.Config{
		Name: "local", BaseURL: e.upstream.URL, Auth: static.AuthBearer, APIKey: "sk-local",
		Formats:       []upstream.Format{upstream.Messages, upstream.Responses, upstream.Chat},
		PriceProvider: "openai",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	e.pool.PutStatic(static.New(cfg, upstream.Env{Client: http.DefaultClient}))
	e.refresh(t)
}

func (e *env) refresh(t *testing.T) {
	t.Helper()
	old := e.handle
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			upstreamtest.JSON(w, 200, map[string]any{"data": []map[string]any{{"id": "gpt-6-sol"}}})
			return
		}
		old(w, r)
	})
	if err := e.catalog.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.prices.Refresh(context.Background(), e.catalog.PriceProviders()); err != nil {
		t.Fatal(err)
	}
	e.setHandler(old)
	e.mu.Lock()
	e.seen, e.bodies = nil, nil
	e.mu.Unlock()
}

func (e *env) setHandler(h http.HandlerFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.handle = h
}

func (e *env) post(t *testing.T, path, body string, header ...string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.router.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.secret)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func read(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rows lists the ledger, oldest first, as "alias status outcome code".
func (e *env) rows(t *testing.T) []string {
	t.Helper()
	list, err := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range slices.Backward(list) {
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s %d %s %s", a.Account, a.Status, a.Outcome, a.ErrorCode)))
	}
	return out
}

func (e *env) state(k pool.Key) pool.State {
	for _, v := range e.pool.Views() {
		if v.Key == k {
			return v.State
		}
	}
	return ""
}

func (e *env) metric(t *testing.T, line string) bool {
	t.Helper()
	var b strings.Builder
	e.reg.Write(&b, nil)
	return strings.Contains(b.String(), line)
}

const anthropicStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[],"usage":{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}` + "\n\n" +
	"event: message_stop\n" +
	`data: {"type":"message_stop"}` + "\n\n"

func anthropicOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, anthropicStream)
}

func message(model string) string {
	return `{"model":"` + model + `","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
}

func TestStaticEndToEnd(t *testing.T) {
	recorded := func(name string) string {
		b, err := os.ReadFile("../usage/testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	tests := []struct {
		name     string
		path     string
		body     string
		reply    string
		sse      bool
		plain    bool // the stream arrives as text/plain, as ChatGPT sends it
		wantBody string
		cost     int64 // -1: any non-nil cost
	}{
		{
			name: "messages stream", path: "/v1/messages", sse: true,
			body:     `{"model":"local/gpt-6-sol","stream":true,"messages":[]}`,
			wantBody: `{"model":"gpt-6-sol","stream":true,"messages":[]}`,
			reply:    recorded("anthropic_stream.sse"),
			// local is priced as openai; Messages 1 h cache writes cost 2× input:
			// 12×2 + 30000×0.2 + 512×2.5 + 1536×(2×2) + 87×10
			cost: 14318,
		},
		{
			name: "messages", path: "/v1/messages",
			body:     `{"model":"local/gpt-6-sol","messages":[]}`,
			wantBody: `{"model":"gpt-6-sol","messages":[]}`,
			reply:    `{"type":"message","stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":10}}`,
			cost:     300,
		},
		{
			name: "responses stream", path: "/v1/responses", sse: true,
			body:     `{"model":"local/gpt-6-sol","stream":true,"input":"hi"}`,
			wantBody: `{"model":"gpt-6-sol","stream":true,"input":"hi"}`,
			reply:    recorded("responses_stream.sse"),
			// priority is the fast mode: 1000×4 + 4000×0.4 + 3000×5 + 4000×(2.5×4) + 900×20
			cost: 78600,
		},
		{
			name: "responses stream as text/plain", path: "/v1/responses", plain: true,
			body:     `{"model":"local/gpt-6-sol","stream":true,"input":"hi"}`,
			wantBody: `{"model":"gpt-6-sol","stream":true,"input":"hi"}`,
			reply:    recorded("responses_stream.sse"),
			cost:     78600,
		},
		{
			name: "responses", path: "/v1/responses",
			body:     `{"model":"local/gpt-6-sol","input":"hi"}`,
			wantBody: `{"model":"gpt-6-sol","input":"hi"}`,
			reply:    `{"object":"response","status":"completed","usage":{"input_tokens":100,"output_tokens":10}}`,
			cost:     300,
		},
		{
			name: "chat stream", path: "/v1/chat/completions", sse: true,
			body:     `{"model":"local/gpt-6-sol","stream":true,"messages":[]}`,
			wantBody: `{"stream_options":{"include_usage":true},"model":"gpt-6-sol","stream":true,"messages":[]}`,
			reply:    recorded("chat_stream.sse"),
			// 93×2 + 1024×0.2 + 46×10 = 850.8
			cost: 851,
		},
		{
			name: "chat", path: "/v1/chat/completions",
			body:     `{"model":"local/gpt-6-sol","messages":[]}`,
			wantBody: `{"model":"gpt-6-sol","messages":[]}`,
			reply:    `{"object":"chat.completion","choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`,
			cost:     300,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, 0)
			e.addStatic(t)
			e.setHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tt.path || r.URL.RawQuery != "beta=true" {
					t.Errorf("upstream got %s", r.URL)
				}
				if r.Header.Get("Authorization") != "Bearer sk-local" {
					t.Errorf("upstream got Authorization %q", r.Header.Get("Authorization"))
				}
				switch {
				case tt.plain:
					w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				case tt.sse:
					w.Header().Set("Content-Type", "text/event-stream")
				default:
					w.Header().Set("Content-Type", "application/json")
				}
				io.WriteString(w, tt.reply)
			})
			resp := e.post(t, tt.path+"?beta=true", tt.body)
			if got := read(t, resp); resp.StatusCode != 200 || got != tt.reply {
				t.Fatalf("client got %d:\n%s", resp.StatusCode, got)
			}
			if got := string(e.bodies[0]); got != tt.wantBody {
				t.Errorf("upstream body\n got %s\nwant %s", got, tt.wantBody)
			}
			list, _ := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 10)
			if len(list) != 1 {
				t.Fatalf("%d ledger rows", len(list))
			}
			row := list[0]
			if row.Outcome != "completed" || row.Upstream != "local" || row.Account != "local" ||
				row.Model != "local/gpt-6-sol" || row.Key != "laptop" || !row.Tokens.Known() || row.CostMicros == nil ||
				(tt.cost >= 0 && *row.CostMicros != tt.cost) {
				t.Errorf("row = %+v cost %v", row, deref(row.CostMicros))
			}
			if _, recent := e.live.Snapshot(); len(recent) != 1 || recent[0].Outcome != "completed" {
				t.Errorf("live = %+v", recent)
			}
		})
	}
}

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestFailureTable(t *testing.T) {
	reset := t0.Add(time.Hour)
	resetHeader := fmt.Sprint(reset.Unix())
	tests := []struct {
		name string
		// a1 answers with first; a2 answers 200.
		first      func(w http.ResponseWriter, r *http.Request)
		wantStatus int
		wantRows   []string
		check      func(t *testing.T, e *env)
	}{
		{
			name: "401, refresh, retry on the same account",
			first: func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer at-1" {
					w.WriteHeader(401)
					return
				}
				anthropicOK(w)
			},
			wantStatus: 200,
			wantRows:   []string{"a1 401 failed", "a1 200 completed"},
			check: func(t *testing.T, e *env) {
				if e.kind.Refreshes() != 1 || e.state(e.accounts[0]) != pool.Healthy {
					t.Errorf("%d refreshes, a1 %s", e.kind.Refreshes(), e.state(e.accounts[0]))
				}
			},
		},
		{
			name: "403 after refresh: auth_error, fail over",
			first: func(w http.ResponseWriter, r *http.Request) {
				upstreamtest.JSON(w, 403, map[string]any{"type": "error", "error": map[string]string{"type": "permission_error"}})
			},
			wantStatus: 200,
			wantRows:   []string{"a1 403 failed permission_error", "a1 403 failed permission_error", "a2 200 completed"},
			check: func(t *testing.T, e *env) {
				if e.state(e.accounts[0]) != pool.AuthError {
					t.Errorf("a1 is %s", e.state(e.accounts[0]))
				}
				if !e.metric(t, `raidho_drift_total{signal="auth_rejected_after_refresh"} 1`) {
					t.Error("drift not counted")
				}
			},
		},
		{
			name: "429 with a rejected shared window: cool until its reset",
			first: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Test-Window", "shared")
				w.Header().Set("X-Test-Reset", resetHeader)
				w.WriteHeader(429)
			},
			wantStatus: 200,
			wantRows:   []string{"a1 429 failed", "a2 200 completed"},
			check: func(t *testing.T, e *env) {
				v := view(e, e.accounts[0])
				if v.State != pool.Cooling || !v.CoolingUntil.Equal(reset) {
					t.Errorf("a1 = %s until %v", v.State, v.CoolingUntil)
				}
			},
		},
		{
			name: "429 with only a model window: cool the model",
			first: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Test-Window", "model")
				w.Header().Set("X-Test-Reset", resetHeader)
				w.WriteHeader(429)
			},
			wantStatus: 200,
			wantRows:   []string{"a1 429 failed", "a2 200 completed"},
			check: func(t *testing.T, e *env) {
				v := view(e, e.accounts[0])
				if v.State != pool.Healthy || len(v.ModelCooldowns) != 1 || v.ModelCooldowns[0].Model != "claude-x" {
					t.Errorf("a1 = %+v", v)
				}
			},
		},
		{
			name: "429 with retry-after: cool for that long",
			first: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "90")
				w.WriteHeader(429)
			},
			wantStatus: 200,
			wantRows:   []string{"a1 429 failed", "a2 200 completed"},
			check: func(t *testing.T, e *env) {
				if v := view(e, e.accounts[0]); !v.CoolingUntil.Equal(t0.Add(90 * time.Second)) {
					t.Errorf("a1 cools until %v", v.CoolingUntil)
				}
			},
		},
		{
			name: "429 without rate-limit headers: returned as is",
			first: func(w http.ResponseWriter, r *http.Request) {
				upstreamtest.JSON(w, 429, map[string]any{"type": "error", "error": map[string]string{"type": "rate_limit_error"}})
			},
			wantStatus: 429,
			wantRows:   []string{"a1 429 failed rate_limit_error"},
			check:      untouched,
		},
		{
			name: "x-should-retry false: returned as is",
			first: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Should-Retry", "false")
				w.WriteHeader(500)
			},
			wantStatus: 500,
			wantRows:   []string{"a1 500 failed"},
			check:      untouched,
		},
		{
			name: "400: returned as is",
			first: func(w http.ResponseWriter, r *http.Request) {
				upstreamtest.JSON(w, 400, map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error"}})
			},
			wantStatus: 400,
			wantRows:   []string{"a1 400 failed invalid_request_error"},
			check:      untouched,
		},
		{
			name:       "404: returned as is",
			first:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) },
			wantStatus: 404, wantRows: []string{"a1 404 failed"}, check: untouched,
		},
		{
			name:       "413: returned as is",
			first:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(413) },
			wantStatus: 413, wantRows: []string{"a1 413 failed"}, check: untouched,
		},
		{
			name:       "422: returned as is",
			first:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(422) },
			wantStatus: 422, wantRows: []string{"a1 422 failed"}, check: untouched,
		},
		{
			name: "529: fail over",
			first: func(w http.ResponseWriter, r *http.Request) {
				upstreamtest.JSON(w, 529, map[string]any{"type": "error", "error": map[string]string{"type": "overloaded_error"}})
			},
			wantStatus: 200,
			wantRows:   []string{"a1 529 failed overloaded_error", "a2 200 completed"},
			check:      untouched,
		},
		{
			name:       "503: fail over",
			first:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) },
			wantStatus: 200, wantRows: []string{"a1 503 failed", "a2 200 completed"}, check: untouched,
		},
		{
			name:       "500: fail over",
			first:      func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
			wantStatus: 200, wantRows: []string{"a1 500 failed", "a2 200 completed"}, check: untouched,
		},
		{
			name: "network error: fail over",
			first: func(w http.ResponseWriter, r *http.Request) {
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
			},
			wantStatus: 200,
			wantRows:   []string{"a1 0 upstream_error network_error", "a2 200 completed"},
			check:      untouched,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, 2)
			e.setHandler(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer at-1") {
					tt.first(w, r)
					return
				}
				anthropicOK(w)
			})
			resp := e.post(t, "/v1/messages", message("claude-x"))
			read(t, resp)
			if resp.StatusCode != tt.wantStatus {
				t.Errorf("client got %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := e.rows(t); !slices.Equal(got, tt.wantRows) {
				t.Errorf("rows\n got %q\nwant %q", got, tt.wantRows)
			}
			tt.check(t, e)
		})
	}
}

func untouched(t *testing.T, e *env) {
	t.Helper()
	if v := view(e, e.accounts[0]); v.State != pool.Healthy || len(v.ModelCooldowns) != 0 {
		t.Errorf("a1 = %+v", v)
	}
}

func view(e *env, k pool.Key) pool.View {
	for _, v := range e.pool.Views() {
		if v.Key == k {
			return v
		}
	}
	return pool.View{}
}

func TestEveryAccountFails(t *testing.T) {
	e := newEnv(t, 3)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Account", r.Header.Get("Authorization"))
		w.WriteHeader(500)
		io.WriteString(w, "boom "+r.Header.Get("Authorization"))
	})
	resp := e.post(t, "/v1/messages", message("claude-x"))
	body := read(t, resp)
	if resp.StatusCode != 500 || !strings.HasPrefix(body, "boom Bearer at-") {
		t.Errorf("client got %d %q, want the last upstream response", resp.StatusCode, body)
	}
	rows := e.rows(t)
	if len(rows) != 3 || rows[0] != "a1 500 failed" || rows[1] != "a2 500 failed" || rows[2] != "a3 500 failed" {
		t.Errorf("rows = %q; each account tried once", rows)
	}
	if !strings.HasSuffix(body, "at-3") {
		t.Errorf("returned %q, want the last account's response", body)
	}
}

func TestSaturatedFailsFast(t *testing.T) {
	e := newEnv(t, 2)
	e.pool.Cool(e.accounts[0], t0.Add(90*time.Second+500*time.Millisecond))
	e.pool.Cool(e.accounts[1], t0.Add(10*time.Minute))
	resp := e.post(t, "/v1/messages", message("claude-x"))
	body := read(t, resp)
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "91" || resp.Header.Get("X-Should-Retry") != "" {
		t.Errorf("got %d Retry-After %q X-Should-Retry %q", resp.StatusCode, resp.Header.Get("Retry-After"), resp.Header.Get("X-Should-Retry"))
	}
	var envelope struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &envelope) != nil || envelope.Type != "error" || envelope.Error.Type != "rate_limit_error" ||
		!strings.HasPrefix(envelope.Error.Message, "raidho: ") {
		t.Errorf("body = %s", body)
	}
	if rows := e.rows(t); !slices.Equal(rows, []string{"429 rejected pool_saturated"}) || len(e.seen) != 0 {
		t.Errorf("rows = %q, upstream calls %d", rows, len(e.seen))
	}
}

func TestNoAccountDisablesRetry(t *testing.T) {
	t.Run("all auth_error", func(t *testing.T) {
		e := newEnv(t, 1)
		e.pool.MarkAuthError(e.accounts[0])
		e.pool.Wait()
		resp := e.post(t, "/v1/messages", message("claude-x"))
		body := read(t, resp)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (%s)", resp.StatusCode, body)
		}
		if got := resp.Header.Get("X-Should-Retry"); got != "false" {
			t.Errorf("X-Should-Retry = %q, want false", got)
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"503 rejected no_account"}) || len(e.seen) != 0 {
			t.Errorf("rows = %q, upstream calls %d", rows, len(e.seen))
		}
	})

	t.Run("all disabled", func(t *testing.T) {
		e := newEnv(t, 1)
		if err := e.pool.Disable(e.accounts[0]); err != nil {
			t.Fatal(err)
		}
		resp := e.post(t, "/v1/messages", message("claude-x"))
		body := read(t, resp)
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (%s)", resp.StatusCode, body)
		}
		if got := resp.Header.Get("X-Should-Retry"); got != "false" {
			t.Errorf("X-Should-Retry = %q, want false", got)
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"503 rejected no_account"}) || len(e.seen) != 0 {
			t.Errorf("rows = %q, upstream calls %d", rows, len(e.seen))
		}
	})
}

func TestCapacityErrorBeforeOutputMovesTheSession(t *testing.T) {
	e := newEnv(t, 2)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer at-1" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
			return
		}
		anthropicOK(w)
	})
	session := []string{"X-Claude-Code-Session-Id", "s-1"}
	resp := e.post(t, "/v1/messages", message("claude-x"), session...)
	if body := read(t, resp); resp.StatusCode != 200 || !strings.Contains(body, "overloaded_error") {
		t.Fatalf("streams are not held: got %d %q", resp.StatusCode, body)
	}
	read(t, e.post(t, "/v1/messages", message("claude-x"), session...))
	want := []string{"a1 200 failed overloaded_error", "a2 200 completed"}
	if rows := e.rows(t); !slices.Equal(rows, want) {
		t.Errorf("rows = %q, want %q", rows, want)
	}
	list, _ := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 10)
	if list[0].Session != "s-1" || list[0].Sticky != "new" {
		t.Errorf("retry = %+v, want a new binding for the session", list[0])
	}
}

func TestStickySessionAndKey(t *testing.T) {
	e := newEnv(t, 2)
	read(t, e.post(t, "/v1/messages", message("claude-x"), "X-Claude-Code-Session-Id", "s1"))
	read(t, e.post(t, "/v1/messages", message("claude-x"), "X-Claude-Code-Session-Id", "s1"))
	// Fresh keyed session picks fresh (not ByKey), while a sessionless request uses ByKey.
	read(t, e.post(t, "/v1/messages", `{"model":"claude-x","metadata":{"user_id":"{\"session_id\":\"s2\"}"}}`))
	read(t, e.post(t, "/v1/messages", `{"model":"claude-x"}`))
	list, _ := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 10)
	var got []string
	for _, a := range slices.Backward(list) {
		got = append(got, strings.TrimSpace(a.Account+" "+a.Sticky+" "+a.Session))
	}
	want := []string{"a1 new s1", "a1 bound s1", "a1 new s2", "a1 key"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestGate(t *testing.T) {
	e := newEnv(t, 1)
	e.kind.Gate = func(r *upstream.Request) error {
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "claude-cli/") {
			return fmt.Errorf("only Claude Code may use this upstream")
		}
		return nil
	}
	resp := e.post(t, "/v1/messages", message("claude-x"), "User-Agent", "curl/8")
	if body := read(t, resp); resp.StatusCode != 403 || !strings.Contains(body, "permission_error") {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	if rows := e.rows(t); !slices.Equal(rows, []string{"403 rejected client_not_allowed"}) || len(e.seen) != 0 {
		t.Errorf("rows %q, %d upstream calls", rows, len(e.seen))
	}
	resp = e.post(t, "/v1/messages", message("claude-x"), "User-Agent", "claude-cli/2.1.0 (external, cli)")
	read(t, resp)
	if resp.StatusCode != 200 {
		t.Errorf("admitted request got %d", resp.StatusCode)
	}
}

func TestUnknownModel(t *testing.T) {
	e := newEnv(t, 2)
	e.kind.ModelList = []upstream.Model{{ID: "claude-x"}, {ID: "claude-new"}}
	before := e.kind.ModelCalls()
	resp := e.post(t, "/v1/messages", message("claude-new"))
	read(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("a model the refresh found got %d", resp.StatusCode)
	}
	resp = e.post(t, "/v1/messages", message("claude-none"))
	body := read(t, resp)
	if resp.StatusCode != 404 || !strings.Contains(body, "not_found_error") {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	if calls := e.kind.ModelCalls() - before; calls != 2 {
		t.Errorf("%d model-list calls, want one refresh of two accounts within the minute", calls)
	}
	resp = e.post(t, "/v1/chat/completions", `{"model":"nope","messages":[]}`)
	body = read(t, resp)
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(body), &envelope); resp.StatusCode != 404 || envelope.Error.Code != "model_not_found" {
		t.Errorf("chat got %d %s, want the OpenAI envelope", resp.StatusCode, body)
	}
}

func TestKeyInFlightCap(t *testing.T) {
	e := newEnv(t, 1)
	secret, _, _ := e.keys.Create(context.Background(), "agent", 1, nil, false, "")
	release := make(chan struct{})
	started := make(chan struct{})
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		anthropicOK(w)
	})
	send := func() *http.Response {
		req, _ := http.NewRequest("POST", e.router.URL+"/v1/messages", strings.NewReader(message("claude-x")))
		req.Header.Set("X-Api-Key", secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return nil
		}
		return resp
	}
	first := make(chan *http.Response)
	go func() { first <- send() }()
	<-started
	second := send()
	if body := read(t, second); second.StatusCode != 429 || !strings.Contains(body, "rate_limit_error") {
		t.Errorf("second request got %d %s", second.StatusCode, body)
	}
	close(release)
	if resp := <-first; resp.StatusCode != 200 {
		t.Errorf("first request got %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
}

func TestBodyLimit(t *testing.T) {
	e := newEnv(t, 1)
	big := io.MultiReader(strings.NewReader(`{"model":"claude-x","pad":"`), strings.NewReader(strings.Repeat("x", maxBody)), strings.NewReader(`"}`))
	req := httptest.NewRequest("POST", "/v1/messages", big)
	req.Header.Set("Authorization", "Bearer "+e.secret)
	w := httptest.NewRecorder()
	mux := http.NewServeMux()
	e.proxy.Routes(mux)
	mux.ServeHTTP(w, req)
	if w.Code != 413 || !strings.Contains(w.Body.String(), "request_too_large") {
		t.Errorf("got %d %s", w.Code, w.Body)
	}
}

func TestClientDisconnectCancelsUpstream(t *testing.T) {
	e := newEnv(t, 1)
	canceled := make(chan struct{})
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(canceled)
	})
	events, stop := e.live.Subscribe()
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.router.URL+"/v1/messages", strings.NewReader(message("claude-x")))
	req.Header.Set("Authorization", "Bearer "+e.secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	resp.Body.Read(buf)
	cancel()
	resp.Body.Close()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream request not canceled")
	}
	for {
		select {
		case ev := <-events:
			if ev.Type != "end" {
				continue
			}
			if ev.Entry.Outcome != "client_closed" || ev.Entry.Input == nil || *ev.Entry.Input != 5 {
				t.Errorf("ended as %+v", ev.Entry)
			}
			return
		case <-time.After(5 * time.Second):
			t.Fatal("attempt never ended")
		}
	}
}

func TestLiveFeedSeesTheFirstOutput(t *testing.T) {
	e := newEnv(t, 1)
	events, stop := e.live.Subscribe()
	defer stop()
	read(t, e.post(t, "/v1/messages", message("claude-x")))
	var got []string
	for len(got) < 3 {
		select {
		case ev := <-events:
			got = append(got, ev.Type)
			if ev.Type != "start" && ev.Entry.TTFTMS == nil {
				t.Errorf("%s event without ttft: %+v", ev.Type, ev.Entry)
			}
			if ev.Type == "output" && !ev.Entry.InFlight {
				t.Errorf("output event not in flight: %+v", ev.Entry)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("events %v", got)
		}
	}
	if strings.Join(got, " ") != "start output end" {
		t.Errorf("events %v", got)
	}
}

func TestForwardedHeaders(t *testing.T) {
	e := newEnv(t, 1)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "session=upstream")
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed")
		anthropicOK(w)
	})
	resp := e.post(t, "/v1/messages?beta=true", message("claude-x"),
		"X-Api-Key", "sk-ant-client", "Cookie", "c=1", "X-Forwarded-For", "100.64.0.1",
		"Accept-Encoding", "gzip", "Anthropic-Beta", "oauth-2025-04-20", "Anthropic-Version", "2023-06-01",
		"Connection", "X-Hop", "X-Hop", "1", "User-Agent", "claude-cli/2.1.0")
	read(t, resp)
	got := e.seen[0].Header
	if got.Get("Authorization") != "Bearer at-1" {
		t.Errorf("Authorization = %q", got.Get("Authorization"))
	}
	for _, gone := range []string{"X-Api-Key", "Cookie", "X-Forwarded-For", "Accept-Encoding", "X-Hop"} {
		if got.Get(gone) != "" {
			t.Errorf("%s forwarded: %q", gone, got.Get(gone))
		}
	}
	for name, want := range map[string]string{
		"Anthropic-Beta": "oauth-2025-04-20", "Anthropic-Version": "2023-06-01", "User-Agent": "claude-cli/2.1.0",
	} {
		if got.Get(name) != want {
			t.Errorf("%s = %q, want %q", name, got.Get(name), want)
		}
	}
	if e.seen[0].URL.RawQuery != "beta=true" {
		t.Errorf("query = %q", e.seen[0].URL.RawQuery)
	}
	if resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("Anthropic-Ratelimit-Unified-Status") != "allowed" {
		t.Errorf("response headers = %v", resp.Header)
	}
	if resp.Header.Get("X-Raidho-Request-Id") == "" {
		t.Error("no request id")
	}
}

func TestCountTokensRecordsNoTokens(t *testing.T) {
	e := newEnv(t, 1)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		upstreamtest.JSON(w, 200, map[string]int{"input_tokens": 42})
	})
	resp := e.post(t, "/messages/count_tokens", `{"model":"claude-x","messages":[]}`)
	if body := read(t, resp); resp.StatusCode != 200 || !strings.Contains(body, "42") {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	if e.seen[0].URL.Path != "/v1/messages/count_tokens" {
		t.Errorf("forwarded to %s", e.seen[0].URL.Path)
	}
	list, _ := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 10)
	if len(list) != 1 || list[0].Route != "count_tokens" || list[0].Tokens.Known() || list[0].CostMicros != nil {
		t.Errorf("row = %+v", list)
	}
}

func TestModelsAndKeys(t *testing.T) {
	e := newEnv(t, 1)
	e.kind.ModelList = append(e.kind.ModelList, upstream.Model{ID: "claude-internal", Hidden: true})
	e.addStatic(t)
	chat := static.Config{
		Name: "chat", BaseURL: e.upstream.URL, Auth: static.AuthBearer, APIKey: "sk-chat",
		Formats: []upstream.Format{upstream.Chat},
	}
	e.pool.PutStatic(static.New(chat, upstream.Env{Client: http.DefaultClient}))
	e.refresh(t)
	req, _ := http.NewRequest("GET", e.router.URL+"/v1/models", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	read(t, resp)
	if resp.StatusCode != 401 {
		t.Errorf("models without a key: %d", resp.StatusCode)
	}
	ids := func(header, value string) []string {
		t.Helper()
		req.Header.Del("X-Api-Key")
		req.Header.Del("Authorization")
		req.Header.Set(header, value)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var list struct {
			Object string           `json:"object"`
			Data   []map[string]any `json:"data"`
		}
		json.NewDecoder(resp.Body).Decode(&list)
		resp.Body.Close()
		if list.Object != "list" {
			t.Errorf("models = %+v", list)
		}
		var out []string
		for _, m := range list.Data {
			out = append(out, m["id"].(string))
			for _, field := range []string{"id", "object", "type", "created", "created_at", "display_name", "owned_by", "context_window", "max_output_tokens", "formats", "price"} {
				if _, ok := m[field]; !ok {
					t.Errorf("model %v lacks %s", m["id"], field)
				}
			}
		}
		return out
	}
	if got := ids("Authorization", "Bearer "+e.secret); !slices.Equal(slices.Sorted(slices.Values(got)), []string{"chat/gpt-6-sol", "claude-x", "local/gpt-6-sol"}) {
		t.Errorf("OpenAI-style list = %v", got)
	}
	if got := ids("X-Api-Key", e.secret); !slices.Equal(slices.Sorted(slices.Values(got)), []string{"claude-x", "local/gpt-6-sol"}) {
		t.Errorf("Anthropic-style list = %v, want only models that serve messages", got)
	}
	resp = e.post(t, "/v1/messages", message("claude-x"), "Authorization", "Bearer raidho_nope")
	if body := read(t, resp); resp.StatusCode != 401 || !strings.Contains(body, "authentication_error") {
		t.Errorf("bad key got %d %s", resp.StatusCode, body)
	}
	if rows := e.rows(t); len(rows) != 0 {
		t.Errorf("an unauthenticated request was recorded: %q", rows)
	}

	scoped, _, err := e.keys.Create(context.Background(), "scoped", 0, []string{"local"}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := ids("Authorization", "Bearer "+scoped); !slices.Equal(got, []string{"local/gpt-6-sol"}) {
		t.Errorf("a key allowed only local lists %v", got)
	}
	resp = e.post(t, "/v1/messages", message("claude-x"), "Authorization", "Bearer "+scoped)
	if body := read(t, resp); resp.StatusCode != 404 || !strings.Contains(body, "not_found_error") || !strings.Contains(body, "may not use claude-x") {
		t.Errorf("a model outside the key's rules got %d %s", resp.StatusCode, body)
	}
	resp = e.post(t, "/v1/chat/completions", `{"model":"chat/gpt-6-sol","messages":[]}`, "Authorization", "Bearer "+scoped)
	if body := read(t, resp); resp.StatusCode != 404 || !strings.Contains(body, `"code":"model_not_found"`) || !strings.Contains(body, "may not use chat/gpt-6-sol") {
		t.Errorf("a model outside the key's rules got %d %s, want what Codex takes for a missing model", resp.StatusCode, body)
	}
	if rows := e.rows(t); len(rows) != 2 || rows[1] != "404 rejected model_not_allowed" {
		t.Errorf("ledger rows = %q, want the refusals told apart from unknown models", rows)
	}

	// A hidden model is in no list above and is still served.
	resp = e.post(t, "/v1/messages", message("claude-internal"))
	if body := read(t, resp); resp.StatusCode != 200 {
		t.Errorf("hidden model got %d %s", resp.StatusCode, body)
	}
	// chat names no price provider and lists no prices: its traffic is
	// unpriced, not free.
	in, out := int64(1000), int64(100)
	tokens := usage.Tokens{Input: &in, Output: &out}
	if c := e.proxy.Cost("chat", "chat/gpt-6-sol", upstream.RouteChat, "", tokens); c != nil {
		t.Errorf("cost on chat = %d, want none", *c)
	}
	if c := e.proxy.Cost("local", "local/gpt-6-sol", upstream.RouteChat, "", tokens); c == nil || *c != 3000 {
		t.Errorf("cost on local = %v, want 3000", deref(c))
	}
	if c := e.proxy.Cost("local", "local/gpt-6-sol", upstream.RouteChat, "", usage.Tokens{}); c != nil {
		t.Errorf("cost without tokens = %d", *c)
	}
}

func TestRequestParsingEdgeCases(t *testing.T) {
	// Non-string metadata.user_id and non-object metadata must not 400.
	for _, body := range []string{
		`{"model":"claude-x","metadata":{"user_id":12345}}`,
		`{"model":"claude-x","metadata":{"user_id":{"nested":true}}}`,
		`{"model":"claude-x","metadata":null}`,
		`{"model":"claude-x","metadata":"opaque"}`,
	} {
		rq := &request{body: []byte(body)}
		if err := rq.parseBody(http.Header{}); err != nil {
			t.Errorf("parseBody(%s) failed: %v", body, err)
		}
		if rq.model != "claude-x" || rq.session != "" {
			t.Errorf("parseBody(%s) = model=%q session=%q", body, rq.model, rq.session)
		}
	}

	// Session_id (underscore) fallback for codex-rs.
	h := http.Header{}
	h.Set("Session_id", "codex-sess-42")
	rq := &request{body: []byte(`{"model":"gpt-5"}`)}
	if err := rq.parseBody(h); err != nil || rq.session != "codex-sess-42" {
		t.Fatalf("Session_id fallback = %q, %v", rq.session, err)
	}

	// UTF-8 rune-boundary truncation for session and clientName.
	longEmoji := strings.Repeat("🚀", maxSession+20)
	h2 := http.Header{}
	h2.Set("X-Claude-Code-Session-Id", longEmoji)
	rq2 := &request{body: []byte(`{"model":"claude-x"}`)}
	if err := rq2.parseBody(h2); err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(rq2.session) || utf8.RuneCountInString(rq2.session) != maxSession {
		t.Errorf("session valid=%v runes=%d", utf8.ValidString(rq2.session), utf8.RuneCountInString(rq2.session))
	}
	longUA := strings.Repeat("α", 80) + " extra"
	gotClient := clientName(longUA)
	if !utf8.ValidString(gotClient) || utf8.RuneCountInString(gotClient) != 64 {
		t.Errorf("clientName valid=%v runes=%d", utf8.ValidString(gotClient), utf8.RuneCountInString(gotClient))
	}
}

func TestHeaderHopByHopMultipleConnectionAndRequestIDProtection(t *testing.T) {
	in := http.Header{
		"Connection": []string{"keep-alive, X-Hop-1", "X-Hop-2"},
		"X-Hop-1":    []string{"a"},
		"X-Hop-2":    []string{"b"},
		"X-Keep":     []string{"yes"},
	}
	fwd := forwardHeaders(in)
	for _, gone := range []string{"Connection", "X-Hop-1", "X-Hop-2"} {
		if fwd.Get(gone) != "" {
			t.Errorf("forwardHeaders kept %s = %q", gone, fwd.Get(gone))
		}
	}
	if fwd.Get("X-Keep") != "yes" {
		t.Errorf("forwardHeaders dropped X-Keep")
	}

	dst := http.Header{"X-Raidho-Request-Id": []string{"router-id-123"}}
	src := http.Header{
		"Connection":          []string{"X-Resp-1", "X-Resp-2"},
		"X-Resp-1":            []string{"1"},
		"X-Resp-2":            []string{"2"},
		"X-Raidho-Request-Id": []string{"spoofed-id"},
		"X-Upstream":          []string{"ok"},
	}
	copyResponseHeaders(dst, src)
	if dst.Get("X-Raidho-Request-Id") != "router-id-123" {
		t.Errorf("X-Raidho-Request-Id overwritten: %q", dst.Get("X-Raidho-Request-Id"))
	}
	for _, gone := range []string{"Connection", "X-Resp-1", "X-Resp-2"} {
		if dst.Get(gone) != "" {
			t.Errorf("copyResponseHeaders kept %s = %q", gone, dst.Get(gone))
		}
	}
	if dst.Get("X-Upstream") != "ok" {
		t.Errorf("copyResponseHeaders dropped X-Upstream")
	}
}

func TestErrorBodyReadFailureFailsOver(t *testing.T) {
	e := newEnv(t, 2)
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer at-1" {
			// Write 400 headers claiming 100 bytes, then drop the TCP connection mid-body.
			// If io.ReadAll error were ignored, 400 would be classified as Return instead of failing over!
			conn, bufw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			bufw.WriteString("HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"error\":")
			bufw.Flush()
			conn.Close()
			return
		}
		anthropicOK(w)
	})
	resp := e.post(t, "/v1/messages", message("claude-x"))
	read(t, resp)
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 after failover", resp.StatusCode)
	}
	want := []string{"a1 400 upstream_error network_error", "a2 200 completed"}
	if got := e.rows(t); !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
}

func TestCanceledClientDoesNotFailOver(t *testing.T) {
	e := newEnv(t, 2)
	ctx, cancel := context.WithCancel(context.Background())
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(500)
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, e.router.URL+"/v1/messages", strings.NewReader(message("claude-x")))
	req.Header.Set("Authorization", "Bearer "+e.secret)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	// Give server handler a moment to finish if still unwinding.
	for deadline := time.Now().Add(2 * time.Second); len(e.rows(t)) == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if len(e.seen) > 1 {
		t.Errorf("canceled client triggered failover: %d upstream requests", len(e.seen))
	}
}

func TestPanicInAttemptReleasesInFlight(t *testing.T) {
	e := newEnv(t, 1)
	e.proxy.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		panic("boom")
	})}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(message("claude-x")))
	req.Header.Set("Authorization", "Bearer "+e.secret)
	w := httptest.NewRecorder()
	mux := http.NewServeMux()
	e.proxy.Routes(mux)
	func() {
		defer func() { _ = recover() }()
		mux.ServeHTTP(w, req)
	}()
	if v := view(e, e.accounts[0]); v.InFlight != 0 {
		t.Errorf("inflight leaked after panic: %d", v.InFlight)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAvoidableInStreamErrorsMoveSession(t *testing.T) {
	for _, code := range []string{"rate_limit_exceeded", "usage_limit_reached", "insufficient_quota", "server_error", "service_unavailable"} {
		t.Run(code, func(t *testing.T) {
			e := newEnv(t, 2)
			e.setHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer at-1" {
					w.Header().Set("Content-Type", "TEXT/EVENT-STREAM; charset=utf-8")
					fmt.Fprintf(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"%s\"}}\n\n", code)
					return
				}
				anthropicOK(w)
			})
			sess := []string{"X-Claude-Code-Session-Id", "s-" + code}
			resp := e.post(t, "/v1/messages", message("claude-x"), sess...)
			read(t, resp)
			if resp.Header.Get("X-Accel-Buffering") != "no" {
				t.Errorf("case-insensitive Content-Type missed streaming: headers=%v", resp.Header)
			}
			read(t, e.post(t, "/v1/messages", message("claude-x"), sess...))
			want := []string{"a1 200 failed " + code, "a2 200 completed"}
			if got := e.rows(t); !slices.Equal(got, want) {
				t.Errorf("rows = %q, want %q", got, want)
			}
		})
	}
}

func TestUnauthorizedLogsWithoutKey(t *testing.T) {
	e := newEnv(t, 1)
	var logs bytes.Buffer
	e.proxy.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mux := http.NewServeMux()
	e.proxy.Routes(mux)

	badSecret := "raidho_super_secret_should_never_appear"
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(message("claude-x")))
	req.Header.Set("Authorization", "Bearer "+badSecret)
	req.Header.Set("User-Agent", "test-harness/1.0")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "/v1/messages") || !strings.Contains(out, "test-harness/1.0") {
		t.Errorf("unexpected 401 log: %s", out)
	}
	if strings.Contains(out, badSecret) {
		t.Errorf("401 log leaked client key: %s", out)
	}
}

func TestFailedAttemptDoesNotClobberBindingAndRetryAfterSurvivesPoll(t *testing.T) {
	e := newEnv(t, 2)
	// First bind s1 to a1 via a 2xx response.
	read(t, e.post(t, "/v1/messages", message("claude-x"), "X-Claude-Code-Session-Id", "s1"))
	// Both accounts return 500 on the next request -> neither succeeds -> s1 stays bound to a1.
	e.setHandler(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) })
	resp := e.post(t, "/v1/messages", message("claude-x"), "X-Claude-Code-Session-Id", "s1")
	read(t, resp)
	if resp.StatusCode != 500 {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	e.setHandler(func(w http.ResponseWriter, r *http.Request) { anthropicOK(w) })
	read(t, e.post(t, "/v1/messages", message("claude-x"), "X-Claude-Code-Session-Id", "s1"))
	list, _ := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 10)
	if list[0].Account != "a1" || list[0].Sticky != "bound" {
		t.Errorf("after failed failover, next attempt = %s %s; want a1 bound", list[0].Account, list[0].Sticky)
	}

	// Retry-After 429 cooldown from proxy must NOT be cleared by quota polls.
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer at-1" {
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(429)
			return
		}
		anthropicOK(w)
	})
	read(t, e.post(t, "/v1/messages", message("claude-x"), "X-Claude-Code-Session-Id", "s1"))
	e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
		return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}, nil
	}
	e.pool.PollQuotas(context.Background())
	if v := view(e, e.accounts[0]); v.State != pool.Cooling {
		t.Errorf("Retry-After cooldown cleared by poll: %+v", v)
	}
}

func TestRelayFlushOnlyWhenStreamingAndChecksFlushError(t *testing.T) {
	e := newEnv(t, 1)

	// Non-streaming JSON response must NOT call Flush.
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "Application/JSON")
		io.WriteString(w, `{"type":"message","stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)
	})
	nw := &flushCountingWriter{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-x","messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+e.secret)
	mux := http.NewServeMux()
	e.proxy.Routes(mux)
	mux.ServeHTTP(nw, req)
	if nw.Code != 200 || nw.flushes != 0 {
		t.Errorf("non-stream: status=%d flushes=%d, want 200 and 0 flushes", nw.Code, nw.flushes)
	}

	// Streaming response calls Flush and treats a Flush error as client_closed.
	e.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n")
		w.(http.Flusher).Flush()
		io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
	})
	fw := &flushErrWriter{ResponseRecorder: httptest.NewRecorder(), err: io.ErrClosedPipe}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(message("claude-x")))
	req2.Header.Set("Authorization", "Bearer "+e.secret)
	mux.ServeHTTP(fw, req2)
	list, _ := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 10)
	if len(list) == 0 || list[0].Outcome != usage.ClientClosed {
		t.Errorf("stream flush error outcome = %+v, want client_closed", list)
	}
}

type flushCountingWriter struct {
	*httptest.ResponseRecorder
	flushes int
}

func (w *flushCountingWriter) Flush() { w.flushes++ }

type flushErrWriter struct {
	*httptest.ResponseRecorder
	err error
}

func (w *flushErrWriter) FlushError() error { return w.err }

func TestGatewayHealthProbe(t *testing.T) {
	newGatedEnv := func(t *testing.T) *env {
		t.Helper()
		e := newEnv(t, 1)
		e.kind.Gate = claude.New(upstream.Env{Drift: e.reg.Drift}, "", "").Admit
		return e
	}

	t.Run("exact probe answered locally", func(t *testing.T) {
		cases := []struct {
			name string
			path string
			body string
		}{
			{
				name: "string content",
				path: "/v1/messages",
				body: `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"."}]}`,
			},
			{
				name: "content block",
				path: "/v1/messages",
				body: `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"."}]}]}`,
			},
			{
				name: "messages alias path",
				path: "/messages",
				body: `{"messages":[{"content":".","role":"user"}],"max_tokens":1,"model":"claude-x"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				e := newGatedEnv(t)
				resp := e.post(t, tc.path, tc.body,
					"User-Agent", "Claude/18.19841.1 Electron/35.0.0",
					"Anthropic-Version", "2023-06-01")
				raw := read(t, resp)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status = %d body = %s", resp.StatusCode, raw)
				}
				if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
					t.Errorf("Content-Type = %q", ct)
				}
				reqID := resp.Header.Get("X-Raidho-Request-Id")
				if reqID == "" {
					t.Fatal("missing X-Raidho-Request-Id")
				}
				var got map[string]any
				if err := json.Unmarshal([]byte(raw), &got); err != nil {
					t.Fatalf("decode probe reply: %v (%s)", err, raw)
				}
				if got["id"] != "msg_raidho_probe_"+reqID || got["type"] != "message" ||
					got["role"] != "assistant" || got["model"] != "claude-x" ||
					got["stop_reason"] != "max_tokens" || got["stop_sequence"] != nil {
					t.Errorf("unexpected probe reply: %s", raw)
				}
				blocks, _ := got["content"].([]any)
				if len(blocks) != 1 {
					t.Fatalf("content = %#v", got["content"])
				}
				blk, _ := blocks[0].(map[string]any)
				if blk["type"] != "text" || blk["text"] != "." {
					t.Errorf("content[0] = %#v", blk)
				}
				u, _ := got["usage"].(map[string]any)
				if u["input_tokens"] != float64(0) || u["output_tokens"] != float64(0) {
					t.Errorf("usage = %#v", u)
				}
				if len(e.seen) != 0 {
					t.Fatalf("upstream saw %d requests, want 0", len(e.seen))
				}
				list, err := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(list) != 1 {
					t.Fatalf("ledger rows = %d, want 1", len(list))
				}
				row := list[0]
				if row.RequestID != reqID || row.Upstream != "" || row.Account != "" || row.AccountID != nil ||
					row.Model != "claude-x" || row.Status != 200 || row.Outcome != ledger.Probe ||
					row.ErrorCode != "" || usage.Val(row.Input) != 0 || usage.Val(row.Output) != 0 ||
					row.CostMicros != nil {
					t.Errorf("ledger row = %+v", row)
				}
				if _, recent := e.live.Snapshot(); len(recent) != 1 || recent[0].Outcome != ledger.Probe || recent[0].Status != 200 {
					t.Errorf("live recent = %+v", recent)
				}
				if peak, _ := e.live.Peak(); peak != 0 {
					t.Errorf("live peak = %d, want 0 for local probe", peak)
				}
				if !e.metric(t, `raidho_attempts_total{upstream="",outcome="probe"} 1`) {
					t.Error("probe attempt metric not recorded")
				}
				if !e.metric(t, `raidho_drift_total{signal="claude_gate_rejected_cli"} 0`) {
					t.Error("unexpected claude_gate_rejected_cli drift increment")
				}
			})
		}
	})

	t.Run("model outside key rules still 404s", func(t *testing.T) {
		e := newGatedEnv(t)
		secret, _, err := e.keys.Create(context.Background(), "restricted", 0, []string{"codex"}, false, "")
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, e.router.URL+"/v1/messages",
			strings.NewReader(`{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"."}]}`))
		req.Header.Set("X-Api-Key", secret)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body := read(t, resp)
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "not_found_error") {
			t.Fatalf("got %d %s", resp.StatusCode, body)
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"404 rejected model_not_allowed"}) || len(e.seen) != 0 {
			t.Errorf("rows = %q, upstream calls = %d", rows, len(e.seen))
		}
	})

	t.Run("unknown model still 404s", func(t *testing.T) {
		e := newGatedEnv(t)
		resp := e.post(t, "/v1/messages",
			`{"model":"claude-unknown","max_tokens":1,"messages":[{"role":"user","content":"."}]}`)
		body := read(t, resp)
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "not_found_error") {
			t.Fatalf("got %d %s", resp.StatusCode, body)
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"404 rejected model_not_found"}) || len(e.seen) != 0 {
			t.Errorf("rows = %q, upstream calls = %d", rows, len(e.seen))
		}
	})

	t.Run("near misses still hit the gate", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{"max_tokens 2", `{"model":"claude-x","max_tokens":2,"messages":[{"role":"user","content":"."}]}`},
			{"max_tokens 0", `{"model":"claude-x","max_tokens":0,"messages":[{"role":"user","content":"."}]}`},
			{"max_tokens float", `{"model":"claude-x","max_tokens":1.0,"messages":[{"role":"user","content":"."}]}`},
			{"max_tokens string", `{"model":"claude-x","max_tokens":"1","messages":[{"role":"user","content":"."}]}`},
			{"content hi", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`},
			{"content empty", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":""}]}`},
			{"two messages", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"."},{"role":"user","content":"."}]}`},
			{"assistant role", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"assistant","content":"."}]}`},
			{"extra system", `{"model":"claude-x","max_tokens":1,"system":"hi","messages":[{"role":"user","content":"."}]}`},
			{"extra tools", `{"model":"claude-x","max_tokens":1,"tools":[],"messages":[{"role":"user","content":"."}]}`},
			{"stream true", `{"model":"claude-x","max_tokens":1,"stream":true,"messages":[{"role":"user","content":"."}]}`},
			{"stream false", `{"model":"claude-x","max_tokens":1,"stream":false,"messages":[{"role":"user","content":"."}]}`},
			{"extra unknown key", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"."}],"temperature":0}`},
			{"extra message key", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":".","x":1}]}`},
			{"extra content block key", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":".","cache_control":{}}]}]}`},
			{"two content blocks", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":[{"type":"text","text":"."},{"type":"text","text":"."}]}]}`},
			{"duplicate top key", `{"model":"claude-x","max_tokens":1,"max_tokens":1,"messages":[{"role":"user","content":"."}]}`},
			{"wrong key case", `{"model":"claude-x","Max_Tokens":1,"messages":[{"role":"user","content":"."}]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				e := newGatedEnv(t)
				resp := e.post(t, "/v1/messages", tc.body, "User-Agent", "Claude/18.19841.1")
				body := read(t, resp)
				if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "permission_error") {
					t.Fatalf("got %d %s, want 403 permission_error", resp.StatusCode, body)
				}
				if rows := e.rows(t); !slices.Equal(rows, []string{"403 rejected client_not_allowed"}) || len(e.seen) != 0 {
					t.Errorf("rows = %q, upstream calls = %d", rows, len(e.seen))
				}
			})
		}
	})

	t.Run("real Claude Code request forwarded even with probe-like body", func(t *testing.T) {
		e := newGatedEnv(t)
		body := `{"model":"claude-x","max_tokens":1,"system":"You are Claude Code, Anthropic's official CLI for Claude.","messages":[{"role":"user","content":"."}]}`
		resp := e.post(t, "/v1/messages", body,
			"User-Agent", "claude-cli/2.1.334 (external, cli)",
			"X-App", "cli")
		read(t, resp)
		if resp.StatusCode != http.StatusOK || len(e.seen) != 1 {
			t.Fatalf("got %d, upstream calls = %d", resp.StatusCode, len(e.seen))
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"a1 200 completed"}) {
			t.Errorf("rows = %q", rows)
		}
	})

	t.Run("ungated upstream forwards bare probe body untouched", func(t *testing.T) {
		e := newEnv(t, 0)
		e.addStatic(t)
		e.setHandler(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"msg_up","type":"message","role":"assistant","model":"gpt-6-sol","content":[{"type":"text","text":"ok"}],"stop_reason":"max_tokens","usage":{"input_tokens":1,"output_tokens":1}}`)
		})
		resp := e.post(t, "/v1/messages", `{"model":"local/gpt-6-sol","max_tokens":1,"messages":[{"role":"user","content":"."}]}`)
		body := read(t, resp)
		if resp.StatusCode != http.StatusOK || len(e.seen) != 1 || !strings.Contains(body, `"id":"msg_up"`) {
			t.Fatalf("got %d calls=%d body=%s", resp.StatusCode, len(e.seen), body)
		}
	})

	t.Run("count_tokens with probe body unchanged", func(t *testing.T) {
		e := newGatedEnv(t)
		probeBody := `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"."}]}`
		resp := e.post(t, "/v1/messages/count_tokens", probeBody, "User-Agent", "Claude/18.19841.1")
		body := read(t, resp)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "permission_error") {
			t.Fatalf("non-cli count_tokens got %d %s, want 403", resp.StatusCode, body)
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"403 rejected client_not_allowed"}) || len(e.seen) != 0 {
			t.Errorf("rows = %q, upstream calls = %d", rows, len(e.seen))
		}

		e.setHandler(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"input_tokens":5}`)
		})
		resp2 := e.post(t, "/v1/messages/count_tokens", probeBody,
			"User-Agent", "claude-cli/2.1.334 (external, cli)",
			"X-App", "cli")
		read(t, resp2)
		if resp2.StatusCode != http.StatusOK || len(e.seen) != 1 {
			t.Fatalf("cli count_tokens got %d, upstream calls = %d", resp2.StatusCode, len(e.seen))
		}
	})
}

func TestDesktopDirectTitleFallback(t *testing.T) {
	const titleSys = "You write short session titles. Reply with only the tagged fields the prompt asks for."
	newGatedEnv := func(t *testing.T) *env {
		t.Helper()
		e := newEnv(t, 1)
		e.kind.Gate = claude.New(upstream.Env{Drift: e.reg.Drift}, "", "").Admit
		return e
	}

	t.Run("exact title request refused as client_fallback", func(t *testing.T) {
		cases := []struct {
			name string
			path string
			body string
		}{
			{
				name: "default max_tokens 2248",
				path: "/v1/messages",
				body: `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","messages":[{"role":"user","content":"Here is the session description: fix bug"}]}`,
			},
			{
				name: "different max_tokens 1024",
				path: "/v1/messages",
				body: `{"model":"claude-x","max_tokens":1024,"system":"` + titleSys + `","messages":[{"role":"user","content":"hello"}]}`,
			},
			{
				name: "messages alias and reordered keys",
				path: "/messages",
				body: `{"messages":[{"content":"hello","role":"user"}],"system":"` + titleSys + `","max_tokens":8192,"model":"claude-x"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				e := newGatedEnv(t)
				resp := e.post(t, tc.path, tc.body,
					"User-Agent", "Mozilla/5.0 Claude/18.35363.2 Electron/45.4.1",
					"Anthropic-Version", "2023-06-01")
				raw := read(t, resp)
				if resp.StatusCode != http.StatusForbidden {
					t.Fatalf("status = %d body = %s, want 403", resp.StatusCode, raw)
				}
				if got := resp.Header.Get("X-Should-Retry"); got != "false" {
					t.Errorf("X-Should-Retry = %q, want false", got)
				}
				if !strings.Contains(raw, `"permission_error"`) || !strings.Contains(raw, "raidho: ") {
					t.Errorf("unexpected error body: %s", raw)
				}
				if len(e.seen) != 0 {
					t.Fatalf("upstream saw %d requests, want 0", len(e.seen))
				}
				list, err := e.ledger.Attempts(context.Background(), ledger.Filter{}, 0, 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(list) != 1 {
					t.Fatalf("ledger rows = %d, want 1", len(list))
				}
				row := list[0]
				if row.Upstream != "" || row.Account != "" || row.AccountID != nil ||
					row.Model != "claude-x" || row.Status != http.StatusForbidden ||
					row.Outcome != ledger.Rejected || row.ErrorCode != codeClientFallback ||
					usage.Val(row.Input) != 0 || usage.Val(row.Output) != 0 || row.CostMicros != nil {
					t.Errorf("ledger row = %+v", row)
				}
				if _, recent := e.live.Snapshot(); len(recent) != 1 || recent[0].Outcome != ledger.Rejected || recent[0].ErrorCode != codeClientFallback {
					t.Errorf("live recent = %+v", recent)
				}
				if peak, _ := e.live.Peak(); peak != 0 {
					t.Errorf("live peak = %d, want 0", peak)
				}
				ov, err := e.ledger.OverviewSpan(context.Background(), "1h")
				if err != nil {
					t.Fatal(err)
				}
				if ov.Today.Requests != 0 || ov.Today.Attempts != 0 || ov.Today.Failed != 0 || ov.TodayEvents != (ledger.Events{}) {
					t.Errorf("overview counted client_fallback: today=%+v events=%+v", ov.Today, ov.TodayEvents)
				}
				if !e.metric(t, `raidho_client_fallbacks_total{kind="desktop_title"} 1`) {
					t.Error("client fallback metric not recorded")
				}
				if !e.metric(t, `raidho_drift_total{signal="claude_gate_rejected_cli"} 0`) {
					t.Error("unexpected claude_gate_rejected_cli drift increment")
				}
			})
		}
	})

	t.Run("near misses still record client_not_allowed", func(t *testing.T) {
		oversizedContent := strings.Repeat("a", maxDesktopTitleBody+1)
		cases := []struct {
			name string
			body string
		}{
			{"different system", `{"model":"claude-x","max_tokens":2248,"system":"You write short session titles.","messages":[{"role":"user","content":"hello"}]}`},
			{"system one char off", `{"model":"claude-x","max_tokens":2248,"system":"You write short session titles. Reply with only the tagged fields the prompt asks for!","messages":[{"role":"user","content":"hello"}]}`},
			{"system as block array", `{"model":"claude-x","max_tokens":2248,"system":[{"type":"text","text":"` + titleSys + `"}],"messages":[{"role":"user","content":"hello"}]}`},
			{"extra tools", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","tools":[],"messages":[{"role":"user","content":"hello"}]}`},
			{"extra stream", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","stream":false,"messages":[{"role":"user","content":"hello"}]}`},
			{"extra metadata", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","metadata":{},"messages":[{"role":"user","content":"hello"}]}`},
			{"duplicate system", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","system":"` + titleSys + `","messages":[{"role":"user","content":"hello"}]}`},
			{"two messages", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","messages":[{"role":"user","content":"hi"},{"role":"user","content":"bye"}]}`},
			{"assistant role", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","messages":[{"role":"assistant","content":"hello"}]}`},
			{"content as block array", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`},
			{"empty content", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","messages":[{"role":"user","content":""}]}`},
			{"max_tokens above cap", `{"model":"claude-x","max_tokens":8193,"system":"` + titleSys + `","messages":[{"role":"user","content":"hello"}]}`},
			{"max_tokens zero", `{"model":"claude-x","max_tokens":0,"system":"` + titleSys + `","messages":[{"role":"user","content":"hello"}]}`},
			{"max_tokens negative", `{"model":"claude-x","max_tokens":-1,"system":"` + titleSys + `","messages":[{"role":"user","content":"hello"}]}`},
			{"max_tokens float", `{"model":"claude-x","max_tokens":2248.0,"system":"` + titleSys + `","messages":[{"role":"user","content":"hello"}]}`},
			{"max_tokens string", `{"model":"claude-x","max_tokens":"2248","system":"` + titleSys + `","messages":[{"role":"user","content":"hello"}]}`},
			{"oversized body", `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","messages":[{"role":"user","content":"` + oversizedContent + `"}]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				e := newGatedEnv(t)
				resp := e.post(t, "/v1/messages", tc.body, "User-Agent", "Claude/18.35363.2")
				body := read(t, resp)
				if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "permission_error") {
					t.Fatalf("got %d %s, want 403 permission_error", resp.StatusCode, body)
				}
				if rows := e.rows(t); !slices.Equal(rows, []string{"403 rejected client_not_allowed"}) || len(e.seen) != 0 {
					t.Errorf("rows = %q, upstream calls = %d", rows, len(e.seen))
				}
			})
		}
	})

	t.Run("real Claude Code title fallback passes gate and forwards", func(t *testing.T) {
		e := newGatedEnv(t)
		body := `{"model":"claude-x","max_tokens":2248,"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"` + titleSys + `"}],"messages":[{"role":"user","content":"hello"}]}`
		resp := e.post(t, "/v1/messages", body,
			"User-Agent", "claude-cli/2.1.334 (external, cli)",
			"X-App", "cli")
		read(t, resp)
		if resp.StatusCode != http.StatusOK || len(e.seen) != 1 {
			t.Fatalf("got %d, upstream calls = %d", resp.StatusCode, len(e.seen))
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"a1 200 completed"}) {
			t.Errorf("rows = %q", rows)
		}
	})

	t.Run("health probe still answered locally without overlap", func(t *testing.T) {
		e := newGatedEnv(t)
		resp := e.post(t, "/v1/messages", `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"."}]}`,
			"User-Agent", "Claude/18.35363.2")
		read(t, resp)
		if resp.StatusCode != http.StatusOK || len(e.seen) != 0 {
			t.Fatalf("got %d, upstream calls = %d", resp.StatusCode, len(e.seen))
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"200 probe"}) {
			t.Errorf("rows = %q", rows)
		}
	})

	t.Run("model outside key rules still 404s", func(t *testing.T) {
		e := newGatedEnv(t)
		secret, _, err := e.keys.Create(context.Background(), "restricted", 0, []string{"codex"}, false, "")
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, e.router.URL+"/v1/messages",
			strings.NewReader(`{"model":"claude-x","max_tokens":2248,"system":"`+titleSys+`","messages":[{"role":"user","content":"hello"}]}`))
		req.Header.Set("X-Api-Key", secret)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body := read(t, resp)
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "not_found_error") {
			t.Fatalf("got %d %s", resp.StatusCode, body)
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"404 rejected model_not_allowed"}) || len(e.seen) != 0 {
			t.Errorf("rows = %q, upstream calls = %d", rows, len(e.seen))
		}
	})

	t.Run("count_tokens with title body still hits gate", func(t *testing.T) {
		e := newGatedEnv(t)
		body := `{"model":"claude-x","max_tokens":2248,"system":"` + titleSys + `","messages":[{"role":"user","content":"hello"}]}`
		resp := e.post(t, "/v1/messages/count_tokens", body, "User-Agent", "Claude/18.35363.2")
		read(t, resp)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", resp.StatusCode)
		}
		if rows := e.rows(t); !slices.Equal(rows, []string{"403 rejected client_not_allowed"}) {
			t.Errorf("rows = %q", rows)
		}
	})
}
