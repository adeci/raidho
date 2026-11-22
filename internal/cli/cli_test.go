package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/catalog"
	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/live"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
	"github.com/adeci/raidho/internal/web"
)

var now = time.Date(2026, 11, 22, 12, 0, 0, 0, time.Local)

// Fixtures use the API's own response types, so a shape change on either
// side breaks these tests.
var fixtures = map[string]any{
	"GET /api/overview": web.OverviewResponse{
		Now: now, Hostname: "raidho.test", InFlight: 2, PeakInFlight: 6,
		Overview: ledger.Overview{
			Today:       ledger.Totals{Requests: 3184, Attempts: 3301, Sessions: 41, Input: 1000, CacheRead: 9000, Output: 500, CostMicros: 212_400_000, Unpriced: 3, Failed: 4},
			TodayEvents: ledger.Events{Overloaded: 2, Quota: 1},
			Month:       ledger.Totals{Attempts: 114918, Input: 2e6, CacheRead: 3e9, Output: 8e6, CostMicros: 3_906_000_000},
			Last60s:     ledger.Totals{Attempts: 5, Input: 600, Output: 40},
		},
		Accounts: web.AccountCounts{Total: 2, Healthy: 1, Cooling: 1},
		Prices:   prices.Status{FetchedAt: now.Add(-12 * time.Minute), Models: 9},
		Catalog:  []catalog.Status{{Upstream: "claude", Models: 4, RefreshedAt: now.Add(-time.Hour)}},
	},
	"GET /api/accounts": web.AccountsResponse{Now: now, Accounts: []web.Account{
		{View: pool.View{
			Key: pool.Key{Upstream: "claude", Account: 3}, Kind: upstream.KindClaude, Alias: "work", Plan: "max",
			State: pool.Cooling, CoolingUntil: now.Add(90 * time.Minute), InFlight: 1, Sessions: 5,
			Quota: &upstream.Quota{ObservedAt: now.Add(-time.Minute), Windows: []upstream.Window{
				{Name: "5h", Used: 1, ResetsAt: now.Add(90 * time.Minute), Shared: true},
				{Name: "7d", Used: 0.25, ResetsAt: now.Add(61 * time.Hour), Shared: true},
			}},
		}, Month: ledger.Totals{Attempts: 41210, Input: 1e6, CacheRead: 1.3e9, Output: 3.1e6, CostMicros: 1_840_000_000}},
		{View: pool.View{Key: pool.Key{Upstream: "local"}, Kind: upstream.KindStatic, Alias: "local", State: pool.Healthy}, Auth: "none"},
	}},
	"GET /api/keys": web.KeysResponse{Now: now, Keys: []web.KeyInfo{
		{
			Key:        keys.Key{ID: 1, Name: "ci", CreatedAt: time.Date(2026, 11, 20, 9, 30, 0, 0, time.Local), Cap: 16, Allow: []string{"claude/*", "unlid/glm-*"}, InFlight: 1},
			LastUsedAt: now.Add(-5 * time.Minute),
			Today:      ledger.Totals{Requests: 12, CostMicros: 1_500_000},
			Month:      ledger.Totals{Requests: 340, CostMicros: 41_000_000, Unpriced: 2},
		},
		{Key: keys.Key{ID: 2, Name: "old", CreatedAt: time.Date(2026, 10, 1, 8, 0, 0, 0, time.Local), RevokedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.Local), Cap: 4, Allow: []string{"*"}}},
	}},
	"GET /api/usage": web.UsageResponse{
		Now: now, Since: now.Add(-7 * 24 * time.Hour), Until: now, By: "model",
		Groups: []ledger.Group{
			{Label: "claude-opus-5-5", Totals: ledger.Totals{Requests: 10, Attempts: 11, Input: 2000, Output: 300, CostMicros: 4_200_000}},
			{Label: "api/o9-preview", Totals: ledger.Totals{Requests: 16, Attempts: 16, Input: 900, Output: 40, Unpriced: 16}},
			{Label: "local/qwen3", Totals: ledger.Totals{Requests: 3, Attempts: 3, Input: 700, Output: 90}},
		},
		Total: ledger.Totals{Requests: 10, Attempts: 11, Input: 2000, Output: 300, CostMicros: 4_200_000},
	},
	"GET /api/requests": web.RequestsResponse{Now: now, NextBefore: 41, Attempts: []ledger.Attempt{
		{
			ID: 42, RequestID: "0123456789abcdef", TS: now, Key: "ci", Route: "messages", Upstream: "claude", Account: "work",
			Model: "claude-opus-5-5", Status: 200, Outcome: "completed", Duration: 4100, TTFT: new(int64(900)), Sticky: "bound",
			Tokens: usage.Tokens{Input: new(int64(1200)), CacheRead: new(int64(80000)), Output: new(int64(950))}, CostMicros: new(int64(61_000)),
		},
		{ID: 41, RequestID: "fedcba9876543210", TS: now, Key: "ci", Route: "chat", Status: 429, Outcome: "rejected", ErrorCode: "pool_saturated"},
	}},
	"GET /api/models": web.ModelsResponse{Now: now, Models: []web.Model{
		{
			Entry: catalog.Entry{
				ID: "claude-opus-5-5", ContextWindow: new(int64(1_000_000)),
				Price: &prices.Rates{Input: 4, Output: 20, CacheRead: 0.4, CacheWrite: 5},
			},
			Upstream: "claude", Kind: upstream.KindClaude, Today: ledger.Totals{Requests: 7, CostMicros: 900_000},
		},
		{Entry: catalog.Entry{ID: "local/qwen3", Price: &prices.Rates{}}, Upstream: "local", Kind: upstream.KindStatic},
		{Entry: catalog.Entry{ID: "codex-auto-review", Hidden: true}, Upstream: "codex", Kind: upstream.KindCodex},
	}},
	"GET /api/upstreams": web.UpstreamsResponse{Upstreams: []web.Upstream{
		{Name: "groq", BaseURL: "https://api.groq.com/openai", Auth: "bearer", HasKey: true, Formats: []upstream.Format{upstream.Chat}, PriceProvider: "groq"},
	}},
	"GET /api/prices": web.PricesResponse{Status: prices.Status{FetchedAt: now, Models: 1}, Prices: map[string]prices.Price{
		"anthropic/claude-opus-5-5": {Rates: prices.Rates{Input: 4, Output: 20}, Tiers: []prices.Tier{{Size: 200_000, Rates: prices.Rates{Input: 8, Output: 30}}}},
	}},
	"POST /api/admin/keys":               web.CreateKeyResponse{Key: keys.Key{Name: "ci", Cap: 4, Allow: []string{"claude/*"}}, Secret: "raidho_" + strings.Repeat("ab", 32)},
	"POST /api/admin/keys/ci/revoke":     nil,
	"POST /api/admin/keys/ci/cap":        nil,
	"POST /api/admin/keys/ci/allow":      nil,
	"POST /api/admin/accounts/3/enable":  nil,
	"POST /api/admin/accounts/3/alias":   nil,
	"DELETE /api/admin/upstreams/groq":   nil,
	"POST /api/admin/upstreams":          web.UpstreamResponse{Upstream: web.Upstream{Name: "groq"}, Models: 12},
	"POST /api/admin/models/refresh":     web.RefreshModelsResponse{Catalog: []catalog.Status{{Upstream: "claude", Models: 4}}, Error: "groq: 503"},
	"POST /api/admin/accounts/3/relogin": web.LoginResponse{LoginID: "relog", Kind: "claude", URL: "https://claude.test/authorize"},
}

type seen struct {
	method, path, auth string
	query              map[string]string
	body               map[string]any
}

// fake serves fixtures by "METHOD /path", plus handlers for cases that need
// more than one answer.
type fake struct {
	mu       sync.Mutex
	seen     []seen
	handlers map[string]http.HandlerFunc
}

func newFake(t *testing.T, handlers map[string]http.HandlerFunc) (*httptest.Server, *fake) {
	f := &fake{handlers: handlers}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := seen{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), query: map[string]string{}}
		for k := range r.URL.Query() {
			s.query[k] = r.URL.Query().Get(k)
		}
		data, _ := io.ReadAll(r.Body)
		json.Unmarshal(data, &s.body)
		f.mu.Lock()
		f.seen = append(f.seen, s)
		f.mu.Unlock()
		route := r.Method + " " + r.URL.Path
		if h := handlers[route]; h != nil {
			h(w, r)
			return
		}
		v, ok := fixtures[route]
		switch {
		case !ok:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"error":"no route %s"}`, route)
		case v == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			json.NewEncoder(w).Encode(v)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, f
}

func (f *fake) requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.seen)
}

type result struct {
	code        int
	out, errOut string
}

func runCLI(ctx context.Context, url, token, stdin string, args ...string) result {
	var out, errOut bytes.Buffer
	env := map[string]string{"RAIDHO_URL": url, "RAIDHO_ADMIN_TOKEN": token}
	code := run(ctx, args, strings.NewReader(stdin), &out, &errOut, func(k string) string { return env[k] })
	return result{code, out.String(), errOut.String()}
}

func errorWith(status int, msg string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":%q}`, msg)
	}
}

func TestCommands(t *testing.T) {
	retryDelay = time.Millisecond
	tests := []struct {
		name     string
		args     []string
		token    string
		stdin    string
		handlers map[string]http.HandlerFunc
		code     int
		out      []string // substrings of stdout
		errOut   []string // substrings of stderr
		calls    []string // "METHOD /path" in order
		check    func(t *testing.T, reqs []seen)
	}{
		{name: "top help", args: []string{"--help"}, out: []string{"Commands that read", "keys create NAME", "Exit status"}},
		{name: "no command", code: exitUsage, errOut: []string{"Usage:"}},
		{name: "unknown command", args: []string{"frobnicate"}, code: exitUsage, errOut: []string{`unknown command "frobnicate"`}},
		{name: "unknown verb", args: []string{"keys", "frob"}, code: exitUsage, errOut: []string{`unexpected argument "frob"`}},
		{name: "help verb", args: []string{"help", "keys", "create"}, out: []string{"raidho keys create NAME [--cap N]", "shown this once"}},
		{name: "noun help lists verbs", args: []string{"accounts", "--help"}, out: []string{"Subcommands:", "accounts relogin ID", "QUOTA LEFT"}},
		{name: "bad flag", args: []string{"usage", "--frob"}, code: exitUsage, errOut: []string{"flag provided but not defined", "raidho usage --help"}},
		{name: "missing argument", args: []string{"keys", "create"}, token: "tok", code: exitUsage, errOut: []string{"want 1 argument(s) (NAME), got 0"}},
		{name: "admin without token", args: []string{"keys", "create", "ci"}, code: exitUsage, errOut: []string{"set RAIDHO_ADMIN_TOKEN"}},
		{
			name: "status", args: []string{"status"},
			out: []string{
				"(raidho.test)", "in flight 2 (peak 6 today)", "requests today 3,184 (3,301 attempts)", "90% of the prompt from cache",
				"cost today $212.40 (+3 unpriced rows)", "month $3,906", "healthy 1/2 (1 cooling)", "4 failed · 2 overloaded · 1 quota",
				"work", "cooling 1h 30m", "5h 0% (1h 30m), 7d 75% (2d 13h)", "41,210", "1.30B/3.1M", "$1,840",
				"local", "static", "prices: models.dev 12m 00s ago", "claude 4 models",
			},
			calls: []string{"GET /api/overview", "GET /api/accounts"},
		},
		{
			name: "status json", args: []string{"status", "--json"},
			out: []string{`{"accounts":{"now":`, `"overview":{"now":`},
		},
		{
			name: "keys", args: []string{"keys"},
			out: []string{"NAME", "ci    active", "claude/*,unlid/glm-*", "all", "16", "2026-11-20 09:30", "5m 00s ago", "$41.00 +2 unpriced", "revoked 2026-11-01 10:00", "never"},
		},
		{
			name: "keys create", args: []string{"keys", "create", "ci", "--cap", "4", "--allow", "claude"}, token: "tok",
			out: []string{"raidho_abab"}, errOut: []string{"created key ci (in-flight cap 4, models claude/*)"}, calls: []string{"POST /api/admin/keys"},
			check: func(t *testing.T, reqs []seen) {
				if r := reqs[0]; r.auth != "Bearer tok" || r.body["name"] != "ci" || r.body["inflight_cap"] != 4.0 || fmt.Sprint(r.body["allow"]) != "[claude]" {
					t.Errorf("request = %+v", r)
				}
			},
		},
		{
			name: "keys allow", args: []string{"keys", "allow", "ci", "claude,unlid/glm-*"}, token: "tok",
			out: []string{"key ci: models claude,unlid/glm-*"}, calls: []string{"POST /api/admin/keys/ci/allow"},
			check: func(t *testing.T, reqs []seen) {
				if fmt.Sprint(reqs[0].body["allow"]) != "[claude unlid/glm-*]" {
					t.Errorf("body = %v", reqs[0].body)
				}
			},
		},
		{name: "keys revoke", args: []string{"keys", "revoke", "ci"}, token: "tok", out: []string{"revoked key ci"}, calls: []string{"POST /api/admin/keys/ci/revoke"}},
		{
			name: "keys revoke error", args: []string{"keys", "revoke", "ci"}, token: "tok",
			handlers: map[string]http.HandlerFunc{"POST /api/admin/keys/ci/revoke": errorWith(404, `no active key "ci"`)},
			code:     exitError, errOut: []string{`raidho keys revoke: no active key "ci"`},
		},
		{
			name: "keys cap", args: []string{"keys", "cap", "ci", "8"}, token: "tok", out: []string{"key ci: in-flight cap 8"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["inflight_cap"] != 8.0 {
					t.Errorf("body = %v", reqs[0].body)
				}
			},
		},
		{name: "keys cap not a number", args: []string{"keys", "cap", "ci", "many"}, token: "tok", code: exitUsage, errOut: []string{`cap "many": want a number`}},
		{
			name: "unauthorized", args: []string{"keys", "revoke", "ci"}, token: "wrong",
			handlers: map[string]http.HandlerFunc{"POST /api/admin/keys/ci/revoke": errorWith(401, "admin login required")},
			code:     exitError, errOut: []string{"admin login required (check RAIDHO_ADMIN_TOKEN)"},
		},
		{
			name: "usage", args: []string{"usage", "--since", "7d", "--by", "model", "--key", "ci"},
			out: []string{"usage by model", "MODEL", "claude-opus-5-5", "$4.20", "api/o9-preview", "  - +16 unpriced", "local/qwen3", "$0", "total"},
			check: func(t *testing.T, reqs []seen) {
				q := reqs[0].query
				if q["since"] != "7d" || q["by"] != "model" || q["key"] != "ci" || len(q) != 3 {
					t.Errorf("query = %v", q)
				}
			},
		},
		{
			name: "usage bad since", args: []string{"usage", "--since", "soon"},
			handlers: map[string]http.HandlerFunc{"GET /api/usage": errorWith(400, `since "soon": want a duration like 1h or 7d`)},
			code:     exitError, errOut: []string{`since "soon": want a duration`},
		},
		{
			name: "requests", args: []string{"requests", "--limit", "2", "--account", "work"},
			out: []string{"01234567", "claude › work", "200 completed", "900ms", "4.1s", "80k", "$0.061", "router", "429 rejected pool_saturated", "more: --before 41"},
			check: func(t *testing.T, reqs []seen) {
				if q := reqs[0].query; q["limit"] != "2" || q["account"] != "work" {
					t.Errorf("query = %v", q)
				}
			},
		},
		{name: "models", args: []string{"models"}, out: []string{"claude-opus-5-5", "1.0M", "$4", "$20", "$0.4", "local/qwen3", "free", "codex-auto-review (hidden)"}},
		{
			name: "models refresh error", args: []string{"models", "refresh"}, token: "tok",
			out: []string{"UPSTREAM", "claude"}, code: exitError, errOut: []string{"groq: 503"},
		},
		{name: "prices", args: []string{"prices"}, out: []string{"prices: 1 models from models.dev", "anthropic/claude-opus-5-5", ">200k: $8/$30"}},
		{name: "upstreams", args: []string{"upstreams"}, out: []string{"groq", "https://api.groq.com/openai", "stored", "chat"}},
		{
			name: "upstreams add", args: []string{"upstreams", "add", "groq", "--url", "https://api.groq.com/openai", "--formats", "chat,responses", "--price-provider", "groq"},
			token: "tok", stdin: "sk-secret\n", out: []string{"added upstream groq: 12 models"},
			check: func(t *testing.T, reqs []seen) {
				b := reqs[0].body
				if b["name"] != "groq" || b["base_url"] != "https://api.groq.com/openai" || b["auth"] != "bearer" || b["api_key"] != "sk-secret" ||
					fmt.Sprint(b["formats"]) != "[chat responses]" || b["price_provider"] != "groq" {
					t.Errorf("body = %v", b)
				}
			},
		},
		{
			name: "upstreams add local", args: []string{"upstreams", "add", "groq", "--url", "http://127.0.0.1:8080", "--auth", "none"}, token: "tok",
			check: func(t *testing.T, reqs []seen) {
				if b := reqs[0].body; b["api_key"] != "" || b["auth"] != "none" || fmt.Sprint(b["formats"]) != "[chat]" {
					t.Errorf("body = %v", b)
				}
			},
		},
		{name: "upstreams add without key", args: []string{"upstreams", "add", "groq", "--url", "https://x"}, token: "tok", code: exitUsage, errOut: []string{"no API key on stdin"}},
		{name: "upstreams add without url", args: []string{"upstreams", "add", "groq"}, token: "tok", code: exitUsage, errOut: []string{"--url is required"}},
		{name: "upstreams remove", args: []string{"upstreams", "remove", "groq"}, token: "tok", out: []string{"removed upstream groq"}, calls: []string{"DELETE /api/admin/upstreams/groq"}},
		{
			name: "accounts enable by alias", args: []string{"accounts", "enable", "work"}, token: "tok", out: []string{"account work: enabled"},
			calls: []string{"GET /api/accounts", "POST /api/admin/accounts/3/enable"},
		},
		{name: "accounts enable unknown", args: []string{"accounts", "enable", "nobody"}, token: "tok", code: exitError, errOut: []string{`no account with id or alias "nobody"`}},
		{
			name: "accounts alias by id", args: []string{"accounts", "alias", "3", "home"}, token: "tok", calls: []string{"POST /api/admin/accounts/3/alias"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["alias"] != "home" {
					t.Errorf("body = %v", reqs[0].body)
				}
			},
		},
		{
			name: "accounts add claude", args: []string{"accounts", "add", "claude", "--alias", "home"}, token: "tok", stdin: "abc#def\n",
			handlers: map[string]http.HandlerFunc{
				"POST /api/admin/logins": func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(web.LoginResponse{LoginID: "l1", Kind: "claude", URL: "https://claude.test/authorize?x=1", ExpiresAt: now})
				},
				"POST /api/admin/logins/l1": enrolled("home"),
			},
			out: []string{"enrolled claude home (id 7, home@example.com, plan max)"}, errOut: []string{"https://claude.test/authorize?x=1", "code#state"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["kind"] != "claude" || reqs[0].body["alias"] != "home" || reqs[1].body["code"] != "abc#def" {
					t.Errorf("requests = %+v", reqs)
				}
			},
		},
		{
			name: "accounts add claude without code", args: []string{"accounts", "add", "claude"}, token: "tok",
			handlers: map[string]http.HandlerFunc{"POST /api/admin/logins": func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(web.LoginResponse{LoginID: "l1", Kind: "claude", URL: "https://claude.test/authorize"})
			}},
			code: exitError, errOut: []string{"no code#state on stdin"},
		},
		{
			name: "accounts add codex waits", args: []string{"accounts", "add", "codex"}, token: "tok",
			handlers: map[string]http.HandlerFunc{
				"POST /api/admin/logins": func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(web.LoginResponse{LoginID: "d1", Kind: "codex", URL: "https://auth.test/device", UserCode: "ABCD-EFGH", ExpiresAt: time.Now().Add(time.Hour)})
				},
				"POST /api/admin/logins/d1": cutThenEnroll(),
			},
			out: []string{"enrolled codex codex-1"}, errOut: []string{"https://auth.test/device", "ABCD-EFGH", "Waiting"},
			calls: []string{"POST /api/admin/logins", "POST /api/admin/logins/d1", "POST /api/admin/logins/d1"},
		},
		{
			name: "accounts add codex refused", args: []string{"accounts", "add", "codex"}, token: "tok",
			handlers: map[string]http.HandlerFunc{
				"POST /api/admin/logins": func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(web.LoginResponse{LoginID: "d1", Kind: "codex", URL: "https://auth.test/device", UserCode: "X", ExpiresAt: time.Now().Add(time.Hour)})
				},
				"POST /api/admin/logins/d1": errorWith(502, "finish login: access denied"),
			},
			code: exitError, errOut: []string{"finish login: access denied"},
		},
		{
			name: "accounts relogin", args: []string{"accounts", "relogin", "3"}, token: "tok", stdin: "c#s\n",
			handlers: map[string]http.HandlerFunc{"POST /api/admin/logins/relog": enrolled("work")},
			out:      []string{"enrolled claude work"}, calls: []string{"POST /api/admin/accounts/3/relogin", "POST /api/admin/logins/relog"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, f := newFake(t, tt.handlers)
			res := runCLI(context.Background(), srv.URL, tt.token, tt.stdin, tt.args...)
			if res.code != tt.code {
				t.Errorf("exit code = %d, want %d\nstdout:\n%s\nstderr:\n%s", res.code, tt.code, res.out, res.errOut)
			}
			for _, s := range tt.out {
				if !strings.Contains(res.out, s) {
					t.Errorf("stdout lacks %q:\n%s", s, res.out)
				}
			}
			for _, s := range tt.errOut {
				if !strings.Contains(res.errOut, s) {
					t.Errorf("stderr lacks %q:\n%s", s, res.errOut)
				}
			}
			reqs := f.requests()
			if tt.calls != nil {
				var got []string
				for _, r := range reqs {
					got = append(got, r.method+" "+r.path)
				}
				if !slices.Equal(got, tt.calls) {
					t.Errorf("calls = %q, want %q", got, tt.calls)
				}
			}
			if tt.check != nil && !t.Failed() {
				tt.check(t, reqs)
			}
		})
	}
}

func enrolled(alias string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := web.AdminAccount{Label: alias + "@example.com", Account: web.Account{View: pool.View{
			Key: pool.Key{Upstream: "claude", Account: 7}, Kind: upstream.KindClaude, Alias: alias, Plan: "max",
		}}}
		json.NewEncoder(w).Encode(web.AccountResponse{Account: a})
	}
}

// cutThenEnroll answers the first device-code poll as a proxy that gave up
// waiting would, and enrolls on the second.
func cutThenEnroll() http.HandlerFunc {
	var calls int
	return func(w http.ResponseWriter, r *http.Request) {
		if calls++; calls == 1 {
			w.WriteHeader(http.StatusGatewayTimeout)
			io.WriteString(w, "<html>504 Gateway Time-out</html>")
			return
		}
		a := web.AdminAccount{Account: web.Account{View: pool.View{Key: pool.Key{Upstream: "codex", Account: 8}, Kind: upstream.KindCodex, Alias: "codex-1"}}}
		json.NewEncoder(w).Encode(web.AccountResponse{Account: a})
	}
}

func TestJSONIsTheServersAnswer(t *testing.T) {
	srv, _ := newFake(t, nil)
	for _, route := range []string{"keys", "accounts", "models", "upstreams", "prices", "usage", "requests"} {
		res := runCLI(context.Background(), srv.URL, "", "", route, "--json")
		want, _ := json.Marshal(fixtures["GET /api/"+route])
		if res.code != exitOK || strings.TrimSpace(res.out) != string(want) {
			t.Errorf("%s --json: code %d\n got %s\nwant %s", route, res.code, res.out, want)
		}
	}
}

func TestUnreachableServer(t *testing.T) {
	res := runCLI(context.Background(), "http://127.0.0.1:1", "", "", "status")
	if res.code != exitError || !strings.Contains(res.errOut, "cannot reach http://127.0.0.1:1") {
		t.Errorf("code %d, stderr %q", res.code, res.errOut)
	}
	srv, f := newFake(t, nil)
	res = runCLI(context.Background(), "http://127.0.0.1:1", "", "", "keys", "--url", srv.URL)
	if res.code != exitOK || len(f.requests()) != 1 {
		t.Errorf("--url should win over RAIDHO_URL: code %d, stderr %q", res.code, res.errOut)
	}
}

func TestTableAlignment(t *testing.T) {
	var b bytes.Buffer
	tb := (&table{}).text("NAME").nums("COUNT", "COST")
	tb.add("a-long-name", "7", "$1.50")
	tb.add("b", "12,345", "$0")
	tb.write(&b)
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	want := []string{
		"NAME          COUNT   COST",
		"a-long-name       7  $1.50",
		"b            12,345     $0",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("table:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestHelpEveryCommand(t *testing.T) {
	for _, c := range commands {
		args := append(strings.Fields(c.path), "--help")
		res := runCLI(context.Background(), "http://127.0.0.1:1", "", "", args...)
		if res.code != exitOK || !strings.Contains(res.out, c.summary) || !strings.Contains(res.out, "Flags:") {
			t.Errorf("%s --help: code %d\n%s", c.path, res.code, res.out)
		}
		flagSet(c, &opts{}).VisitAll(func(f *flag.Flag) {
			name, _ := flag.UnquoteUsage(f)
			if name == "string" || name == "int" || name == "value" {
				t.Errorf("%s --%s: usage needs a `NAME` for its value", c.path, f.Name)
			}
		})
	}
}

func TestLive(t *testing.T) {
	reconnectDelay = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entry := func(id int64, inFlight bool) live.Entry {
		e := live.Entry{ID: id, TS: now, Key: "ci", Client: "claude-cli/2.1.3", Model: "claude-opus-5-5", Upstream: "claude", Account: "work", Sticky: "bound", Stream: true, InFlight: inFlight}
		if !inFlight {
			e.Status, e.Outcome, e.DurationMS = 200, "completed", 4100
			e.Tokens = usage.Tokens{Input: new(int64(1000)), CacheRead: new(int64(9000)), Output: new(int64(120))}
			e.CostMicros = new(int64(12_300))
		}
		return e
	}
	var connections int
	handlers := map[string]http.HandlerFunc{"GET /api/live": func(w http.ResponseWriter, r *http.Request) {
		if connections++; connections > 1 {
			cancel() // the test ends at the reconnect
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(event string, v any) {
			data, _ := json.Marshal(v)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		}
		send("snapshot", web.LiveSnapshot{Now: now, InFlight: []live.Entry{entry(3, true)}, Recent: []live.Entry{entry(1, false), entry(2, false)}})
		io.WriteString(w, ": keepalive\n\n")
		send("start", entry(4, true))
		send("output", entry(4, true)) // no line of its own
		send("end", entry(3, false))
	}}
	for _, mode := range []string{"text", "json"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel = context.WithCancel(context.Background())
			connections = 0
			srv, _ := newFake(t, handlers)
			args := []string{"live", "--last", "1"}
			if mode == "json" {
				args = append(args, "--json")
			}
			res := runCLI(ctx, srv.URL, "", "", args...)
			if res.code != exitOK {
				t.Fatalf("exit code %d, stderr %q", res.code, res.errOut)
			}
			lines := strings.Split(strings.TrimSpace(res.out), "\n")
			if mode == "json" {
				var events []string
				for _, l := range lines {
					var ev struct {
						Event string          `json:"event"`
						Data  json.RawMessage `json:"data"`
					}
					if err := json.Unmarshal([]byte(l), &ev); err != nil {
						t.Fatalf("line %q: %v", l, err)
					}
					events = append(events, ev.Event)
				}
				if !slices.Equal(events, []string{"snapshot", "start", "output", "end"}) {
					t.Errorf("events = %q", events)
				}
				return
			}
			if len(lines) != 4 {
				t.Fatalf("want 4 lines (1 recent, 1 in flight, start, end), got:\n%s", res.out)
			}
			for i, want := range [][]string{
				{"end", "ci", "claude-cli/2.1.3", "claude-opus-5-5", "claude › work", "bound", "200 completed", "10k in (90% cache)", "120 out", "$0.012", "4.1s"},
				{"run", "streaming"},
				{"start", "streaming"},
				{"end", "200 completed"},
			} {
				for _, s := range want {
					if !strings.Contains(lines[i], s) {
						t.Errorf("line %d lacks %q: %q", i, s, lines[i])
					}
				}
			}
			if !strings.Contains(res.errOut, "reconnecting") {
				t.Errorf("stderr = %q, want a reconnect note", res.errOut)
			}
		})
	}
}

func TestLiveRefused(t *testing.T) {
	srv, _ := newFake(t, map[string]http.HandlerFunc{"GET /api/live": errorWith(503, "live feed unavailable")})
	res := runCLI(context.Background(), srv.URL, "", "", "live")
	if res.code != exitError || !strings.Contains(res.errOut, "live feed unavailable") {
		t.Errorf("code %d, stderr %q", res.code, res.errOut)
	}
}
