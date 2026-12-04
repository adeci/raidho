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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/capture"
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
	"GET /api/prices": web.PricesResponse{Now: now, Status: prices.Status{FetchedAt: now.Add(-15 * time.Minute), Models: 1}, Prices: map[string]prices.Price{
		"anthropic/claude-opus-5-5": {Rates: prices.Rates{Input: 4, Output: 20}, Tiers: []prices.Tier{{Size: 200_000, Rates: prices.Rates{Input: 8, Output: 30}}}},
	}},
	"GET /api/admin/accounts": web.AdminAccountsResponse{Now: now, Accounts: []web.AdminAccount{
		{
			Label: "work@example.com",
			Account: web.Account{View: pool.View{
				Key: pool.Key{Upstream: "claude", Account: 3}, Kind: upstream.KindClaude, Alias: "work", Plan: "max", State: pool.Healthy,
			}},
		},
		{
			Account: web.Account{View: pool.View{Key: pool.Key{Upstream: "local"}, Kind: upstream.KindStatic, Alias: "local", State: pool.Healthy}, Auth: "none"},
		},
	}},
	"GET /api/admin/keys": web.AdminKeysResponse{Now: now, Keys: []web.AdminKey{
		{
			KeyInfo: web.KeyInfo{
				Key:        keys.Key{ID: 1, Name: "ci", CreatedAt: time.Date(2026, 11, 20, 9, 30, 0, 0, time.Local), Cap: 16, Allow: []string{"claude/*", "unlid/glm-*"}, InFlight: 1},
				LastUsedAt: now.Add(-5 * time.Minute),
				Today:      ledger.Totals{Requests: 12, CostMicros: 1_500_000},
				Month:      ledger.Totals{Requests: 340, CostMicros: 41_000_000, Unpriced: 2},
			},
			Capture: true,
			Scrub:   "redact",
		},
		{
			KeyInfo: web.KeyInfo{
				Key: keys.Key{ID: 2, Name: "old", CreatedAt: time.Date(2026, 10, 1, 8, 0, 0, 0, time.Local), RevokedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.Local), Cap: 4, Allow: []string{"*"}},
			},
		},
	}},
	"POST /api/admin/keys": web.CreateKeyResponse{
		Key:    web.AdminKey{KeyInfo: web.KeyInfo{Key: keys.Key{Name: "ci", Cap: 4, Allow: []string{"claude/*"}}}, Scrub: "off"},
		Secret: "raidho_" + strings.Repeat("ab", 32),
	},
	"POST /api/admin/keys/ci/revoke":  nil,
	"POST /api/admin/keys/ci/cap":     nil,
	"POST /api/admin/keys/ci/allow":   nil,
	"POST /api/admin/keys/ci/capture": web.AdminKeyResponse{Key: web.AdminKey{KeyInfo: web.KeyInfo{Key: keys.Key{Name: "ci", Cap: 16, Allow: []string{"*"}}}, Capture: true, Scrub: "off"}},
	"POST /api/admin/keys/ci/scrub":   web.AdminKeyResponse{Key: web.AdminKey{KeyInfo: web.KeyInfo{Key: keys.Key{Name: "ci", Cap: 16, Allow: []string{"*"}}}, Scrub: "block"}},
	"POST /api/admin/keys/ci/color":   web.AdminKeyResponse{Key: web.AdminKey{KeyInfo: web.KeyInfo{Key: keys.Key{Name: "ci", Cap: 16, Allow: []string{"*"}, Color: "#d8734f"}}}},
	"GET /api/admin/captures": web.CapturesResponse{
		NextBefore: 41,
		Captures: []capture.Summary{
			{
				ID: 42, TS: now, RequestID: "0123456789abcdef", KeyID: 1, KeyName: "ci",
				Route: "messages", Format: "messages", Model: "claude-opus-5-5", Upstream: "claude", Account: "work",
				StickyKey: "sess-1", Stream: true, Status: 200, Outcome: "completed",
				TTFTMS: 900, DurationMS: 4100, InTok: 1200, CacheReadTok: 80000, CacheWriteTok: 500, OutTok: 950,
				CostMicros: 61_000, ReqRawBytes: 4096, RespRawBytes: 8192,
			},
		},
	},
	"GET /api/admin/captures/42": web.CaptureResponse{
		Capture: capture.Record{
			Summary: capture.Summary{
				ID: 42, TS: now, RequestID: "0123456789abcdef", KeyID: 1, KeyName: "ci",
				Route: "messages", Format: "messages", Model: "claude-opus-5-5", Upstream: "claude", Account: "work",
				StickyKey: "sess-1", Stream: true, Status: 200, Outcome: "completed",
				TTFTMS: 900, DurationMS: 4100, InTok: 1200, CacheReadTok: 80000, CacheWriteTok: 500, OutTok: 950,
				CostMicros: 61_000, ReqRawBytes: 4096, RespRawBytes: 8192,
			},
			Request:     json.RawMessage(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"<system-reminder>hi</system-reminder>"}]}`),
			Response:    json.RawMessage(`{"id":"msg_1","content":[{"type":"text","text":"hello"}]}`),
			RawResponse: "event: message_stop\ndata: {}\n\n",
		},
	},
	"GET /api/admin/captures/req-multi": web.RequestCapturesResponse{
		RequestID: "req-multi",
		Captures: []capture.Record{
			{Summary: capture.Summary{ID: 10, TS: now, RequestID: "req-multi", KeyName: "ci", Model: "claude-opus-5-5", Upstream: "claude", Account: "a1", Status: 503, Outcome: "failed", ErrorCode: "overloaded"}},
			{Summary: capture.Summary{ID: 11, TS: now, RequestID: "req-multi", KeyName: "ci", Model: "claude-opus-5-5", Upstream: "claude", Account: "a2", Status: 200, Outcome: "completed"}},
		},
	},
	"GET /api/admin/captures/stats": capture.Stats{
		Captures: 42, Blobs: 120, RawBytes: 10 << 20, StoredBytes: 1 << 20, DBBytes: 2 << 20,
		OldestAt: now.Add(-24 * time.Hour), NewestAt: now, Dropped: 3,
	},
	"POST /api/admin/captures/prune": capture.PruneResult{
		CapturesDeleted: 5, BlobsDeleted: 12, BytesBefore: 4 << 20, BytesAfter: 2 << 20,
	},
	"POST /api/admin/accounts/3/enable":  nil,
	"POST /api/admin/accounts/3/alias":   nil,
	"DELETE /api/admin/upstreams/groq":   nil,
	"POST /api/admin/upstreams":          web.UpstreamResponse{Upstream: web.Upstream{Name: "groq"}, Models: 12},
	"PUT /api/admin/upstreams/groq":      web.UpstreamResponse{Upstream: web.Upstream{Name: "groq"}, Models: 14},
	"POST /api/admin/models/refresh":     web.RefreshModelsResponse{Now: now, Catalog: []catalog.Status{{Upstream: "claude", Models: 4, RefreshedAt: now.Add(-3 * time.Minute)}}, Error: "groq: 503"},
	"POST /api/admin/prices/refresh":     web.RefreshPricesResponse{Now: now, Status: prices.Status{FetchedAt: now.Add(-2 * time.Minute), Models: 7}, Repriced: 5},
	"POST /api/admin/accounts/3/relogin": web.LoginResponse{LoginID: "relog", Kind: "claude", URL: "https://claude.test/authorize"},
	"POST /api/admin/accounts/refresh-quota": web.RefreshQuotasResponse{
		Refreshed: []string{"work", "codex-1"},
		Skipped:   []string{},
	},
	"POST /api/admin/accounts/3/refresh-quota": web.AccountResponse{
		Now: now,
		Account: web.AdminAccount{
			Label: "work@example.com",
			Account: web.Account{View: pool.View{
				Key: pool.Key{Upstream: "claude", Account: 3}, Kind: upstream.KindClaude, Alias: "work", Plan: "max", State: pool.Healthy,
				Quota: &upstream.Quota{ObservedAt: now.Add(-30 * time.Second), Windows: []upstream.Window{{Name: "5h", Used: 0.4, ResetsAt: now.Add(2 * time.Hour)}}},
			}},
		},
	},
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
			enc := json.NewEncoder(w)
			enc.SetEscapeHTML(false)
			enc.Encode(v)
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
			out:   []string{"NAME", "ci    active", "claude/*,unlid/glm-*", "all", "16", "2026-11-20 09:30", "5m 00s ago", "$41.00 +2 unpriced", "revoked 2026-11-01 10:00", "never"},
			calls: []string{"GET /api/keys"},
		},
		{
			name: "keys with token shows capture and scrub", args: []string{"keys"}, token: "tok",
			out:   []string{"CAPTURE", "SCRUB", "ci", "on", "redact", "revoked 2026-11-01 10:00", "-"},
			calls: []string{"GET /api/admin/keys"},
		},
		{
			name: "keys falls back on 401 without --admin", args: []string{"keys"}, token: "bad",
			handlers: map[string]http.HandlerFunc{"GET /api/admin/keys": errorWith(401, "admin login required")},
			out:      []string{"NAME", "ci"},
			calls:    []string{"GET /api/admin/keys", "GET /api/keys"},
		},
		{
			name: "keys --admin requires token", args: []string{"keys", "--admin"},
			code: exitUsage, errOut: []string{"set RAIDHO_ADMIN_TOKEN"},
		},
		{
			name: "keys --admin does not fall back on 401", args: []string{"keys", "--admin"}, token: "bad",
			handlers: map[string]http.HandlerFunc{"GET /api/admin/keys": errorWith(401, "admin login required")},
			code:     exitError, errOut: []string{"admin login required"},
			calls: []string{"GET /api/admin/keys"},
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
			name: "keys create with --capture", args: []string{"keys", "create", "ci", "--capture"}, token: "tok",
			handlers: map[string]http.HandlerFunc{
				"POST /api/admin/keys": func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(web.CreateKeyResponse{
						Key:    web.AdminKey{KeyInfo: web.KeyInfo{Key: keys.Key{Name: "ci", Cap: 16, Allow: []string{"*"}}}, Capture: true},
						Secret: "raidho_" + strings.Repeat("cd", 32),
					})
				},
			},
			out: []string{"raidho_cdcd"}, errOut: []string{"capture on"}, calls: []string{"POST /api/admin/keys"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["capture"] != true {
					t.Errorf("body = %+v", reqs[0].body)
				}
			},
		},
		{
			name: "keys capture on", args: []string{"keys", "capture", "ci", "on"}, token: "tok",
			out: []string{"key ci: capture on"}, calls: []string{"POST /api/admin/keys/ci/capture"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["capture"] != true {
					t.Errorf("body = %+v", reqs[0].body)
				}
			},
		},
		{
			name: "keys capture off", args: []string{"keys", "capture", "ci", "off"}, token: "tok",
			out: []string{"key ci: capture off"}, calls: []string{"POST /api/admin/keys/ci/capture"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["capture"] != false {
					t.Errorf("body = %+v", reqs[0].body)
				}
			},
		},
		{
			name: "keys capture bad value", args: []string{"keys", "capture", "ci", "maybe"}, token: "tok",
			code: exitUsage, errOut: []string{`capture "maybe": want on or off`},
		},
		{
			name: "keys create with --scrub", args: []string{"keys", "create", "ci", "--scrub", "redact"}, token: "tok",
			handlers: map[string]http.HandlerFunc{
				"POST /api/admin/keys": func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(web.CreateKeyResponse{
						Key:    web.AdminKey{KeyInfo: web.KeyInfo{Key: keys.Key{Name: "ci", Cap: 16, Allow: []string{"*"}}}, Scrub: "redact"},
						Secret: "raidho_" + strings.Repeat("ef", 32),
					})
				},
			},
			out: []string{"raidho_efef"}, errOut: []string{"scrub redact"}, calls: []string{"POST /api/admin/keys"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["scrub"] != "redact" {
					t.Errorf("body = %+v", reqs[0].body)
				}
			},
		},
		{
			name: "keys create bad --scrub", args: []string{"keys", "create", "ci", "--scrub", "bogus"}, token: "tok",
			code: exitUsage, errOut: []string{"invalid scrub mode"},
		},
		{
			name: "keys scrub", args: []string{"keys", "scrub", "ci", "block"}, token: "tok",
			out: []string{"key ci: scrub block"}, calls: []string{"POST /api/admin/keys/ci/scrub"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["scrub"] != "block" {
					t.Errorf("body = %+v", reqs[0].body)
				}
			},
		},
		{
			name: "keys scrub bad mode", args: []string{"keys", "scrub", "ci", "audit"}, token: "tok",
			code: exitUsage, errOut: []string{"invalid scrub mode"},
		},
		{
			name: "keys color", args: []string{"keys", "color", "ci", "#D8734F"}, token: "tok",
			out: []string{"key ci: color #d8734f"}, calls: []string{"POST /api/admin/keys/ci/color"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["color"] != "#d8734f" {
					t.Errorf("body = %+v", reqs[0].body)
				}
			},
		},
		{
			name: "keys color auto", args: []string{"keys", "color", "ci", "auto"}, token: "tok",
			out: []string{"key ci: color auto"}, calls: []string{"POST /api/admin/keys/ci/color"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["color"] != "" {
					t.Errorf("body = %+v", reqs[0].body)
				}
			},
		},
		{
			name: "keys color bad", args: []string{"keys", "color", "ci", "magenta"}, token: "tok",
			code: exitUsage, errOut: []string{"want #RRGGBB"},
		},
		{
			name: "requests with --scrubbed", args: []string{"requests", "--scrubbed"},
			calls: []string{"GET /api/requests"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].query["scrubbed"] != "1" {
					t.Errorf("query = %v", reqs[0].query)
				}
			},
		},
		{
			name: "captures requires token", args: []string{"captures", "list"},
			code: exitUsage, errOut: []string{"set RAIDHO_ADMIN_TOKEN"},
		},
		{
			name: "captures list", args: []string{"captures", "list", "--key", "ci", "--session", "sess-1", "--outcome", "completed", "--limit", "10"}, token: "tok",
			out:   []string{"ID", "42", "01234567", "ci", "claude-opus-5-5", "claude › work", "200 completed", "4.1s", "4.0 KB", "8.0 KB", "$0.061", "more: --before 41"},
			calls: []string{"GET /api/admin/captures"},
			check: func(t *testing.T, reqs []seen) {
				q := reqs[0].query
				if q["key"] != "ci" || q["session"] != "sess-1" || q["outcome"] != "completed" || q["limit"] != "10" {
					t.Errorf("query = %v", q)
				}
			},
		},
		{
			name: "captures show numeric with --raw", args: []string{"captures", "show", "42", "--raw"}, token: "tok",
			out:   []string{"capture #42 (request 0123456789abcdef)", "sess-1", "<system-reminder>hi</system-reminder>", "hello", "raw_response:", "event: message_stop"},
			calls: []string{"GET /api/admin/captures/42"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].query["raw"] != "1" {
					t.Errorf("query = %v", reqs[0].query)
				}
			},
		},
		{
			name: "captures show by request_id", args: []string{"captures", "show", "req-multi"}, token: "tok",
			out:   []string{"capture #10 (attempt 1/2, request req-multi)", "503 failed overloaded", "capture #11 (attempt 2/2, request req-multi)", "200 completed"},
			calls: []string{"GET /api/admin/captures/req-multi"},
		},
		{
			name: "captures stats", args: []string{"captures", "stats"}, token: "tok",
			out:   []string{"42 (120 blobs)", "10.0 MB raw", "1.0 MB stored (10.0× dedup)", "2.0 MB", "dropped:   3"},
			calls: []string{"GET /api/admin/captures/stats"},
		},
		{
			name: "captures prune default", args: []string{"captures", "prune"}, token: "tok",
			out:   []string{"pruned 5 capture(s), 12 blob(s) (db 4.0 MB -> 2.0 MB)"},
			calls: []string{"POST /api/admin/captures/prune"},
			check: func(t *testing.T, reqs []seen) {
				if len(reqs[0].body) != 0 {
					t.Errorf("expected empty prune body when flags omitted, got %v", reqs[0].body)
				}
			},
		},
		{
			name: "captures prune explicit flags", args: []string{"captures", "prune", "--days", "30", "--max-gb", "2.5"}, token: "tok",
			out:   []string{"pruned 5 capture(s)"},
			calls: []string{"POST /api/admin/captures/prune"},
			check: func(t *testing.T, reqs []seen) {
				if reqs[0].body["older_than_days"] != 30.0 || reqs[0].body["max_gb"] != 2.5 {
					t.Errorf("body = %v", reqs[0].body)
				}
			},
		},
		{
			name: "captures prune negative days", args: []string{"captures", "prune", "--days", "-1"}, token: "tok",
			code: exitUsage, errOut: []string{"--days must be non-negative"},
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
			out: []string{"UPSTREAM", "claude", "3m 00s ago"}, code: exitError, errOut: []string{"groq: 503"},
		},
		{name: "prices", args: []string{"prices"}, out: []string{"prices: 1 models from models.dev, fetched 15m 00s ago", "anthropic/claude-opus-5-5", ">200k: $8/$30"}},
		{
			name: "prices refresh", args: []string{"prices", "refresh"}, token: "tok",
			out:   []string{"prices: 7 models from models.dev, fetched 2m 00s ago", "repriced 5 ledger rows"},
			calls: []string{"POST /api/admin/prices/refresh"},
		},
		{name: "upstreams", args: []string{"upstreams"}, out: []string{"groq", "https://api.groq.com/openai", "stored", "chat"}},
		{
			name: "upstreams add", args: []string{"upstreams", "add", "groq", "--base-url", "https://api.groq.com/openai", "--formats", "chat,responses", "--price-provider", "groq"},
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
			name: "upstreams add local", args: []string{"upstreams", "add", "groq", "--base-url", "http://127.0.0.1:8080", "--auth", "none"}, token: "tok",
			check: func(t *testing.T, reqs []seen) {
				if b := reqs[0].body; b["api_key"] != "" || b["auth"] != "none" || fmt.Sprint(b["formats"]) != "[chat]" {
					t.Errorf("body = %v", b)
				}
			},
		},
		{name: "upstreams add without key", args: []string{"upstreams", "add", "groq", "--base-url", "https://x"}, token: "tok", code: exitUsage, errOut: []string{"no API key on stdin"}},
		{name: "upstreams add without base-url", args: []string{"upstreams", "add", "groq"}, token: "tok", code: exitUsage, errOut: []string{"--base-url is required"}},
		{
			name: "upstreams edit partial preserves fields", args: []string{"upstreams", "edit", "groq", "--formats", "chat,responses"},
			token: "tok", out: []string{"updated upstream groq: 14 models"},
			calls: []string{"GET /api/upstreams", "PUT /api/admin/upstreams/groq"},
			check: func(t *testing.T, reqs []seen) {
				b := reqs[1].body
				if b["base_url"] != "https://api.groq.com/openai" || b["auth"] != "bearer" || b["api_key"] != "" ||
					fmt.Sprint(b["formats"]) != "[chat responses]" || b["price_provider"] != "groq" {
					t.Errorf("body = %v", b)
				}
			},
		},
		{
			name: "upstreams edit clear price-provider and rotate key", args: []string{"upstreams", "edit", "groq", "--price-provider", "", "--read-key"},
			token: "tok", stdin: "sk-rotated\n", out: []string{"updated upstream groq: 14 models"},
			calls: []string{"GET /api/upstreams", "PUT /api/admin/upstreams/groq"},
			check: func(t *testing.T, reqs []seen) {
				b := reqs[1].body
				if b["api_key"] != "sk-rotated" || b["price_provider"] != "" || b["base_url"] != "https://api.groq.com/openai" {
					t.Errorf("body = %v", b)
				}
			},
		},
		{name: "upstreams edit no flags", args: []string{"upstreams", "edit", "groq"}, token: "tok", code: exitUsage, errOut: []string{"nothing to change"}},
		{name: "upstreams edit read-key with auth none", args: []string{"upstreams", "edit", "groq", "--auth", "none", "--read-key"}, token: "tok", code: exitUsage, errOut: []string{"--read-key cannot be used with --auth none"}},
		{name: "upstreams edit unknown", args: []string{"upstreams", "edit", "missing", "--auth", "none"}, token: "tok", code: exitError, errOut: []string{`no static upstream "missing"`}},
		{name: "upstreams remove", args: []string{"upstreams", "remove", "groq"}, token: "tok", out: []string{"removed upstream groq"}, calls: []string{"DELETE /api/admin/upstreams/groq"}},
		{
			name: "usage with from and to", args: []string{"usage", "--from", "2026-11-01T00:00:00Z", "--to", "2026-11-22T00:00:00Z"},
			check: func(t *testing.T, reqs []seen) {
				q := reqs[0].query
				if q["from"] != "2026-11-01T00:00:00Z" || q["to"] != "2026-11-22T00:00:00Z" {
					t.Errorf("query = %v", q)
				}
			},
		},
		{
			name: "requests with request from to", args: []string{"requests", "--request", "0123456789abcdef", "--from", "2026-11-20T00:00:00Z", "--to", "2026-11-22T12:00:00Z"},
			check: func(t *testing.T, reqs []seen) {
				q := reqs[0].query
				if q["request"] != "0123456789abcdef" || q["from"] != "2026-11-20T00:00:00Z" || q["to"] != "2026-11-22T12:00:00Z" {
					t.Errorf("query = %v", q)
				}
			},
		},
		{
			name: "accounts without token omits label", args: []string{"accounts"},
			out:   []string{"ACCOUNT", "work", "local"},
			calls: []string{"GET /api/accounts"},
		},
		{
			name: "accounts with token shows label", args: []string{"accounts"}, token: "tok",
			out:   []string{"LABEL", "work@example.com", "local"},
			calls: []string{"GET /api/admin/accounts"},
		},
		{
			name: "accounts falls back on 401 without --admin", args: []string{"accounts"}, token: "bad",
			handlers: map[string]http.HandlerFunc{"GET /api/admin/accounts": errorWith(401, "admin login required")},
			out:      []string{"work", "local"},
			calls:    []string{"GET /api/admin/accounts", "GET /api/accounts"},
		},
		{
			name: "accounts --admin requires token", args: []string{"accounts", "--admin"},
			code: exitUsage, errOut: []string{"set RAIDHO_ADMIN_TOKEN"},
		},
		{
			name: "accounts --admin does not fall back on 401", args: []string{"accounts", "--admin"}, token: "bad",
			handlers: map[string]http.HandlerFunc{"GET /api/admin/accounts": errorWith(401, "admin login required")},
			code:     exitError, errOut: []string{"admin login required"},
			calls: []string{"GET /api/admin/accounts"},
		},
		{
			name: "accounts refresh uses server now and shows label", args: []string{"accounts", "refresh", "3"}, token: "tok",
			out:   []string{"LABEL", "work@example.com", "5h 60% (2h 00m)", "30s ago"},
			calls: []string{"POST /api/admin/accounts/3/refresh-quota"},
		},
		{
			name: "accounts refresh single skipped cooldown prints note", args: []string{"accounts", "refresh", "3"}, token: "tok",
			handlers: map[string]http.HandlerFunc{
				"POST /api/admin/accounts/3/refresh-quota": func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(web.AccountResponse{
						Now:         now,
						Skipped:     true,
						RetryAfterS: 12,
						Account: web.AdminAccount{
							Label: "work@example.com",
							Account: web.Account{View: pool.View{
								Key: pool.Key{Upstream: "claude", Account: 3}, Kind: upstream.KindClaude, Alias: "work", Plan: "max", State: pool.Healthy,
							}},
						},
					})
				},
			},
			out:    []string{"LABEL", "work@example.com"},
			errOut: []string{"skipped refresh (fresh, wait 12s)"},
			calls:  []string{"POST /api/admin/accounts/3/refresh-quota"},
		},
		{
			name: "accounts refresh all", args: []string{"accounts", "refresh"}, token: "tok",
			out:   []string{"refreshed 2: work, codex-1"},
			calls: []string{"POST /api/admin/accounts/refresh-quota"},
		},
		{
			name: "accounts refresh all skipped cooldown", args: []string{"accounts", "refresh"}, token: "tok",
			handlers: map[string]http.HandlerFunc{
				"POST /api/admin/accounts/refresh-quota": func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(web.RefreshQuotasResponse{Refreshed: []string{}, Skipped: []string{"work"}, RetryAfterS: 18})
				},
			},
			out:   []string{"skipped 1 (fresh, wait 18s): work"},
			calls: []string{"POST /api/admin/accounts/refresh-quota"},
		},
		{
			name: "accounts refresh all partial error exits 1", args: []string{"accounts", "refresh"}, token: "tok",
			handlers: map[string]http.HandlerFunc{
				"POST /api/admin/accounts/refresh-quota": func(w http.ResponseWriter, r *http.Request) {
					json.NewEncoder(w).Encode(web.RefreshQuotasResponse{
						Refreshed: []string{"codex-1"}, Skipped: []string{},
						Errors: map[string]string{"work": "status 429"},
					})
				},
			},
			code:   exitError,
			out:    []string{"refreshed 1: codex-1", "failed 1: work"},
			errOut: []string{"work: status 429"},
			calls:  []string{"POST /api/admin/accounts/refresh-quota"},
		},
		{
			name: "accounts refresh too many args", args: []string{"accounts", "refresh", "a", "b"}, token: "tok",
			code:   exitUsage,
			errOut: []string{"want 0 to 1 argument(s) ([ID]), got 2"},
		},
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
		send("ping", web.LivePing{Now: now})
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

func TestArgParserEdgeCases(t *testing.T) {
	srv, f := newFake(t, nil)

	t.Run("global --url before upstreams add --base-url does not collide", func(t *testing.T) {
		res := runCLI(context.Background(), "http://127.0.0.1:1", "tok", "sk-123\n",
			"--url", srv.URL, "upstreams", "add", "groq", "--base-url", "https://api.groq.com/openai")
		if res.code != exitOK {
			t.Fatalf("code %d, stderr %q", res.code, res.errOut)
		}
		reqs := f.requests()
		last := reqs[len(reqs)-1]
		if last.method != "POST" || last.path != "/api/admin/upstreams" || last.body["base_url"] != "https://api.groq.com/openai" {
			t.Fatalf("req = %+v", last)
		}
	})

	t.Run("unknown flag before command is rejected instead of misdispatching", func(t *testing.T) {
		res := runCLI(context.Background(), srv.URL, "", "", "--key", "status", "usage")
		if res.code != exitUsage || !strings.Contains(res.errOut, "flag provided but not defined") {
			t.Fatalf("code %d, stderr %q", res.code, res.errOut)
		}
	})

	t.Run("-- terminates flag parsing for all subsequent dash-prefixed args", func(t *testing.T) {
		res := runCLI(context.Background(), srv.URL, "tok", "", "keys", "cap", "--", "-name", "-8")
		// "-name" and "-8" must both be treated as positional args (so "-8" fails
		// server/validation or parses as cap -8, NOT as an unknown flag "-8").
		if strings.Contains(res.errOut, "flag provided but not defined") {
			t.Fatalf("-- failed to stop flag parsing: %q", res.errOut)
		}
		reqs := f.requests()
		last := reqs[len(reqs)-1]
		if last.path != "/api/admin/keys/-name/cap" || last.body["inflight_cap"] != -8.0 {
			t.Fatalf("req = %+v", last)
		}
	})

	t.Run("-- after -- does not treat --help as a flag", func(t *testing.T) {
		res := runCLI(context.Background(), srv.URL, "tok", "", "keys", "create", "--", "--help")
		if res.code != exitOK {
			t.Fatalf("code %d, out %q, err %q", res.code, res.out, res.errOut)
		}
		reqs := f.requests()
		last := reqs[len(reqs)-1]
		if last.body["name"] != "--help" {
			t.Fatalf("body = %+v", last.body)
		}
	})

	t.Run("-- as a flag value does not prematurely stop flag parsing", func(t *testing.T) {
		res := runCLI(context.Background(), srv.URL, "", "", "usage", "--key", "--", "--by", "model")
		if res.code != exitOK {
			t.Fatalf("code %d, stderr %q", res.code, res.errOut)
		}
		reqs := f.requests()
		last := reqs[len(reqs)-1]
		if last.query["key"] != "--" || last.query["by"] != "model" {
			t.Fatalf("query = %+v", last.query)
		}
	})

	t.Run("help unknown subcommand exits 2", func(t *testing.T) {
		res := runCLI(context.Background(), srv.URL, "", "", "help", "keys", "frob")
		if res.code != exitUsage || !strings.Contains(res.errOut, `unknown command "keys frob"`) {
			t.Fatalf("code %d, stderr %q", res.code, res.errOut)
		}
	})

	t.Run("keys allow help documents 404 model_not_found instead of 403", func(t *testing.T) {
		for _, args := range [][]string{{"keys", "create", "--help"}, {"keys", "allow", "--help"}} {
			res := runCLI(context.Background(), srv.URL, "", "", args...)
			if res.code != exitOK || !strings.Contains(res.out, "404 model_not_found") || strings.Contains(res.out, "403") {
				t.Fatalf("%v: code %d\n%s", args, res.code, res.out)
			}
		}
	})
}

func TestLiveReconnectDedupAndNilTokens(t *testing.T) {
	reconnectDelay = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mk := func(id int64, reqID string, inFlight bool) live.Entry {
		e := live.Entry{ID: id, RequestID: reqID, TS: now, Key: "ci", Model: "claude-opus-5-5", Upstream: "claude", Account: "work", Sticky: "bound", Stream: true, InFlight: inFlight}
		if !inFlight {
			e.Status, e.Outcome, e.DurationMS = 200, "completed", 1200
			e.Tokens = usage.Tokens{Input: new(int64(500)), Output: new(int64(50))}
		}
		return e
	}
	rejected := live.Entry{
		ID: 5, RequestID: "r5", TS: now, Key: "ci", Model: "claude-opus-5-5",
		Status: 429, Outcome: "rejected", ErrorCode: "pool_saturated", DurationMS: 3,
	}

	var conns int
	srv, _ := newFake(t, map[string]http.HandlerFunc{"GET /api/live": func(w http.ResponseWriter, r *http.Request) {
		conns++
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(event string, v any) {
			data, _ := json.Marshal(v)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		}
		switch conns {
		case 1:
			send("snapshot", web.LiveSnapshot{
				Now:      now,
				Recent:   []live.Entry{mk(1, "r1", false), mk(2, "r2", false)},
				InFlight: []live.Entry{mk(3, "r3", true)},
			})
			// Overlap duplicates from subscribe-before-snapshot must be ignored.
			send("end", mk(2, "r2", false))
			send("start", mk(3, "r3", true))
			send("start", mk(4, "r4", true))
			send("end", mk(3, "r3", false))
		case 2:
			// Reconnect snapshot repeats 1..3, includes 4 which finished during
			// disconnect, a nil-token rejection 5, and new in-flight 6.
			send("snapshot", web.LiveSnapshot{
				Now:      now,
				Recent:   []live.Entry{mk(1, "r1", false), mk(2, "r2", false), mk(3, "r3", false), mk(4, "r4", false), rejected},
				InFlight: []live.Entry{mk(6, "r6", true)},
			})
		default:
			cancel()
			<-r.Context().Done()
		}
	}})

	res := runCLI(ctx, srv.URL, "", "", "live", "--last", "1")
	if res.code != exitOK {
		t.Fatalf("code %d, stderr %q", res.code, res.errOut)
	}
	lines := strings.Split(strings.TrimSpace(res.out), "\n")
	// Expected unique lines:
	// 0: end (2) from conn1 snapshot (--last 1 skipped 1)
	// 1: run (3) from conn1 snapshot
	// 2: start (4) from conn1 stream
	// 3: end (3) from conn1 stream
	// 4: end (4) from conn2 snapshot (1..3 deduped!)
	// 5: end (5) rejection with "- in (- cache)  - out"
	// 6: run (6) from conn2 snapshot
	if len(lines) != 7 {
		t.Fatalf("want 7 deduplicated lines, got %d:\n%s", len(lines), res.out)
	}
	if !strings.Contains(lines[5], "429 rejected pool_saturated") ||
		!strings.Contains(lines[5], "- in (- cache)  - out") {
		t.Fatalf("rejection line = %q, want '- in (- cache)  - out'", lines[5])
	}
	if !strings.Contains(lines[6], "run") {
		t.Fatalf("last line = %q, want run for id 6", lines[6])
	}
}

func TestUnaryTimeout(t *testing.T) {
	orig := unaryTimeout
	unaryTimeout = 50 * time.Millisecond
	t.Cleanup(func() { unaryTimeout = orig })

	t.Run("unary command times out on stalled server", func(t *testing.T) {
		srv, _ := newFake(t, map[string]http.HandlerFunc{
			"GET /api/overview": func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(time.Second):
				}
			},
		})
		res := runCLI(context.Background(), srv.URL, "", "", "status")
		if res.code != exitError || !strings.Contains(res.errOut, "deadline exceeded") {
			t.Fatalf("code %d, stderr %q", res.code, res.errOut)
		}
	})

	t.Run("device-code login is not cut off by unaryTimeout", func(t *testing.T) {
		srv, _ := newFake(t, map[string]http.HandlerFunc{
			"POST /api/admin/logins": func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(web.LoginResponse{LoginID: "d1", Kind: "codex", URL: "https://auth.test/device", UserCode: "ABCD", ExpiresAt: time.Now().Add(time.Hour)})
			},
			"POST /api/admin/logins/d1": func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(120 * time.Millisecond)
				enrolled("codex-1")(w, r)
			},
		})
		res := runCLI(context.Background(), srv.URL, "tok", "", "accounts", "add", "codex")
		if res.code != exitOK || !strings.Contains(res.out, "enrolled") {
			t.Fatalf("code %d, out %q, stderr %q", res.code, res.out, res.errOut)
		}
	})

	t.Run("live stream is not cut off by unaryTimeout", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv, _ := newFake(t, map[string]http.HandlerFunc{
			"GET /api/live": func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				time.Sleep(120 * time.Millisecond)
				data, _ := json.Marshal(web.LiveSnapshot{Now: now})
				fmt.Fprintf(w, "event: snapshot\ndata: %s\n\n", data)
				w.(http.Flusher).Flush()
				cancel()
			},
		})
		res := runCLI(ctx, srv.URL, "", "", "live")
		if res.code != exitOK {
			t.Fatalf("code %d, stderr %q", res.code, res.errOut)
		}
	})

	for _, tc := range []struct {
		name     string
		route    string
		resp     any
		stdin    string
		args     []string
		wantCode int
	}{
		{
			name:     "models refresh ignores unaryTimeout",
			route:    "POST /api/admin/models/refresh",
			resp:     web.RefreshModelsResponse{Now: now, Catalog: []catalog.Status{{Upstream: "claude", Models: 4, RefreshedAt: now}}},
			args:     []string{"models", "refresh"},
			wantCode: exitOK,
		},
		{
			name:     "prices refresh ignores unaryTimeout",
			route:    "POST /api/admin/prices/refresh",
			resp:     web.RefreshPricesResponse{Now: now, Status: prices.Status{FetchedAt: now, Models: 7}, Repriced: 2},
			args:     []string{"prices", "refresh"},
			wantCode: exitOK,
		},
		{
			name:     "accounts refresh all ignores unaryTimeout",
			route:    "POST /api/admin/accounts/refresh-quota",
			resp:     web.RefreshQuotasResponse{Refreshed: []string{"work"}, Skipped: []string{}},
			args:     []string{"accounts", "refresh"},
			wantCode: exitOK,
		},
		{
			name:     "upstreams add ignores unaryTimeout",
			route:    "POST /api/admin/upstreams",
			resp:     web.UpstreamResponse{Upstream: web.Upstream{Name: "slow"}, Models: 1},
			args:     []string{"upstreams", "add", "slow", "--base-url", "http://slow.test", "--auth", "none"},
			wantCode: exitOK,
		},
		{
			name:     "upstreams edit ignores unaryTimeout",
			route:    "PUT /api/admin/upstreams/groq",
			resp:     web.UpstreamResponse{Upstream: web.Upstream{Name: "groq"}, Models: 12},
			args:     []string{"upstreams", "edit", "groq", "--formats", "chat,responses"},
			wantCode: exitOK,
		},
		{
			name:     "captures prune ignores unaryTimeout",
			route:    "POST /api/admin/captures/prune",
			resp:     capture.PruneResult{CapturesDeleted: 1},
			args:     []string{"captures", "prune"},
			wantCode: exitOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newFake(t, map[string]http.HandlerFunc{
				tc.route: func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(120 * time.Millisecond)
					json.NewEncoder(w).Encode(tc.resp)
				},
			})
			res := runCLI(context.Background(), srv.URL, "tok", tc.stdin, tc.args...)
			if res.code != tc.wantCode {
				t.Fatalf("code %d (want %d), out %q, stderr %q", res.code, tc.wantCode, res.out, res.errOut)
			}
		})
	}
}

func TestQuotaText(t *testing.T) {
	cases := []struct {
		name string
		q    *upstream.Quota
		want string
	}{
		{name: "nil", q: nil, want: "-"},
		{name: "empty", q: &upstream.Quota{}, want: "-"},
		{
			name: "active windows",
			q: &upstream.Quota{Windows: []upstream.Window{
				{Name: "5h", Used: 0.38, ResetsAt: now.Add(2*time.Hour + 5*time.Minute)},
				{Name: "7d", Used: 0.65, ResetsAt: now.Add(61 * time.Hour)},
			}},
			want: "5h 62% (2h 05m), 7d 35% (2d 13h)",
		},
		{
			name: "past reset reads 100% reset even if rejected",
			q: &upstream.Quota{Windows: []upstream.Window{
				{Name: "5h", Used: 1.0, Status: "rejected", ResetsAt: now.Add(-time.Minute)},
				{Name: "7d", Used: 0.8, ResetsAt: now},
			}},
			want: "5h 100% (reset), 7d 100% (reset)",
		},
		{
			name: "rejected below 100% reads 0% rejected",
			q: &upstream.Quota{Windows: []upstream.Window{
				{Name: "5h", Used: 0.8, Status: "rejected", ResetsAt: now.Add(time.Hour)},
				{Name: "on_demand", Used: 0.5, Status: "REJECTED"},
			}},
			want: "5h 0% (rejected, 1h 00m), on_demand 0% (rejected)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := quotaText(tc.q, now); got != tc.want {
				t.Errorf("quotaText = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCapturesExport(t *testing.T) {
	ndjson := "{\"id\":1,\"request_id\":\"r1\"}\n{\"id\":2,\"request_id\":\"r2\"}\n"
	srv, f := newFake(t, map[string]http.HandlerFunc{
		"GET /api/admin/captures/export": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			io.WriteString(w, ndjson)
		},
	})

	// Export to stdout with filters + --raw.
	res := runCLI(context.Background(), srv.URL, "tok", "",
		"captures", "export", "--key", "ci", "--session", "s1", "--request-id", "r1", "--outcome", "completed", "--limit", "5", "--raw")
	if res.code != exitOK || res.out != ndjson {
		t.Fatalf("stdout export: code=%d out=%q err=%q", res.code, res.out, res.errOut)
	}
	q := f.requests()[0].query
	if q["key"] != "ci" || q["session"] != "s1" || q["request_id"] != "r1" || q["outcome"] != "completed" || q["limit"] != "5" || q["raw"] != "1" {
		t.Fatalf("export query = %v", q)
	}

	// Export to --out file verifies 0600 permissions (even when replacing a
	// pre-existing 0644 file) and full content with no leftover temp files.
	dir := t.TempDir()
	outPath := filepath.Join(dir, "out.ndjson")
	if err := os.WriteFile(outPath, []byte("old-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outPath, 0o644); err != nil {
		t.Fatal(err)
	}
	res = runCLI(context.Background(), srv.URL, "tok", "", "captures", "export", "--out", outPath)
	if res.code != exitOK || res.out != "" || !strings.Contains(res.errOut, outPath) {
		t.Fatalf("file export: code=%d out=%q err=%q", res.code, res.out, res.errOut)
	}
	data, err := os.ReadFile(outPath)
	if err != nil || string(data) != ndjson {
		t.Fatalf("out file = %q, %v", data, err)
	}
	fi, err := os.Stat(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("export file perm = %04o, want 0600", perm)
	}

	// Mid-stream server error sentinel must exit non-zero, not emit the error
	// sentinel to stdout, and leave any existing --out file untouched.
	errSrv, _ := newFake(t, map[string]http.HandlerFunc{
		"GET /api/admin/captures/export": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			io.WriteString(w, "{\"id\":1,\"request_id\":\"r1\"}\n{\"error\":\"export failed\"}\n")
		},
	})
	res = runCLI(context.Background(), errSrv.URL, "tok", "", "captures", "export")
	if res.code != exitError || !strings.Contains(res.errOut, "export failed") || strings.Contains(res.out, "export failed") {
		t.Fatalf("mid-stream stdout error: code=%d out=%q err=%q", res.code, res.out, res.errOut)
	}
	res = runCLI(context.Background(), errSrv.URL, "tok", "", "captures", "export", "--out", outPath)
	if res.code != exitError || !strings.Contains(res.errOut, "export failed") {
		t.Fatalf("mid-stream file error: code=%d out=%q err=%q", res.code, res.out, res.errOut)
	}
	// Pre-existing outPath stays intact and no temp files remain.
	data, err = os.ReadFile(outPath)
	if err != nil || string(data) != ndjson {
		t.Fatalf("existing outPath was clobbered on error: %q, %v", data, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "out.ndjson" {
		t.Fatalf("leftover files after failed export: %+v, %v", entries, err)
	}

	// Truncated incomplete JSON line at EOF must also fail cleanly.
	truncSrv, _ := newFake(t, map[string]http.HandlerFunc{
		"GET /api/admin/captures/export": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			io.WriteString(w, "{\"id\":1,\"request_id\":\"r1\"}\n{\"id\":2,\"request_id\":")
		},
	})
	freshOut := filepath.Join(dir, "fresh.ndjson")
	res = runCLI(context.Background(), truncSrv.URL, "tok", "", "captures", "export", "--out", freshOut)
	if res.code != exitError || !strings.Contains(res.errOut, "truncated export stream") {
		t.Fatalf("truncated export: code=%d out=%q err=%q", res.code, res.out, res.errOut)
	}
	if _, err := os.Stat(freshOut); !os.IsNotExist(err) {
		t.Fatalf("failed export left output file behind: %v", err)
	}
}

func TestScrubOfflineCommands(t *testing.T) {
	const awsSecret = "AKIA47CR2N3P5Q7R6S2T"
	ctx := context.Background()

	// Offline commands never touch the network (even with an unreachable URL).
	t.Run("scrub rules table and json and config", func(t *testing.T) {
		res := runCLI(ctx, "http://127.0.0.1:1", "", "", "scrub", "rules")
		if res.code != exitOK || !strings.Contains(res.out, "ID") || !strings.Contains(res.out, "aws_access_key_id") || !strings.Contains(res.out, "generic_env_secret") {
			t.Fatalf("scrub rules: code=%d out=%q err=%q", res.code, res.out, res.errOut)
		}
		resJSON := runCLI(ctx, "http://127.0.0.1:1", "", "", "scrub", "rules", "--json")
		if resJSON.code != exitOK {
			t.Fatalf("scrub rules --json: code=%d err=%q", resJSON.code, resJSON.errOut)
		}
		var parsed struct {
			Rules []struct {
				ID      string `json:"id"`
				Enabled bool   `json:"enabled"`
			} `json:"rules"`
		}
		if err := json.Unmarshal([]byte(resJSON.out), &parsed); err != nil || len(parsed.Rules) < 40 {
			t.Fatalf("rules json parse err=%v len=%d", err, len(parsed.Rules))
		}

		cfgPath := filepath.Join(t.TempDir(), "scrub.json")
		if err := os.WriteFile(cfgPath, []byte(`{"enable_rules":["generic_env_secret"],"disable_rules":["aws_access_key_id"]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		resCfg := runCLI(ctx, "http://127.0.0.1:1", "", "", "scrub", "rules", "--config", cfgPath, "--json")
		if resCfg.code != exitOK {
			t.Fatalf("scrub rules --config: code=%d err=%q", resCfg.code, resCfg.errOut)
		}
		if err := json.Unmarshal([]byte(resCfg.out), &parsed); err != nil {
			t.Fatal(err)
		}
		byID := map[string]bool{}
		for _, r := range parsed.Rules {
			byID[r.ID] = r.Enabled
		}
		if !byID["generic_env_secret"] || byID["aws_access_key_id"] {
			t.Fatalf("config toggles not applied: generic=%v aws=%v", byID["generic_env_secret"], byID["aws_access_key_id"])
		}

		resBad := runCLI(ctx, "http://127.0.0.1:1", "", "", "scrub", "rules", "--config", filepath.Join(t.TempDir(), "missing.json"))
		if resBad.code != exitUsage {
			t.Fatalf("missing config code = %d, want 2", resBad.code)
		}
	})

	t.Run("scrub test clean, findings, skip zones, file, json, and errors", func(t *testing.T) {
		// Clean stdin -> exit 0.
		res := runCLI(ctx, "http://127.0.0.1:1", "", "nothing secret here\n", "scrub", "test")
		if res.code != exitOK || !strings.Contains(res.out, "clean") {
			t.Fatalf("clean text: code=%d out=%q err=%q", res.code, res.out, res.errOut)
		}

		// Secret in stdin with '-' -> exit 1, silent stderr, NEVER prints raw secret.
		res = runCLI(ctx, "http://127.0.0.1:1", "", "key="+awsSecret+"\n", "scrub", "test", "-")
		if res.code != exitError || res.errOut != "" || !strings.Contains(res.out, "aws_access_key_id") || strings.Contains(res.out, awsSecret) {
			t.Fatalf("text finding: code=%d out=%q err=%q", res.code, res.out, res.errOut)
		}

		// JSON auto-detection respects skip zones (thinking block skipped -> clean exit 0).
		skipJSON := `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"` + awsSecret + `","signature":"sig"}]}]}`
		res = runCLI(ctx, "http://127.0.0.1:1", "", skipJSON, "scrub", "test", "--json")
		if res.code != exitOK || !strings.Contains(res.out, `"format":"json"`) || !strings.Contains(res.out, `"hits":0`) {
			t.Fatalf("skip zone json: code=%d out=%q err=%q", res.code, res.out, res.errOut)
		}

		// JSON file with finding -> exit 1, redacted output has placeholder, never raw secret.
		f := filepath.Join(t.TempDir(), "req.json")
		if err := os.WriteFile(f, []byte(`{"messages":[{"role":"user","content":"`+awsSecret+`"}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		res = runCLI(ctx, "http://127.0.0.1:1", "", "", "scrub", "test", "--json", f)
		if res.code != exitError || res.errOut != "" || strings.Contains(res.out, awsSecret) || !strings.Contains(res.out, "[REDACTED:aws_access_key_id:") {
			t.Fatalf("json file finding: code=%d out=%q err=%q", res.code, res.out, res.errOut)
		}

		// Unrewritable JSON object key -> exit 1, must NOT include unredacted body in --json.
		res = runCLI(ctx, "http://127.0.0.1:1", "", `{"`+awsSecret+`":"v"}`, "scrub", "test", "--format", "json", "--json")
		if res.code != exitError || strings.Contains(res.out, awsSecret) || !strings.Contains(res.out, `"unrewritable"`) {
			t.Fatalf("unrewritable json: code=%d out=%q err=%q", res.code, res.out, res.errOut)
		}

		// --format json on non-JSON -> exit 2.
		res = runCLI(ctx, "http://127.0.0.1:1", "", "not json", "scrub", "test", "--format", "json")
		if res.code != exitUsage || res.errOut == "" {
			t.Fatalf("invalid json: code=%d err=%q", res.code, res.errOut)
		}

		// Bad format -> exit 2.
		res = runCLI(ctx, "http://127.0.0.1:1", "", "", "scrub", "test", "--format", "yaml")
		if res.code != exitUsage {
			t.Fatalf("bad format: code=%d, want 2", res.code)
		}

		// Missing file -> exit 2.
		res = runCLI(ctx, "http://127.0.0.1:1", "", "", "scrub", "test", filepath.Join(t.TempDir(), "nope.txt"))
		if res.code != exitUsage {
			t.Fatalf("missing file: code=%d, want 2", res.code)
		}
	})
}
