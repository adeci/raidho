package prices

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

var now = func() time.Time { return time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC) }

// modelsDev serves testdata/api.json with an ETag, answering
// If-None-Match, or fails while broken is set.
type modelsDev struct {
	mu         sync.Mutex
	body       []byte
	broken     bool
	conditions []string
}

func (m *modelsDev) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.conditions = append(m.conditions, r.Header.Get("If-None-Match"))
	if m.broken {
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	if r.Header.Get("If-None-Match") == `"v1"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", `"v1"`)
	w.Write(m.body)
}

func newPrices(t *testing.T, url string) (*Prices, *store.Store, *metrics.Registry) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	reg := metrics.New()
	p, err := New(context.Background(), st, http.DefaultClient, url, reg, now)
	if err != nil {
		t.Fatal(err)
	}
	return p, st, reg
}

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"claude-opus-5-5":      "claude-opus-5-5",
		"Claude-Opus-5-5[1m]":  "claude-opus-5-5",
		"gpt-6-sol":            "gpt-6-sol",
		" qwen/Qwen3-32B ":     "qwen/qwen3-32b",
		"weird[":               "weird[",
		"[only]":               "[only]",
		"claude-sonnet-5[1m] ": "claude-sonnet-5",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRefresh(t *testing.T) {
	ctx := context.Background()
	body, err := os.ReadFile("testdata/api.json")
	if err != nil {
		t.Fatal(err)
	}
	src := &modelsDev{body: body}
	srv := httptest.NewServer(src)
	defer srv.Close()
	p, st, reg := newPrices(t, srv.URL)

	// No configured providers: skip downloading models.dev completely.
	if err := p.Refresh(ctx, []string{"", upstream.PriceFree}); err != nil {
		t.Fatalf("empty refresh: %v", err)
	}
	if len(src.conditions) != 0 || len(p.Table()) != 0 {
		t.Fatalf("empty refresh sent %d requests, table=%d", len(src.conditions), len(p.Table()))
	}

	if p.HasProvider("anthropic") || p.HasProvider("") || p.HasProvider(upstream.PriceFree) {
		t.Fatal("HasProvider should be false before any fetch")
	}
	providers := []string{"anthropic", "Anthropic", "no-such-provider"}
	if err := p.Refresh(ctx, providers); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if !p.HasProvider("anthropic") || !p.HasProvider(" Anthropic ") || p.HasProvider("openai") || p.HasProvider(upstream.PriceFree) {
		t.Fatal("HasProvider mismatch after anthropic fetch")
	}
	if got := len(p.Table()); got != 3 {
		t.Fatalf("table has %d models, want all 3 anthropic models", got)
	}
	opus, ok := p.Lookup("anthropic", "claude-opus-5-5[1m]")
	if !ok || opus.Input != 4 || opus.Output != 20 || opus.CacheRead != 0.2 || opus.CacheWrite != 5 ||
		opus.ContextWindow != 1000000 || opus.MaxOutput != 128000 || !opus.Released.Equal(time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("opus = %+v", opus)
	}
	// Dated snapshot falls back to base model entry.
	if snap, ok := p.Lookup("anthropic", "claude-sonnet-4-5-20250929"); !ok || snap.Input != 3 || snap.Output != 15 {
		t.Errorf("dated snapshot lookup = %+v, %v", snap, ok)
	}
	if snap, ok := p.Lookup("anthropic", "claude-sonnet-4-5-20250929[1m]"); !ok || snap.Input != 3 {
		t.Errorf("dated snapshot with [1m] lookup = %+v, %v", snap, ok)
	}

	// Same providers: a conditional fetch, and the table stays.
	if err := p.Refresh(ctx, providers); err != nil || len(p.Table()) != 3 {
		t.Fatalf("conditional refresh: %v, %d models", err, len(p.Table()))
	}
	// New provider: the stored table was cut without it, so fetch in full.
	if err := p.Refresh(ctx, append(providers, "openai")); err != nil {
		t.Fatal(err)
	}
	if got := src.conditions; len(got) != 3 || got[0] != "" || got[1] != `"v1"` || got[2] != "" {
		t.Errorf("If-None-Match sent: %q", got)
	}
	if len(p.Table()) != 5 {
		t.Errorf("table has %d models, want 5", len(p.Table()))
	}
	sol, _ := p.Lookup("openai", "gpt-6-sol")
	if len(sol.Tiers) != 1 || sol.Tiers[0].Size != 272000 || sol.Tiers[0].Input != 4 {
		t.Errorf("gpt-6-sol tiers = %+v (tiers supersede context_over_200k)", sol.Tiers)
	}
	// OpenAI ISO-dated snapshot fallback.
	if snap, ok := p.Lookup("openai", "gpt-4.1-2025-04-14"); !ok || snap.Input != 2 || snap.Output != 8 {
		t.Errorf("gpt-4.1 dated snapshot = %+v, %v", snap, ok)
	}

	src.broken = true
	if err := p.Refresh(ctx, append(providers, "openai", "xai")); err == nil {
		t.Fatal("broken fetch succeeded")
	}
	if p.HasProvider("xai") || !p.HasProvider("openai") {
		t.Error("failed fetch should not mark xai loaded and should keep openai loaded")
	}
	if s := p.Status(); s.Error == "" || s.ErrorAt.IsZero() || s.Models != 5 {
		t.Errorf("status after failure = %+v", s)
	}
	var text strings.Builder
	reg.Write(&text, nil)
	if !strings.Contains(text.String(), `raidho_drift_total{signal="price_fetch_failed"} 1`) {
		t.Errorf("no drift counted:\n%s", text.String())
	}

	again, err := New(ctx, st, http.DefaultClient, srv.URL, reg, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := again.Lookup("anthropic", "claude-haiku-5-5"); !ok || again.Status().ETag != `"v1"` || !again.HasProvider("openai") || again.HasProvider("xai") {
		t.Errorf("reloaded status = %+v", again.Status())
	}
}

func TestParseSkipsOddEntries(t *testing.T) {
	body := `{
		"lab": {"models": {
			"good": {"cost": {"input": 1, "output": 2}},
			"odd": {"cost": {"input": "free", "output": 2}},
			"unpriced": {"name": "no cost at all"}
		}},
		"other": {"models": {"ignored": {"cost": {"input": 9, "output": 9}}}},
		"broken": "not an object"
	}`
	table, err := parse([]byte(body), []string{"lab", "broken"})
	if err != nil {
		t.Fatal(err)
	}
	if len(table) != 1 {
		t.Fatalf("table = %+v", table)
	}
	if good := table["lab/good"]; good.CacheRead != 1 || good.CacheWrite != 1 {
		t.Errorf("missing cache prices should be the input price: %+v", good)
	}
}

func TestParseBaseBeatsVariantDeterministically(t *testing.T) {
	body := `{
		"anthropic": {"models": {
			"Claude-X[1m]": {"cost": {"input": 99, "output": 99}, "limit": {"context": 1000000}},
			"claude-x": {"cost": {"input": 3, "output": 15}, "limit": {"context": 200000}},
			"claude-x[2m]": {"cost": {"input": 88, "output": 88}, "limit": {"context": 2000000}},
			"claude-only-variant[1m]": {"cost": {"input": 5, "output": 25}, "limit": {"context": 1000000}}
		}}
	}`
	for range 20 {
		table, err := parse([]byte(body), []string{"anthropic"})
		if err != nil {
			t.Fatal(err)
		}
		if got := table["anthropic/claude-x"]; got.Input != 3 || got.ContextWindow != 200000 {
			t.Fatalf("base entry lost to variant: %+v", got)
		}
		if got := table["anthropic/claude-only-variant"]; got.Input != 5 {
			t.Fatalf("variant-only entry missing: %+v", got)
		}
	}
}

func TestCost(t *testing.T) {
	body, _ := os.ReadFile("testdata/api.json")
	table, err := parse(body, []string{"anthropic", "openai"})
	if err != nil {
		t.Fatal(err)
	}
	table["xai/grok-4.7"] = Price{
		Provider: "xai",
		Rates:    Rates{Input: 2, Output: 6, CacheRead: 0.5, CacheWrite: 2},
	}
	table["openrouter/anthropic/claude-opus-5-5"] = Price{
		Provider: "openrouter",
		Rates:    Rates{Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5},
	}
	table["amazon-bedrock/claude-sonnet-4-5"] = Price{
		Provider: "amazon-bedrock",
		Rates:    Rates{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
	}
	p := &Prices{table: table}
	tok := func(in, cr, cw, cwl, out int64) usage.Tokens {
		return usage.Tokens{Input: &in, CacheRead: &cr, CacheWrite: &cw, CacheWriteLong: &cwl, Output: &out}
	}
	tests := []struct {
		name     string
		provider string
		model    string
		format   upstream.Format
		tier     string
		tokens   usage.Tokens
		want     *int64
	}{
		{
			// 1000×4 + 10000×0.2 + 2000×5 + 1000×(2×4) + 500×20
			name: "anthropic base with a 1 h write", provider: "anthropic", model: "claude-opus-5-5[1m]",
			format: upstream.Messages, tokens: tok(1000, 10000, 2000, 1000, 500), want: new(int64(34000)),
		},
		{
			name: "anthropic fast mode", provider: "anthropic", model: "claude-opus-5-5",
			format: upstream.Messages, tier: "fast", tokens: tok(1000, 10000, 2000, 1000, 500), want: new(int64(68000)),
		},
		{
			name: "anthropic standard tier is the base price", provider: "anthropic", model: "claude-opus-5-5",
			format: upstream.Messages, tier: "standard", tokens: tok(1000, 0, 0, 0, 0), want: new(int64(4000)),
		},
		{
			// prompt 200000 ≤ 272000: base rates
			name: "openai below the context tier", provider: "openai", model: "gpt-6-sol",
			format: upstream.Responses, tokens: tok(100000, 100000, 0, 0, 1000), want: new(int64(230000)),
		},
		{
			// prompt 300000 > 272000: 100000×4 + 150000×0.4 + 30000×5 + 20000×(2.5×4) + 1000×15
			name: "openai above the context tier with a 12 h write", provider: "openai", model: "gpt-6-sol",
			format: upstream.Responses, tokens: tok(100000, 150000, 30000, 20000, 1000), want: new(int64(825000)),
		},
		{
			name: "openai priority selects the fast mode", provider: "openai", model: "gpt-6-sol",
			format: upstream.Responses, tier: "priority", tokens: tok(1000, 0, 0, 0, 100), want: new(int64(6000)),
		},
		{
			name: "openai flex", provider: "openai", model: "gpt-6-sol",
			format: upstream.Responses, tier: "flex", tokens: tok(1000, 0, 0, 0, 100), want: new(int64(1500)),
		},
		{
			name: "missing cache-write price is the input price", provider: "openai", model: "gpt-4.1",
			format: upstream.Chat, tokens: tok(0, 0, 1000, 0, 0), want: new(int64(2000)),
		},
		{
			// Non-OpenAI Responses provider does not apply OpenAI's 2.5× multiplier.
			name: "non-openai responses long write uses cache-write rate", provider: "xai", model: "grok-4.7",
			format: upstream.Responses, tokens: tok(1000, 0, 0, 1000, 0), want: new(int64(4000)),
		},
		{
			// Messages traffic priced via openrouter still applies Anthropic's 2× 1 h write rate:
			// 1000×4 + 1000×(2×4) = 12000 (not 1000×4 + 1000×5 = 9000).
			name: "openrouter messages 1 h write uses 2x input", provider: "openrouter", model: "anthropic/claude-opus-5-5",
			format: upstream.Messages, tokens: tok(1000, 0, 0, 1000, 0), want: new(int64(12000)),
		},
		{
			// Messages traffic priced via amazon-bedrock: 1000×3 + 1000×(2×3) = 9000.
			name: "bedrock messages 1 h write uses 2x input", provider: "amazon-bedrock", model: "claude-sonnet-4-5",
			format: upstream.Messages, tokens: tok(1000, 0, 0, 1000, 0), want: new(int64(9000)),
		},
		{
			name: "unknown model is unpriced", provider: "openai", model: "gpt-9",
			format: upstream.Chat, tokens: tok(1000, 0, 0, 0, 100), want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *int64
			if price, ok := p.Lookup(tt.provider, tt.model); ok {
				got = new(price.Cost(tt.format, tt.tier, tt.tokens))
			}
			switch {
			case got == nil && tt.want == nil:
			case got == nil || tt.want == nil || *got != *tt.want:
				t.Errorf("cost = %v, want %v", deref(got), deref(tt.want))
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
