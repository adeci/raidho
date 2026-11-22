package catalog

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/upstream/upstreamtest"
)

type env struct {
	store   *store.Store
	pool    *pool.Pool
	prices  *prices.Prices
	catalog *Catalog
	kind    *upstreamtest.Kind
	local   *upstreamtest.Kind
	clock   *upstreamtest.Clock
	reg     *metrics.Registry
}

// newEnv has an OAuth kind "fake" with two accounts, serving messages and
// priced as anthropic, and a free static upstream "local" serving chat.
func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, alias := range []string{"a1", "a2"} {
		if _, err := st.InsertAccount(ctx, store.Account{
			Kind: "fake", Alias: alias,
			Credentials: upstream.Credentials{AccessToken: "at-" + alias, ExpiresAt: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)},
		}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"anthropic":{"models":{"claude-x":{"cost":{"input":1,"output":5},"limit":{"context":200000,"output":64000},"release_date":"2026-03","reasoning":true,"modalities":{"input":["text","image"]}}}}}`))
	}))
	t.Cleanup(md.Close)
	e := &env{store: st, clock: upstreamtest.NewClock(time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)), reg: metrics.New()}
	log := slog.New(slog.DiscardHandler)
	e.kind = &upstreamtest.Kind{KindName: "fake", Serves: []upstream.Format{upstream.Messages}, Provider: "anthropic"}
	e.local = &upstreamtest.Kind{KindName: "local", Serves: []upstream.Format{upstream.Chat}}
	if e.pool, err = pool.New(ctx, st, e.reg, log, e.clock.Now, e.kind); err != nil {
		t.Fatal(err)
	}
	e.pool.PutStatic(upstreamtest.Static(e.local))
	if e.prices, err = prices.New(ctx, st, http.DefaultClient, md.URL, e.reg, log, e.clock.Now); err != nil {
		t.Fatal(err)
	}
	if err := e.prices.Refresh(ctx, []string{"anthropic/claude-x"}); err != nil {
		t.Fatal(err)
	}
	if e.catalog, err = New(ctx, st, e.pool, e.prices, e.reg, log, e.clock.Now); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestUnionAcrossAccounts(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.kind.OnModels = func(a *upstream.Account) ([]upstream.Model, error) {
		if a.AccessToken == "at-a1" {
			return []upstream.Model{{ID: "claude-x", ContextWindow: 100000}}, nil
		}
		return []upstream.Model{{ID: "claude-x", DisplayName: "Claude X", ContextWindow: 400000}, {ID: "claude-y"}}, nil
	}
	if err := e.catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	entries := e.catalog.Entries()
	var ids []string
	for _, en := range entries {
		ids = append(ids, en.ID)
	}
	if !slices.Equal(ids, []string{"claude-x", "claude-y"}) {
		t.Fatalf("ids = %v", ids)
	}
	x := entries[0]
	if *x.ContextWindow != 400000 || *x.MaxOutputTokens != 64000 || x.DisplayName != "Claude X" || x.OwnedBy != "fake" {
		t.Errorf("claude-x = %+v (window from the upstream, output from models.dev)", x)
	}
	if entries[1].ContextWindow != nil {
		t.Errorf("claude-y has a window nobody reported")
	}

	// Every account failing keeps the last list.
	e.kind.OnModels = func(a *upstream.Account) ([]upstream.Model, error) {
		return nil, errors.New("503")
	}
	if err := e.catalog.Refresh(ctx, "fake"); err == nil {
		t.Fatal("failed refresh reported success")
	}
	if got := len(e.catalog.Entries()); got != 2 {
		t.Errorf("after a failed refresh %d entries, want the last 2", got)
	}
	for _, s := range e.catalog.Status() {
		if s.Upstream == "fake" && (s.Error == "" || s.Models != 2 || s.RefreshedAt.IsZero()) {
			t.Errorf("status = %+v", s)
		}
	}
	var text strings.Builder
	e.reg.Write(&text, nil)
	if !strings.Contains(text.String(), `raidho_drift_total{signal="catalog_fetch_failed"} 1`) {
		t.Errorf("no drift counted")
	}

	again, err := New(ctx, e.store, e.pool, e.prices, e.reg, slog.New(slog.DiscardHandler), e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(again.Entries()); got != 2 {
		t.Errorf("reloaded %d entries", got)
	}
}

func TestNewestFirstAndPriceKeys(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	fired := 0
	e.catalog.OnPriceKeys(func() { fired++ })
	list := []upstream.Model{
		{ID: "claude-old", Released: time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)},
		{ID: "claude-undated"},
		{ID: "claude-x"},
		{ID: "claude-new", Released: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)},
	}
	e.kind.OnModels = func(*upstream.Account) ([]upstream.Model, error) { return list, nil }
	if err := e.catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	check := func(c *Catalog) {
		t.Helper()
		var got []string
		for _, en := range c.Entries() {
			got = append(got, en.ID+" "+en.CreatedAt)
		}
		want := []string{
			"claude-new 2026-09-21T00:00:00Z",
			"claude-x 2026-03-01T00:00:00Z", // models.dev
			"claude-old 2025-02-01T00:00:00Z",
			"claude-undated ",
		}
		if !slices.Equal(got, want) {
			t.Errorf("entries\n got %q\nwant %q", got, want)
		}
	}
	check(e.catalog)
	again, err := New(ctx, e.store, e.pool, e.prices, e.reg, slog.New(slog.DiscardHandler), e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	check(again)

	if fired != 1 {
		t.Errorf("new models fired the price-key hook %d times, want 1", fired)
	}
	if err := e.catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if fired != 1 {
		t.Errorf("an unchanged list fired the hook")
	}
	list = list[:2]
	if err := e.catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if fired != 2 {
		t.Errorf("a changed list fired the hook %d times in total, want 2", fired)
	}
}

// A model is priced by the price provider, else by the upstream's own list.
// A free upstream costs nothing; anything else has no price. The reload
// shows that the facts survive in the store.
func TestPricesAndFacts(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	own := upstream.Rates{Input: 0.24, Output: 0.96, CacheRead: 0.084, CacheWrite: 0.24}
	e.kind.ModelList = []upstream.Model{
		{ID: "claude-x", Rates: &upstream.Rates{Input: 9, Output: 9}},
		{ID: "claude-new", Rates: &own, Reasoning: new(false), Images: new(false)},
		{ID: "claude-internal", Hidden: true, Released: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
	}
	e.local.ModelList = []upstream.Model{{ID: "listed", Rates: &own}, {ID: "bare"}}
	if err := e.catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	check := func(c *Catalog) {
		t.Helper()
		got := map[string]Entry{}
		var order []string
		for _, en := range c.Entries() {
			got[en.ID] = en
			order = append(order, en.ID)
		}
		// The hidden model is the newest and still comes last.
		if want := []string{"claude-x", "claude-new", "claude-internal", "local/bare", "local/listed"}; !slices.Equal(order, want) {
			t.Fatalf("order = %q, want %q", order, want)
		}
		x, fresh, internal := got["claude-x"], got["claude-new"], got["claude-internal"]
		if x.Price == nil || *x.Price != (prices.Rates{Input: 1, Output: 5, CacheRead: 1, CacheWrite: 1}) ||
			x.Reasoning == nil || !*x.Reasoning || !slices.Equal(x.Input, []string{"text", "image"}) {
			t.Errorf("claude-x = %+v, want the price provider's price and facts", x)
		}
		if fresh.Price == nil || *fresh.Price != own || fresh.Reasoning == nil || *fresh.Reasoning || !slices.Equal(fresh.Input, []string{"text"}) {
			t.Errorf("claude-new = %+v, want what the upstream lists", fresh)
		}
		if !internal.Hidden || internal.Price != nil || x.Hidden {
			t.Errorf("claude-internal = %+v", internal)
		}
		if listed := got["local/listed"]; listed.Price == nil || *listed.Price != own {
			t.Errorf("local/listed = %+v", listed)
		}
		if bare := got["local/bare"]; bare.Price != nil || bare.Reasoning != nil || bare.Input != nil {
			t.Errorf("local/bare = %+v, want nothing claimed", bare)
		}
	}
	check(e.catalog)
	again, err := New(ctx, e.store, e.pool, e.prices, e.reg, slog.New(slog.DiscardHandler), e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	check(again)

	if p, ok := e.catalog.Price("fake", "claude-x[1m]"); !ok || p.Input != 1 {
		t.Errorf("price of claude-x[1m] = %+v, %v", p, ok)
	}
	for _, id := range [][2]string{{"fake", "claude-gone"}, {"local", "bare"}, {"nowhere", "m"}} {
		if p, ok := e.catalog.Price(id[0], id[1]); ok {
			t.Errorf("price of %s = %+v, want none", id, p)
		}
	}
	e.local.Provider = upstream.PriceFree
	if p, ok := e.catalog.Price("local", "bare"); !ok || p.Rates != (prices.Rates{}) {
		t.Errorf("free upstream: price %+v, %v", p, ok)
	}
	if p, _ := e.catalog.Price("local", "listed"); p.Rates != (prices.Rates{}) {
		t.Errorf("free upstream charges its listed price %+v", p)
	}
	if keys := e.catalog.PriceKeys(); !slices.Equal(keys, []string{"anthropic/claude-internal", "anthropic/claude-new", "anthropic/claude-x"}) {
		t.Errorf("price keys = %q", keys)
	}
}

func TestResolve(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.kind.ModelList = []upstream.Model{{ID: "claude-x"}}
	e.local.ModelList = []upstream.Model{{ID: "Qwen3-32B"}}
	if err := e.catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	none := pool.Target{}
	tests := []struct {
		format upstream.Format
		id     string
		want   pool.Target
	}{
		{upstream.Messages, "claude-x", pool.Target{Upstream: "fake", Model: "claude-x"}},
		{upstream.Messages, "Claude-X[1m]", pool.Target{Upstream: "fake", Model: "claude-x"}},
		{upstream.Chat, "local/qwen3-32b", pool.Target{Upstream: "local", Model: "Qwen3-32B"}},
		{upstream.Chat, "qwen3-32b", none},           // static ids carry the prefix
		{upstream.Messages, "local/qwen3-32b", none}, // local does not serve messages
		{upstream.Chat, "claude-x", none},            // fake does not serve chat
	}
	for _, tt := range tests {
		if got, found := e.catalog.Resolve(tt.format, tt.id); got != tt.want || found != (tt.want != none) {
			t.Errorf("Resolve(%s, %q) = %v, %v; want %v", tt.format, tt.id, got, found, tt.want)
		}
	}
	keys := e.catalog.PriceKeys()
	if !slices.Equal(keys, []string{"anthropic/claude-x"}) {
		t.Errorf("price keys = %v (a $0 upstream needs none)", keys)
	}
	var local Entry
	for _, en := range e.catalog.Entries() {
		if en.Upstream == "local" {
			local = en
		}
	}
	if local.ID != "local/Qwen3-32B" || local.UpstreamID != "Qwen3-32B" || !slices.Equal(local.Formats, []upstream.Format{upstream.Chat}) {
		t.Errorf("local entry = %+v", local)
	}
}

func TestRefreshMissAtMostOnceAMinute(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	before := e.kind.ModelCalls()
	e.catalog.RefreshMiss(ctx, upstream.Messages)
	e.catalog.RefreshMiss(ctx, upstream.Messages)
	if got := e.kind.ModelCalls() - before; got != 2 {
		t.Errorf("%d model calls, want one refresh of two accounts", got)
	}
	if e.local.ModelCalls() != 0 {
		t.Error("a messages miss refreshed a chat-only upstream")
	}
	e.clock.Add(time.Minute)
	e.catalog.RefreshMiss(ctx, upstream.Messages)
	if got := e.kind.ModelCalls() - before; got != 4 {
		t.Errorf("%d model calls after a minute, want a second refresh", got)
	}
}
