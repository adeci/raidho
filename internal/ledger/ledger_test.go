package ledger

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

var now = time.Date(2026, 11, 22, 10, 30, 30, 0, time.UTC)

type fixture struct {
	ledger           *Ledger
	laptop, agent    int64
	max1, max2, pro1 int64
}

func tokens(in, cr, cw, out int64) usage.Tokens {
	return usage.Tokens{Input: &in, CacheRead: &cr, CacheWrite: &cw, Output: &out}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{ledger: New(st.DB(), func() time.Time { return now })}
	f.laptop, _ = st.InsertKey(ctx, store.Key{Name: "laptop", Hash: []byte("h1"), CreatedAt: now, Cap: 16, Allow: []string{"*"}})
	f.agent, _ = st.InsertKey(ctx, store.Key{Name: "agent", Hash: []byte("h2"), CreatedAt: now, Cap: 16, Allow: []string{"*"}})
	f.max1, _ = st.InsertAccount(ctx, store.Account{Kind: "claude", Alias: "max-1"}, now)
	f.max2, _ = st.InsertAccount(ctx, store.Account{Kind: "claude", Alias: "max-2"}, now)
	f.pro1, _ = st.InsertAccount(ctx, store.Account{Kind: "codex", Alias: "pro-1"}, now)

	withReasoning := tokens(100, 1000, 50, 200)
	withReasoning.Reasoning = new(int64(20))
	rows := []Row{
		{
			RequestID: "req1", TS: now.Add(-30 * time.Second), KeyID: f.laptop, Session: "s1", Route: upstream.RouteMessages,
			Upstream: "claude", AccountID: f.max1, Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed,
			Sticky: "new", Tokens: withReasoning, CostMicros: new(int64(5000)), TTFT: new(int64(800)), Duration: 2 * time.Second,
		},
		{
			RequestID: "req2", TS: now.Add(-5 * time.Minute), KeyID: f.laptop, Route: upstream.RouteMessages,
			Upstream: "claude", AccountID: f.max2, Model: "claude-opus-5-5", Status: 429, Outcome: usage.Failed,
			ErrorCode: "rate_limit_error", Sticky: "new",
		},
		{
			RequestID: "req2", TS: now.Add(-5*time.Minute + time.Second), KeyID: f.laptop, Route: upstream.RouteMessages,
			Upstream: "claude", AccountID: f.max1, Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed,
			Sticky: "new", Tokens: tokens(10, 0, 0, 5),
		},
		{
			RequestID: "req3", TS: now.Add(-2 * time.Hour), KeyID: f.agent, Route: upstream.RouteResponses,
			Model: "gpt-6-sol", Status: 429, Outcome: Rejected, ErrorCode: "pool_saturated",
		},
		{
			RequestID: "req4", TS: now.Add(-26 * time.Hour), KeyID: f.agent, Route: upstream.RouteChat,
			Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
			Sticky: "new", Tokens: tokens(1000, 0, 0, 100), CostMicros: new(int64(0)),
		},
		{
			RequestID: "req5", TS: now.Add(-50 * time.Minute), KeyID: f.agent, Route: upstream.RouteResponses,
			Upstream: "codex", AccountID: f.pro1, Model: "gpt-6-sol", Status: 529, Outcome: usage.Failed,
			ErrorCode: "overloaded_error", Sticky: "key",
		},
		{
			RequestID: "old", TS: time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC), KeyID: f.laptop, Route: upstream.RouteChat,
			Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed, Tokens: tokens(7, 0, 0, 7), CostMicros: new(int64(0)),
		},
		{
			RequestID: "req6", TS: now.Add(-3 * time.Minute), KeyID: f.laptop, Route: upstream.RouteMessages,
			Upstream: "claude", AccountID: f.max1, Model: "claude-opus-5-5", Status: 200, Outcome: usage.Failed,
			ErrorCode: "refusal", Sticky: "bound",
		},
	}
	for _, r := range rows {
		if err := f.ledger.Insert(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestOverview(t *testing.T) {
	f := newFixture(t)
	o, err := f.ledger.Overview(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantToday := Totals{
		Requests: 5, Attempts: 6, Sessions: 1, Input: 110, CacheRead: 1000, CacheWrite: 50,
		Output: 205, Reasoning: 20, CostMicros: 5000, Unpriced: 1, Failed: 4,
	}
	if o.Today != wantToday {
		t.Errorf("today = %+v\nwant    %+v", o.Today, wantToday)
	}
	if o.TodayEvents != (Events{Overloaded: 1, Quota: 1, Policy: 1, Saturated: 1}) {
		t.Errorf("events = %+v", o.TodayEvents)
	}
	if o.Month.Requests != 6 || o.Month.Attempts != 7 || o.Month.Input != 1110 || o.Month.Output != 305 {
		t.Errorf("month = %+v", o.Month)
	}
	if o.Last60s.Attempts != 1 || o.Last60s.Input != 100 {
		t.Errorf("last 60 s = %+v", o.Last60s)
	}

	if o.Activity.Span != "1h" || o.Activity.BucketMS != 180_000 || len(o.Activity.Buckets) != 20 {
		t.Fatalf("activity = %+v", o.Activity)
	}
	if !o.Activity.Buckets[0].T.Equal(time.Date(2026, 11, 22, 9, 33, 0, 0, time.UTC)) {
		t.Fatalf("1h buckets start at %v, want 09:33:00", o.Activity.Buckets[0].T)
	}
	if !o.Activity.Buckets[19].T.Equal(time.Date(2026, 11, 22, 10, 30, 0, 0, time.UTC)) {
		t.Fatalf("1h last bucket starts at %v, want 10:30:00", o.Activity.Buckets[19].T)
	}
	checkBucket := func(i int, attempts map[string]int64, failed int64, ev Events) {
		t.Helper()
		m := o.Activity.Buckets[i]
		if !mapsEqual(m.Attempts, attempts) || m.Failed != failed || m.Events != ev {
			t.Errorf("bucket %d (%v) = %+v", i, m.T, m)
		}
	}
	checkBucket(19, map[string]int64{"claude": 1}, 0, Events{})
	checkBucket(18, map[string]int64{"claude": 1}, 1, Events{Policy: 1})
	checkBucket(17, map[string]int64{"claude": 2}, 1, Events{Quota: 1})
	checkBucket(2, map[string]int64{"codex": 1}, 1, Events{Overloaded: 1})
	checkBucket(10, map[string]int64{}, 0, Events{})

	if len(o.Quarters) != 48 || !o.Quarters[47].T.Equal(time.Date(2026, 11, 22, 10, 30, 0, 0, time.UTC)) {
		t.Fatalf("last quarter starts at %v", o.Quarters[47].T)
	}
	if q := o.Quarters[47]; q.Attempts["claude"] != 1 {
		t.Errorf("quarter 47 = %+v", q)
	}
	if q := o.Quarters[46]; q.Attempts["claude"] != 3 {
		t.Errorf("quarter 46 = %+v", q)
	}
	if q := o.Quarters[43]; q.Attempts["codex"] != 1 {
		t.Errorf("quarter 43 = %+v", q)
	}
}

func TestOverviewSpans(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	// Row strictly before the 30d window ([2026-10-24, 2026-11-23)) must be excluded.
	if err := f.ledger.Insert(ctx, Row{
		RequestID: "too-old", TS: time.Date(2026, 10, 23, 23, 59, 59, 0, time.UTC),
		KeyID: f.laptop, Route: upstream.RouteChat, Upstream: "local", Model: "local/qwen3",
		Status: 200, Outcome: usage.Completed,
	}); err != nil {
		t.Fatal(err)
	}

	checkBucket := func(t *testing.T, bs []Minute, i int, attempts map[string]int64, rejected, failed int64, ev Events) {
		t.Helper()
		b := bs[i]
		if !mapsEqual(b.Attempts, attempts) || b.Rejected != rejected || b.Failed != failed || b.Events != ev {
			t.Errorf("bucket %d (%v) = %+v; want attempts=%v rejected=%d failed=%d events=%+v",
				i, b.T, b, attempts, rejected, failed, ev)
		}
	}

	t.Run("default_empty_span", func(t *testing.T) {
		o, err := f.ledger.OverviewSpan(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		if o.Activity.Span != "1h" || o.Activity.BucketMS != 180_000 || len(o.Activity.Buckets) != 20 {
			t.Fatalf("activity = %+v", o.Activity)
		}
	})

	t.Run("6h", func(t *testing.T) {
		o, err := f.ledger.OverviewSpan(ctx, "6h")
		if err != nil {
			t.Fatal(err)
		}
		if o.Activity.Span != "6h" || o.Activity.BucketMS != 600_000 || len(o.Activity.Buckets) != 36 {
			t.Fatalf("activity meta = span:%q ms:%d len:%d", o.Activity.Span, o.Activity.BucketMS, len(o.Activity.Buckets))
		}
		if want := time.Date(2026, 11, 22, 4, 40, 0, 0, time.UTC); !o.Activity.Buckets[0].T.Equal(want) {
			t.Errorf("6h start = %v, want %v", o.Activity.Buckets[0].T, want)
		}
		if want := time.Date(2026, 11, 22, 10, 30, 0, 0, time.UTC); !o.Activity.Buckets[35].T.Equal(want) {
			t.Errorf("6h last = %v, want %v", o.Activity.Buckets[35].T, want)
		}
		checkBucket(t, o.Activity.Buckets, 35, map[string]int64{"claude": 1}, 0, 0, Events{})
		checkBucket(t, o.Activity.Buckets, 34, map[string]int64{"claude": 3}, 0, 2, Events{Quota: 1, Policy: 1})
		checkBucket(t, o.Activity.Buckets, 30, map[string]int64{"codex": 1}, 0, 1, Events{Overloaded: 1})
		checkBucket(t, o.Activity.Buckets, 23, map[string]int64{}, 1, 1, Events{Saturated: 1})
		checkBucket(t, o.Activity.Buckets, 0, map[string]int64{}, 0, 0, Events{})
	})

	t.Run("24h", func(t *testing.T) {
		o, err := f.ledger.OverviewSpan(ctx, "24h")
		if err != nil {
			t.Fatal(err)
		}
		if o.Activity.Span != "24h" || o.Activity.BucketMS != 1_800_000 || len(o.Activity.Buckets) != 48 {
			t.Fatalf("activity meta = span:%q ms:%d len:%d", o.Activity.Span, o.Activity.BucketMS, len(o.Activity.Buckets))
		}
		if want := time.Date(2026, 11, 21, 11, 0, 0, 0, time.UTC); !o.Activity.Buckets[0].T.Equal(want) {
			t.Errorf("24h start = %v, want %v", o.Activity.Buckets[0].T, want)
		}
		if want := time.Date(2026, 11, 22, 10, 30, 0, 0, time.UTC); !o.Activity.Buckets[47].T.Equal(want) {
			t.Errorf("24h last = %v, want %v", o.Activity.Buckets[47].T, want)
		}
		checkBucket(t, o.Activity.Buckets, 47, map[string]int64{"claude": 1}, 0, 0, Events{})
		checkBucket(t, o.Activity.Buckets, 46, map[string]int64{"claude": 3}, 0, 2, Events{Quota: 1, Policy: 1})
		checkBucket(t, o.Activity.Buckets, 45, map[string]int64{"codex": 1}, 0, 1, Events{Overloaded: 1})
		checkBucket(t, o.Activity.Buckets, 43, map[string]int64{}, 1, 1, Events{Saturated: 1})
		// req4 is 26h old, so total attempts+rejected in 24h must be 6.
		var total int64
		for _, b := range o.Activity.Buckets {
			total += b.Rejected
			for _, n := range b.Attempts {
				total += n
			}
		}
		if total != 6 {
			t.Errorf("24h total = %d, want 6", total)
		}
	})

	t.Run("7d", func(t *testing.T) {
		o, err := f.ledger.OverviewSpan(ctx, "7d")
		if err != nil {
			t.Fatal(err)
		}
		if o.Activity.Span != "7d" || o.Activity.BucketMS != 10_800_000 || len(o.Activity.Buckets) != 56 {
			t.Fatalf("activity meta = span:%q ms:%d len:%d", o.Activity.Span, o.Activity.BucketMS, len(o.Activity.Buckets))
		}
		if want := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC); !o.Activity.Buckets[0].T.Equal(want) {
			t.Errorf("7d start = %v, want %v", o.Activity.Buckets[0].T, want)
		}
		if want := time.Date(2026, 11, 22, 9, 0, 0, 0, time.UTC); !o.Activity.Buckets[55].T.Equal(want) {
			t.Errorf("7d last = %v, want %v", o.Activity.Buckets[55].T, want)
		}
		checkBucket(t, o.Activity.Buckets, 55, map[string]int64{"claude": 4, "codex": 1}, 0, 3, Events{Overloaded: 1, Quota: 1, Policy: 1})
		checkBucket(t, o.Activity.Buckets, 54, map[string]int64{}, 1, 1, Events{Saturated: 1})
		checkBucket(t, o.Activity.Buckets, 46, map[string]int64{"local": 1}, 0, 0, Events{})
		checkBucket(t, o.Activity.Buckets, 0, map[string]int64{}, 0, 0, Events{})
	})

	t.Run("30d", func(t *testing.T) {
		o, err := f.ledger.OverviewSpan(ctx, "30d")
		if err != nil {
			t.Fatal(err)
		}
		if o.Activity.Span != "30d" || o.Activity.BucketMS != 86_400_000 || len(o.Activity.Buckets) != 30 {
			t.Fatalf("activity meta = span:%q ms:%d len:%d", o.Activity.Span, o.Activity.BucketMS, len(o.Activity.Buckets))
		}
		if want := time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC); !o.Activity.Buckets[0].T.Equal(want) {
			t.Errorf("30d start = %v, want %v", o.Activity.Buckets[0].T, want)
		}
		if want := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC); !o.Activity.Buckets[29].T.Equal(want) {
			t.Errorf("30d today bucket = %v, want %v", o.Activity.Buckets[29].T, want)
		}
		checkBucket(t, o.Activity.Buckets, 29, map[string]int64{"claude": 4, "codex": 1}, 1, 4, Events{Overloaded: 1, Quota: 1, Policy: 1, Saturated: 1})
		checkBucket(t, o.Activity.Buckets, 28, map[string]int64{"local": 1}, 0, 0, Events{})
		checkBucket(t, o.Activity.Buckets, 7, map[string]int64{"local": 1}, 0, 0, Events{})
		checkBucket(t, o.Activity.Buckets, 0, map[string]int64{}, 0, 0, Events{})
		var total int64
		for _, b := range o.Activity.Buckets {
			total += b.Rejected
			for _, n := range b.Attempts {
				total += n
			}
		}
		if total != 8 {
			t.Errorf("30d total = %d, want 8 (too-old must be excluded)", total)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		for _, bad := range []string{"2h", "1H", "all", "365d"} {
			if _, err := f.ledger.OverviewSpan(ctx, bad); err == nil {
				t.Errorf("OverviewSpan(%q) succeeded, want error", bad)
			}
		}
	})
}

func TestOverviewEmpty(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	led := New(st.DB(), func() time.Time { return now })

	for _, tc := range []struct {
		span     string
		count    int
		bucketMS int64
	}{
		{"1h", 20, 180_000},
		{"6h", 36, 600_000},
		{"24h", 48, 1_800_000},
		{"7d", 56, 10_800_000},
		{"30d", 30, 86_400_000},
	} {
		o, err := led.OverviewSpan(ctx, tc.span)
		if err != nil {
			t.Fatalf("span %s: %v", tc.span, err)
		}
		if o.Activity.Span != tc.span || o.Activity.BucketMS != tc.bucketMS || len(o.Activity.Buckets) != tc.count {
			t.Errorf("span %s: got meta (%q, %d, %d)", tc.span, o.Activity.Span, o.Activity.BucketMS, len(o.Activity.Buckets))
		}
		for i, b := range o.Activity.Buckets {
			if b.Attempts == nil || len(b.Attempts) != 0 || b.TokensByUpstream != nil || b.CostByUpstream != nil || b.Rejected != 0 || b.Failed != 0 || b.Events != (Events{}) {
				t.Errorf("span %s bucket %d not clean empty: %+v", tc.span, i, b)
			}
		}
	}
}

func TestOverview30dDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("America/New_York tzdata unavailable:", err)
	}
	ctx := context.Background()

	t.Run("fall_back", func(t *testing.T) {
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		estNow := time.Date(2026, 11, 22, 12, 0, 0, 0, loc)
		led := New(st.DB(), func() time.Time { return estNow })

		for i, ts := range []time.Time{
			time.Date(2026, 10, 23, 23, 30, 0, 0, loc), // before window
			time.Date(2026, 10, 24, 0, 30, 0, 0, loc),  // bucket 0 (EDT)
			time.Date(2026, 10, 31, 23, 30, 0, 0, loc), // bucket 7 (EDT)
			time.Date(2026, 11, 1, 0, 30, 0, 0, loc),   // bucket 8 (EDT, 04:30Z)
			time.Date(2026, 11, 1, 23, 30, 0, 0, loc),  // bucket 8 (EST, 2026-11-02T04:30Z)
			time.Date(2026, 11, 22, 0, 30, 0, 0, loc),  // bucket 29 (today, EST)
		} {
			if err := led.Insert(ctx, Row{
				RequestID: "fb" + string(rune('0'+i)), TS: ts, Route: upstream.RouteChat,
				Upstream: "local", Model: "local/m", Status: 200, Outcome: usage.Completed,
			}); err != nil {
				t.Fatal(err)
			}
		}
		o, err := led.OverviewSpan(ctx, "30d")
		if err != nil {
			t.Fatal(err)
		}
		bs := o.Activity.Buckets
		if len(bs) != 30 {
			t.Fatalf("len = %d, want 30", len(bs))
		}
		if bs[0].T.Format(time.DateOnly) != "2026-10-24" || bs[8].T.Format(time.DateOnly) != "2026-11-01" || bs[29].T.Format(time.DateOnly) != "2026-11-22" {
			t.Fatalf("bucket dates = %s, %s, %s", bs[0].T.Format(time.DateOnly), bs[8].T.Format(time.DateOnly), bs[29].T.Format(time.DateOnly))
		}
		want := map[int]int64{0: 1, 7: 1, 8: 2, 29: 1}
		for i, b := range bs {
			if got := b.Attempts["local"]; got != want[i] {
				t.Errorf("bucket %d (%s): got %d, want %d", i, b.T.Format(time.DateOnly), got, want[i])
			}
		}
	})

	t.Run("spring_forward", func(t *testing.T) {
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		edtNow := time.Date(2026, 3, 20, 12, 0, 0, 0, loc)
		led := New(st.DB(), func() time.Time { return edtNow })

		for i, ts := range []time.Time{
			time.Date(2026, 3, 7, 23, 30, 0, 0, loc), // bucket 16 (EST, 2026-03-08T04:30Z)
			time.Date(2026, 3, 8, 0, 30, 0, 0, loc),  // bucket 17 (EST, 05:30Z)
			time.Date(2026, 3, 8, 23, 30, 0, 0, loc), // bucket 17 (EDT, 2026-03-09T03:30Z)
			time.Date(2026, 3, 9, 0, 30, 0, 0, loc),  // bucket 18 (EDT, 04:30Z)
			time.Date(2026, 3, 20, 11, 0, 0, 0, loc), // bucket 29 (today, EDT)
		} {
			if err := led.Insert(ctx, Row{
				RequestID: "sf" + string(rune('0'+i)), TS: ts, Route: upstream.RouteChat,
				Upstream: "local", Model: "local/m", Status: 200, Outcome: usage.Completed,
			}); err != nil {
				t.Fatal(err)
			}
		}
		o, err := led.OverviewSpan(ctx, "30d")
		if err != nil {
			t.Fatal(err)
		}
		bs := o.Activity.Buckets
		if bs[0].T.Format(time.DateOnly) != "2026-02-19" || bs[17].T.Format(time.DateOnly) != "2026-03-08" || bs[29].T.Format(time.DateOnly) != "2026-03-20" {
			t.Fatalf("bucket dates = %s, %s, %s", bs[0].T.Format(time.DateOnly), bs[17].T.Format(time.DateOnly), bs[29].T.Format(time.DateOnly))
		}
		want := map[int]int64{16: 1, 17: 2, 18: 1, 29: 1}
		for i, b := range bs {
			if got := b.Attempts["local"]; got != want[i] {
				t.Errorf("bucket %d (%s): got %d, want %d", i, b.T.Format(time.DateOnly), got, want[i])
			}
		}
	})
}

func TestUsage(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	today := Filter{Since: StartOfDay(now), Until: now.Add(time.Second)}
	labels := func(gs []Group) []string {
		var out []string
		for _, g := range gs {
			out = append(out, g.Label)
		}
		return out
	}

	byKey, total, err := f.ledger.Usage(ctx, today, "key")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(labels(byKey), []string{"laptop", "agent"}) || byKey[0].Requests != 3 || byKey[0].Attempts != 4 || byKey[1].Requests != 2 {
		t.Errorf("by key = %+v", byKey)
	}
	if total.Attempts != 6 {
		t.Errorf("total = %+v", total)
	}

	byAccount, _, _ := f.ledger.Usage(ctx, today, "account")
	got := map[string]int64{}
	for _, g := range byAccount {
		got[g.Label] = g.Attempts
	}
	if !mapsEqual(got, map[string]int64{"max-1": 3, "max-2": 1, "pro-1": 1, "(router)": 1}) {
		t.Errorf("by account = %v", got)
	}

	byDay, _, _ := f.ledger.Usage(ctx, Filter{Since: StartOfMonth(now)}, "day")
	if !slices.Equal(labels(byDay), []string{"2026-11-21", "2026-11-22"}) || byDay[0].Input != 1000 {
		t.Errorf("by day = %+v", byDay)
	}

	for _, tt := range []struct {
		f    Filter
		want int64
	}{
		{Filter{Since: StartOfDay(now), Key: "agent"}, 2},
		{Filter{Since: StartOfDay(now), Account: "max-1"}, 3},
		{Filter{Since: StartOfMonth(now), Account: "local"}, 1},
		{Filter{Since: StartOfMonth(now), Model: "local/qwen3"}, 1},
		{Filter{Since: StartOfMonth(now), RequestID: "req2"}, 2},
	} {
		if tot, err := f.ledger.totals(ctx, tt.f); err != nil || tot.Attempts != tt.want {
			t.Errorf("filter %+v: %d attempts, %v; want %d", tt.f, tot.Attempts, err, tt.want)
		}
	}
	if _, _, err := f.ledger.Usage(ctx, today, "weather"); err == nil {
		t.Error("grouping by nonsense accepted")
	}
}

func TestAttemptsPaging(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	today := Filter{Since: StartOfDay(now)}
	page, err := f.ledger.Attempts(ctx, today, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	ids := func(list []Attempt) []int64 {
		var out []int64
		for _, a := range list {
			out = append(out, a.ID)
		}
		return out
	}
	if !slices.Equal(ids(page), []int64{8, 6, 4}) {
		t.Fatalf("first page = %v", ids(page))
	}
	rest, _ := f.ledger.Attempts(ctx, today, page[2].ID, 3)
	if !slices.Equal(ids(rest), []int64{3, 2, 1}) {
		t.Fatalf("second page = %v", ids(rest))
	}
	first := rest[2]
	if first.Key != "laptop" || first.Account != "max-1" || *first.AccountID != f.max1 || *first.TTFT != 800 ||
		first.Duration != 2000 || *first.Reasoning != 20 || *first.CostMicros != 5000 || first.Sticky != "new" {
		t.Errorf("attempt 1 = %+v", first)
	}
	local, _ := f.ledger.Attempts(ctx, Filter{Since: StartOfMonth(now), Account: "local"}, 0, 10)
	if len(local) != 1 || local[0].Account != "local" || local[0].AccountID != nil {
		t.Errorf("static attempt = %+v", local)
	}
}

func TestPerAccountAndPerKey(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	members, err := f.ledger.MemberTotals(ctx, StartOfMonth(now))
	if err != nil {
		t.Fatal(err)
	}
	got := map[[2]any]int64{}
	for _, m := range members {
		got[[2]any{m.Upstream, m.AccountID}] = m.Attempts
	}
	want := map[[2]any]int64{{"claude", f.max1}: 3, {"claude", f.max2}: 1, {"codex", f.pro1}: 1, {"local", int64(0)}: 1}
	if len(got) != len(want) {
		t.Errorf("member totals = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("member %v = %d, want %d", k, got[k], v)
		}
	}
	keys, _ := f.ledger.KeyTotals(ctx, StartOfDay(now))
	if keys[f.laptop].Requests != 3 || keys[f.agent].Requests != 2 {
		t.Errorf("key totals = %+v", keys)
	}
	last, _ := f.ledger.KeysLastUsed(ctx)
	if !last[f.laptop].Equal(now.Add(-30*time.Second)) || !last[f.agent].Equal(now.Add(-50*time.Minute)) {
		t.Errorf("last used = %v", last)
	}
}

func TestReprice(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.ledger.Insert(ctx, Row{
		RequestID: "req7", TS: now, Route: upstream.RouteChat, Upstream: "local",
		Model: "local/mystery", Status: 200, Outcome: usage.Completed, Tokens: tokens(1, 0, 0, 1),
	})
	var asked []string
	cost := func(upstreamName, model string, route upstream.Route, tier string, t usage.Tokens) *int64 {
		asked = append(asked, upstreamName+" "+model)
		if model == "claude-opus-5-5" && route == upstream.RouteMessages {
			return new(usage.Val(t.Input)*7 + usage.Val(t.Output)*7)
		}
		return nil
	}
	n, err := f.ledger.Reprice(ctx, cost)
	if err != nil || n != 1 {
		t.Fatalf("repriced %d, %v", n, err)
	}
	tot, _ := f.ledger.totals(ctx, Filter{Since: StartOfDay(now)})
	if tot.Unpriced != 1 || tot.CostMicros != 5000+105 {
		t.Errorf("after reprice = %+v", tot)
	}
	slices.Sort(asked)
	if !slices.Equal(asked, []string{"claude claude-opus-5-5", "local local/mystery"}) {
		t.Errorf("asked for %v", asked)
	}
}

func TestRepriceBatched(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	led := New(st.DB(), func() time.Time { return now })
	for i := range 10 {
		if err := led.Insert(ctx, Row{
			RequestID: "r" + string(rune('a'+i)), TS: now.Add(time.Duration(i) * time.Second),
			Route: upstream.RouteChat, Upstream: "local", Model: "local/m",
			Status: 200, Outcome: usage.Completed, Tokens: tokens(10, 0, 0, 5),
		}); err != nil {
			t.Fatal(err)
		}
	}
	orig := repriceBatch
	repriceBatch = 3
	t.Cleanup(func() { repriceBatch = orig })

	n, err := led.Reprice(ctx, func(string, string, upstream.Route, string, usage.Tokens) *int64 {
		return new(int64(42))
	})
	if err != nil || n != 10 {
		t.Fatalf("repriced %d, %v; want 10", n, err)
	}
	tot, err := led.totals(ctx, Filter{Since: StartOfDay(now)})
	if err != nil || tot.Unpriced != 0 || tot.CostMicros != 420 {
		t.Errorf("after batched reprice = %+v, %v", tot, err)
	}
}

func TestUsageDayDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("America/New_York tzdata unavailable:", err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	// Clock is in November EST (-05:00), after fall-back.
	estNow := time.Date(2026, 11, 22, 12, 0, 0, 0, loc)
	led := New(st.DB(), func() time.Time { return estNow })

	// 2026-11-01 00:30 EDT is 2026-11-01T04:30Z (a static EST -5h offset would
	// wrongly shift it to 2026-10-31 23:30).
	// 2026-03-07 23:30 EST is 2026-03-08T04:30Z.
	// 2026-03-08 00:30 EST is 2026-03-08T05:30Z.
	// 2026-03-09 00:30 EDT is 2026-03-09T04:30Z (static EST -5h would wrongly
	// shift it to 2026-03-08 23:30).
	for i, ts := range []time.Time{
		time.Date(2026, 3, 7, 23, 30, 0, 0, loc),
		time.Date(2026, 3, 9, 0, 30, 0, 0, loc),
		time.Date(2026, 11, 1, 0, 30, 0, 0, loc),
		time.Date(2026, 11, 1, 23, 30, 0, 0, loc),
	} {
		if err := led.Insert(ctx, Row{
			RequestID: "dst" + string(rune('0'+i)), TS: ts, Route: upstream.RouteChat,
			Upstream: "local", Model: "local/m", Status: 200, Outcome: usage.Completed,
		}); err != nil {
			t.Fatal(err)
		}
	}
	groups, total, err := led.Usage(ctx, Filter{
		Since: time.Date(2026, 3, 1, 0, 0, 0, 0, loc),
		Until: time.Date(2026, 12, 1, 0, 0, 0, 0, loc),
	}, "day")
	if err != nil {
		t.Fatal(err)
	}
	if total.Attempts != 4 {
		t.Fatalf("total attempts = %d, want 4", total.Attempts)
	}
	got := map[string]int64{}
	for _, g := range groups {
		got[g.Label] = g.Attempts
	}
	want := map[string]int64{"2026-03-07": 1, "2026-03-09": 1, "2026-11-01": 2}
	if !mapsEqual(got, want) {
		t.Errorf("DST daily buckets = %v; want %v", got, want)
	}
}

func TestDisambiguatedLabels(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	led := New(st.DB(), func() time.Time { return now })

	// Revoke "laptop" and reuse the name.
	k1, err := st.InsertKey(ctx, store.Key{Name: "laptop", Hash: []byte("h1"), CreatedAt: now, Cap: 8, Allow: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeKey(ctx, "laptop", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	k2, err := st.InsertKey(ctx, store.Key{Name: "laptop", Hash: []byte("h2"), CreatedAt: now.Add(2 * time.Minute), Cap: 8, Allow: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}

	// Delete "max-1" and reuse the alias; also add a static upstream "local"
	// and a legacy account whose alias collides with "local".
	a1, err := st.InsertAccount(ctx, store.Account{Kind: "claude", Alias: "max-1"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteAccount(ctx, a1, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	a2, err := st.InsertAccount(ctx, store.Account{Kind: "claude", Alias: "max-1"}, now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertStaticUpstream(ctx, store.StaticUpstream{Name: "local", BaseURL: "http://local", Auth: "none", Formats: []string{"chat"}}, now); err != nil {
		t.Fatal(err)
	}
	aCollide, err := st.InsertAccount(ctx, store.Account{Kind: "claude", Alias: "local"}, now)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range []Row{
		{RequestID: "r1", TS: now, KeyID: k1, Route: upstream.RouteMessages, Upstream: "claude", AccountID: a1, Model: "m", Status: 200, Outcome: usage.Completed},
		{RequestID: "r2", TS: now.Add(time.Second), KeyID: k2, Route: upstream.RouteMessages, Upstream: "claude", AccountID: a2, Model: "m", Status: 200, Outcome: usage.Completed},
		{RequestID: "r3", TS: now.Add(2 * time.Second), KeyID: k2, Route: upstream.RouteChat, Upstream: "local", Model: "local/q", Status: 200, Outcome: usage.Completed},
		{RequestID: "r4", TS: now.Add(3 * time.Second), KeyID: k2, Route: upstream.RouteMessages, Upstream: "claude", AccountID: aCollide, Model: "m", Status: 200, Outcome: usage.Completed},
	} {
		if err := led.Insert(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	base := Filter{Since: StartOfDay(now)}
	byKey, _, err := led.Usage(ctx, base, "key")
	if err != nil {
		t.Fatal(err)
	}
	keyCounts := map[string]int64{}
	for _, g := range byKey {
		keyCounts[g.Label] = g.Attempts
	}
	if !mapsEqual(keyCounts, map[string]int64{"laptop": 3, "laptop (#1)": 1}) {
		t.Errorf("by key = %v", keyCounts)
	}
	if tot, _ := led.totals(ctx, Filter{Since: base.Since, Key: "laptop"}); tot.Attempts != 3 {
		t.Errorf("filter active laptop = %d, want 3", tot.Attempts)
	}
	if tot, _ := led.totals(ctx, Filter{Since: base.Since, Key: "laptop (#1)"}); tot.Attempts != 1 {
		t.Errorf("filter revoked laptop = %d, want 1", tot.Attempts)
	}

	byAcct, _, err := led.Usage(ctx, base, "account")
	if err != nil {
		t.Fatal(err)
	}
	acctCounts := map[string]int64{}
	for _, g := range byAcct {
		acctCounts[g.Label] = g.Attempts
	}
	wantAcct := map[string]int64{"max-1": 1, "max-1 (#1)": 1, "local": 1, "local (#3)": 1}
	if !mapsEqual(acctCounts, wantAcct) {
		t.Errorf("by account = %v; want %v", acctCounts, wantAcct)
	}
	for label, want := range wantAcct {
		list, err := led.Attempts(ctx, Filter{Since: base.Since, Account: label}, 0, 10)
		if err != nil || int64(len(list)) != want || list[0].Account != label {
			t.Errorf("filter account %q: got %+v, %v", label, list, err)
		}
	}

	models, err := led.ModelTotals(ctx, base.Since)
	if err != nil || len(models) != 2 {
		t.Errorf("ModelTotals = %+v, %v", models, err)
	}
}

func TestOverviewTokensAndCostByUpstream(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	// Add a row with CacheWriteLong and Reasoning to verify CacheWriteLong is included
	// while Reasoning (a subset of Output) is NOT double-counted.
	withLong := tokens(10, 20, 30, 40)
	withLong.CacheWriteLong = new(int64(50))
	withLong.Reasoning = new(int64(15))
	if err := f.ledger.Insert(ctx, Row{
		RequestID: "req-long", TS: now.Add(-30 * time.Second), KeyID: f.laptop,
		Route: upstream.RouteMessages, Upstream: "claude", AccountID: f.max1,
		Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed,
		Tokens: withLong, CostMicros: new(int64(2500)),
	}); err != nil {
		t.Fatal(err)
	}

	// 1h fixed 3m buckets: bucket 19 has req1 (1350 tok, 5000 cost) + req-long (150 tok, 2500 cost) = 1500 tok, 7500 cost.
	// bucket 17 has req2 (15 tok, unpriced -> cost omitted).
	// bucket 2 has req5 (codex 529 -> 0 tok, 0 cost -> both omitted).
	o1h, err := f.ledger.OverviewSpan(ctx, "1h")
	if err != nil {
		t.Fatal(err)
	}
	b1h := o1h.Activity.Buckets
	if !mapsEqual(b1h[19].TokensByUpstream, map[string]int64{"claude": 1500}) ||
		!mapsEqual(b1h[19].CostByUpstream, map[string]int64{"claude": 7500}) {
		t.Errorf("1h bucket 19 = tok:%v cost:%v", b1h[19].TokensByUpstream, b1h[19].CostByUpstream)
	}
	if !mapsEqual(b1h[17].TokensByUpstream, map[string]int64{"claude": 15}) || b1h[17].CostByUpstream != nil {
		t.Errorf("1h bucket 17 = tok:%v cost:%v", b1h[17].TokensByUpstream, b1h[17].CostByUpstream)
	}
	if b1h[2].TokensByUpstream != nil || b1h[2].CostByUpstream != nil {
		t.Errorf("1h bucket 2 (failed 0-token attempt) should omit tok/cost: %+v", b1h[2])
	}
	rawEmpty, err := json.Marshal(b1h[10])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawEmpty), "tokens_by_upstream") || strings.Contains(string(rawEmpty), "cost_by_upstream") {
		t.Errorf("empty minute leaked tok/cost maps in JSON: %s", rawEmpty)
	}

	// 30d daily buckets: today (29) has claude 1515 tok & 7500 cost, codex 0/0, rejected 0/0;
	// yesterday (28) has local 1100 tok & 0 cost (cost omitted); Oct 31 (7) has local 14 tok & 0 cost.
	o30d, err := f.ledger.OverviewSpan(ctx, "30d")
	if err != nil {
		t.Fatal(err)
	}
	b29 := o30d.Activity.Buckets[29]
	if !mapsEqual(b29.TokensByUpstream, map[string]int64{"claude": 1515}) ||
		!mapsEqual(b29.CostByUpstream, map[string]int64{"claude": 7500}) {
		t.Errorf("30d bucket 29 = tok:%v cost:%v", b29.TokensByUpstream, b29.CostByUpstream)
	}
	b28 := o30d.Activity.Buckets[28]
	if !mapsEqual(b28.TokensByUpstream, map[string]int64{"local": 1100}) || b28.CostByUpstream != nil {
		t.Errorf("30d bucket 28 (free upstream) = tok:%v cost:%v", b28.TokensByUpstream, b28.CostByUpstream)
	}
	b7 := o30d.Activity.Buckets[7]
	if !mapsEqual(b7.TokensByUpstream, map[string]int64{"local": 14}) || b7.CostByUpstream != nil {
		t.Errorf("30d bucket 7 = tok:%v cost:%v", b7.TokensByUpstream, b7.CostByUpstream)
	}
}

func TestUsageSeries(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	// Add a CacheWriteLong row on agent/claude so laptop and agent both have multi-model/long-write coverage.
	withLong := tokens(50, 200, 10, 40)
	withLong.CacheWriteLong = new(int64(25))
	withLong.Reasoning = new(int64(10))
	if err := f.ledger.Insert(ctx, Row{
		RequestID: "req-cwlong", TS: now.Add(-15 * time.Minute), KeyID: f.agent,
		Route: upstream.RouteMessages, Upstream: "claude", AccountID: f.max1,
		Model: "claude-sonnet-5-0", Status: 200, Outcome: usage.Completed,
		Tokens: withLong, CostMicros: new(int64(1200)),
	}); err != nil {
		t.Fatal(err)
	}
	// Row strictly before 30d window must be excluded.
	if err := f.ledger.Insert(ctx, Row{
		RequestID: "too-old", TS: time.Date(2026, 10, 23, 23, 59, 59, 0, time.UTC),
		KeyID: f.laptop, Route: upstream.RouteChat, Upstream: "local", Model: "local/qwen3",
		Status: 200, Outcome: usage.Completed, Tokens: tokens(99, 0, 0, 1), CostMicros: new(int64(99999)),
	}); err != nil {
		t.Fatal(err)
	}

	sumSlice := func(xs []int64) int64 {
		var s int64
		for _, x := range xs {
			s += x
		}
		return s
	}

	t.Run("default_7d_key", func(t *testing.T) {
		us, err := f.ledger.UsageSeries(ctx, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if us.Span != "7d" || us.By != "key" || us.BucketMS != 10_800_000 || len(us.Buckets) != 56 {
			t.Fatalf("meta = span:%q by:%q ms:%d buckets:%d", us.Span, us.By, us.BucketMS, len(us.Buckets))
		}
		// Must align identically with OverviewSpan("7d").
		ov, err := f.ledger.OverviewSpan(ctx, "7d")
		if err != nil {
			t.Fatal(err)
		}
		for i, b := range ov.Activity.Buckets {
			if us.Buckets[i] != b.T.UnixMilli() {
				t.Fatalf("bucket %d ts = %d, overview = %d", i, us.Buckets[i], b.T.UnixMilli())
			}
		}
		if len(us.Items) != 2 || us.Items[0].Key != "laptop" || us.Items[1].Key != "agent" {
			t.Fatalf("items = %+v", us.Items)
		}
		// laptop: req1 (1350 tok, 5000 cost), req2 (2 attempts, 15 tok, unpriced), req6 (0 tok, 0 cost).
		lap := us.Items[0]
		if lap.Upstream != "" || lap.RevokedAt != 0 || lap.Requests != 3 || lap.Attempts != 4 ||
			lap.Input != 110 || lap.CacheRead != 1000 || lap.CacheWrite != 50 || lap.Output != 205 ||
			lap.Tokens != 1365 || lap.CostMicros != 5000 || lap.Unpriced != 1 {
			t.Errorf("laptop = %+v", lap)
		}
		if len(lap.SeriesReq) != 56 || len(lap.SeriesTok) != 56 || len(lap.SeriesCost) != 56 {
			t.Fatalf("laptop series lens = %d/%d/%d", len(lap.SeriesReq), len(lap.SeriesTok), len(lap.SeriesCost))
		}
		if lap.SeriesReq[55] != 3 || lap.SeriesTok[55] != 1365 || lap.SeriesCost[55] != 5000 ||
			sumSlice(lap.SeriesReq) != 3 || sumSlice(lap.SeriesTok) != 1365 || sumSlice(lap.SeriesCost) != 5000 {
			t.Errorf("laptop series = req55:%d tok55:%d cost55:%d", lap.SeriesReq[55], lap.SeriesTok[55], lap.SeriesCost[55])
		}

		// agent: req-cwlong (325 tok incl 25 CacheWriteLong, 1200 cost), req4 (26h ago, bucket 46, 1100 tok, 0 cost), req5 (codex 529, 0 tok).
		// req3 (router rejection, upstream == "") must be excluded!
		ag := us.Items[1]
		if ag.Requests != 3 || ag.Attempts != 3 || ag.Input != 1050 || ag.CacheRead != 200 ||
			ag.CacheWrite != 35 || ag.Output != 140 || ag.Tokens != 1425 || ag.CostMicros != 1200 || ag.Unpriced != 0 {
			t.Errorf("agent = %+v", ag)
		}
		if ag.SeriesReq[55] != 2 || ag.SeriesTok[55] != 325 || ag.SeriesCost[55] != 1200 ||
			ag.SeriesReq[46] != 1 || ag.SeriesTok[46] != 1100 || ag.SeriesCost[46] != 0 {
			t.Errorf("agent series buckets 55/46 mismatch: req55=%d tok55=%d req46=%d tok46=%d",
				ag.SeriesReq[55], ag.SeriesTok[55], ag.SeriesReq[46], ag.SeriesTok[46])
		}

		// Flame for by=key: Tier 1 = keys, Tier 2 = models with Upstream populated, sorted by cost/tok/req/label.
		if len(us.Flame) != 2 || us.Flame[0].Label != "laptop" || us.Flame[0].Unpriced != 1 ||
			us.Flame[1].Label != "agent" || us.Flame[1].Unpriced != 0 {
			t.Fatalf("flame = %+v", us.Flame)
		}
		if len(us.Flame[0].Children) != 1 || us.Flame[0].Children[0] != (FlameLeaf{
			Label: "claude-opus-5-5", Upstream: "claude", Requests: 3, Tokens: 1365, CostMicros: 5000, Unpriced: 1,
		}) {
			t.Errorf("laptop flame children = %+v", us.Flame[0].Children)
		}
		wantAgChildren := []FlameLeaf{
			{Label: "claude-sonnet-5-0", Upstream: "claude", Requests: 1, Tokens: 325, CostMicros: 1200},
			{Label: "local/qwen3", Upstream: "local", Requests: 1, Tokens: 1100, CostMicros: 0},
			{Label: "gpt-6-sol", Upstream: "codex", Requests: 1, Tokens: 0, CostMicros: 0},
		}
		if !slices.Equal(us.Flame[1].Children, wantAgChildren) {
			t.Errorf("agent flame children = %+v\nwant %+v", us.Flame[1].Children, wantAgChildren)
		}
	})

	t.Run("24h_by_key_and_model_consistency", func(t *testing.T) {
		byKey, err := f.ledger.UsageSeries(ctx, "24h", "key")
		if err != nil {
			t.Fatal(err)
		}
		byModel, err := f.ledger.UsageSeries(ctx, "24h", "model")
		if err != nil {
			t.Fatal(err)
		}
		if byKey.BucketMS != 1_800_000 || len(byKey.Buckets) != 48 || len(byModel.Buckets) != 48 {
			t.Fatalf("24h buckets = %d / %d", len(byKey.Buckets), len(byModel.Buckets))
		}
		// req4 (26h old) must be excluded in 24h.
		var kReq, kTok, kCost, mReq, mTok, mCost int64
		for _, it := range byKey.Items {
			kReq += it.Requests
			kTok += it.Tokens
			kCost += it.CostMicros
		}
		for _, it := range byModel.Items {
			mReq += it.Requests
			mTok += it.Tokens
			mCost += it.CostMicros
		}
		if kReq != 5 || kReq != mReq || kTok != 1690 || kTok != mTok || kCost != 6200 || kCost != mCost {
			t.Errorf("24h totals mismatch: key=(%d,%d,%d) model=(%d,%d,%d)", kReq, kTok, kCost, mReq, mTok, mCost)
		}
		// by=model items have Upstream set and sorted: claude-opus-5-5 (5000), claude-sonnet-5-0 (1200), gpt-6-sol (0).
		if len(byModel.Items) != 3 ||
			byModel.Items[0].Key != "claude-opus-5-5" || byModel.Items[0].Upstream != "claude" ||
			byModel.Items[1].Key != "claude-sonnet-5-0" || byModel.Items[1].Upstream != "claude" ||
			byModel.Items[2].Key != "gpt-6-sol" || byModel.Items[2].Upstream != "codex" {
			t.Errorf("24h byModel items = %+v", byModel.Items)
		}
		// Flame in by=model: Tier 1 = providers (claude, codex), Tier 2 = models under provider.
		if len(byModel.Flame) != 2 ||
			byModel.Flame[0].Label != "claude" || byModel.Flame[0].Upstream != "claude" ||
			byModel.Flame[0].Requests != 4 || byModel.Flame[0].Tokens != 1690 || byModel.Flame[0].CostMicros != 6200 ||
			byModel.Flame[0].Unpriced != 1 || len(byModel.Flame[0].Children) != 2 ||
			byModel.Flame[0].Children[0].Unpriced != 1 || byModel.Flame[0].Children[1].Unpriced != 0 ||
			byModel.Flame[1].Label != "codex" || byModel.Flame[1].Upstream != "codex" ||
			byModel.Flame[1].Requests != 1 || byModel.Flame[1].Unpriced != 0 || len(byModel.Flame[1].Children) != 1 {
			t.Errorf("24h byModel flame = %+v", byModel.Flame)
		}
	})

	t.Run("30d_by_model", func(t *testing.T) {
		us, err := f.ledger.UsageSeries(ctx, "30d", "model")
		if err != nil {
			t.Fatal(err)
		}
		if us.BucketMS != 86_400_000 || len(us.Buckets) != 30 {
			t.Fatalf("30d meta = ms:%d len:%d", us.BucketMS, len(us.Buckets))
		}
		// local/qwen3 has req4 (bucket 28: 1100 tok) and old (Oct 31, bucket 7: 14 tok); too-old (Oct 23) excluded!
		var qwen *UsageSeriesItem
		for i := range us.Items {
			if us.Items[i].Key == "local/qwen3" {
				qwen = &us.Items[i]
			}
		}
		if qwen == nil || qwen.Requests != 2 || qwen.Tokens != 1114 ||
			qwen.SeriesTok[28] != 1100 || qwen.SeriesTok[7] != 14 || sumSlice(qwen.SeriesTok) != 1114 {
			t.Errorf("30d local/qwen3 = %+v", qwen)
		}
	})

	t.Run("invalid", func(t *testing.T) {
		for _, badSpan := range []string{"1h", "6h", "all", "365d"} {
			if _, err := f.ledger.UsageSeries(ctx, badSpan, "key"); err == nil {
				t.Errorf("UsageSeries(%q, key) succeeded, want error", badSpan)
			}
		}
		for _, badBy := range []string{"account", "day", "weather"} {
			if _, err := f.ledger.UsageSeries(ctx, "7d", badBy); err == nil {
				t.Errorf("UsageSeries(7d, %q) succeeded, want error", badBy)
			}
		}
	})
}

func TestUsageSeriesEmpty(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	led := New(st.DB(), func() time.Time { return now })

	for _, span := range []struct {
		name     string
		count    int
		bucketMS int64
	}{
		{"24h", 48, 1_800_000},
		{"7d", 56, 10_800_000},
		{"30d", 30, 86_400_000},
	} {
		for _, by := range []string{"key", "model"} {
			us, err := led.UsageSeries(ctx, span.name, by)
			if err != nil {
				t.Fatalf("%s/%s: %v", span.name, by, err)
			}
			if us.Span != span.name || us.By != by || us.BucketMS != span.bucketMS || len(us.Buckets) != span.count {
				t.Errorf("%s/%s meta = (%q, %q, %d, len=%d)", span.name, by, us.Span, us.By, us.BucketMS, len(us.Buckets))
			}
			if us.Items == nil || len(us.Items) != 0 || us.Flame == nil || len(us.Flame) != 0 {
				t.Errorf("%s/%s expected empty non-nil slices, got items=%#v flame=%#v", span.name, by, us.Items, us.Flame)
			}
			raw, err := json.Marshal(us)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"items":[]`) || !strings.Contains(string(raw), `"flame":[]`) {
				t.Errorf("%s/%s empty slices serialized as null: %s", span.name, by, raw)
			}
		}
	}
}

func TestUsageSeries30dDST(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("America/New_York tzdata unavailable:", err)
	}
	ctx := context.Background()

	runCase := func(t *testing.T, clockNow time.Time, timestamps []time.Time, wantBuckets map[int]int64) {
		t.Helper()
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		led := New(st.DB(), func() time.Time { return clockNow })
		for i, ts := range timestamps {
			if err := led.Insert(ctx, Row{
				RequestID: "dst" + string(rune('0'+i)), TS: ts, Route: upstream.RouteChat,
				Upstream: "local", Model: "local/m", Status: 200, Outcome: usage.Completed,
				Tokens: tokens(100, 0, 0, 50), CostMicros: new(int64(700)),
			}); err != nil {
				t.Fatal(err)
			}
		}
		ov, err := led.OverviewSpan(ctx, "30d")
		if err != nil {
			t.Fatal(err)
		}
		for _, by := range []string{"key", "model"} {
			us, err := led.UsageSeries(ctx, "30d", by)
			if err != nil {
				t.Fatalf("by=%s: %v", by, err)
			}
			if len(us.Buckets) != 30 {
				t.Fatalf("by=%s: len(buckets) = %d", by, len(us.Buckets))
			}
			for i, b := range ov.Activity.Buckets {
				if us.Buckets[i] != b.T.UnixMilli() {
					t.Errorf("by=%s bucket %d ts = %d, want %d", by, i, us.Buckets[i], b.T.UnixMilli())
				}
			}
			if len(us.Items) != 1 {
				t.Fatalf("by=%s: items = %+v", by, us.Items)
			}
			it := us.Items[0]
			if by == "key" && it.Key != "(none)" {
				t.Errorf("null key_id label = %q, want (none)", it.Key)
			}
			for i := range 30 {
				want := wantBuckets[i]
				if it.SeriesReq[i] != want || it.SeriesTok[i] != want*150 || it.SeriesCost[i] != want*700 {
					t.Errorf("by=%s bucket %d: got (%d, %d, %d), want (%d, %d, %d)",
						by, i, it.SeriesReq[i], it.SeriesTok[i], it.SeriesCost[i], want, want*150, want*700)
				}
			}
		}
	}

	t.Run("fall_back", func(t *testing.T) {
		runCase(t,
			time.Date(2026, 11, 22, 12, 0, 0, 0, loc),
			[]time.Time{
				time.Date(2026, 10, 23, 23, 30, 0, 0, loc), // before window
				time.Date(2026, 10, 24, 0, 30, 0, 0, loc),  // bucket 0 (EDT)
				time.Date(2026, 10, 31, 23, 30, 0, 0, loc), // bucket 7 (EDT)
				time.Date(2026, 11, 1, 0, 30, 0, 0, loc),   // bucket 8 (EDT)
				time.Date(2026, 11, 1, 23, 30, 0, 0, loc),  // bucket 8 (EST)
				time.Date(2026, 11, 22, 0, 30, 0, 0, loc),  // bucket 29 (today, EST)
			},
			map[int]int64{0: 1, 7: 1, 8: 2, 29: 1},
		)
	})

	t.Run("spring_forward", func(t *testing.T) {
		runCase(t,
			time.Date(2026, 3, 20, 12, 0, 0, 0, loc),
			[]time.Time{
				time.Date(2026, 3, 7, 23, 30, 0, 0, loc), // bucket 16 (EST)
				time.Date(2026, 3, 8, 0, 30, 0, 0, loc),  // bucket 17 (EST)
				time.Date(2026, 3, 8, 23, 30, 0, 0, loc), // bucket 17 (EDT)
				time.Date(2026, 3, 9, 0, 30, 0, 0, loc),  // bucket 18 (EDT)
				time.Date(2026, 3, 20, 11, 0, 0, 0, loc), // bucket 29 (today, EDT)
			},
			map[int]int64{16: 1, 17: 2, 18: 1, 29: 1},
		)
	})
}

func TestUsageSeriesDisambiguatedRevokedKeys(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	led := New(st.DB(), func() time.Time { return now })

	revokedAt1 := now.Add(-10 * time.Minute)
	revokedAtSolo := now.Add(-5 * time.Minute)
	k1, err := st.InsertKey(ctx, store.Key{Name: "laptop", Hash: []byte("h1"), CreatedAt: now.Add(-time.Hour), Cap: 8, Allow: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeKey(ctx, "laptop", revokedAt1); err != nil {
		t.Fatal(err)
	}
	k2, err := st.InsertKey(ctx, store.Key{Name: "laptop", Hash: []byte("h2"), CreatedAt: now.Add(-9 * time.Minute), Cap: 8, Allow: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	kSolo, err := st.InsertKey(ctx, store.Key{Name: "old-agent", Hash: []byte("h3"), CreatedAt: now.Add(-time.Hour), Cap: 8, Allow: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeKey(ctx, "old-agent", revokedAtSolo); err != nil {
		t.Fatal(err)
	}
	// Revoked key with zero activity in the window must not appear.
	if _, err := st.InsertKey(ctx, store.Key{Name: "idle-revoked", Hash: []byte("h4"), CreatedAt: now.Add(-time.Hour), Cap: 8, Allow: []string{"*"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeKey(ctx, "idle-revoked", revokedAtSolo); err != nil {
		t.Fatal(err)
	}

	for _, r := range []Row{
		{RequestID: "r1", TS: now.Add(-20 * time.Minute), KeyID: k1, Route: upstream.RouteMessages, Upstream: "claude", Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed, Tokens: tokens(10, 0, 0, 5), CostMicros: new(int64(300))},
		{RequestID: "r2", TS: now.Add(-2 * time.Minute), KeyID: k2, Route: upstream.RouteMessages, Upstream: "claude", Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed, Tokens: tokens(20, 0, 0, 10), CostMicros: new(int64(900))},
		{RequestID: "r3", TS: now.Add(-6 * time.Minute), KeyID: kSolo, Route: upstream.RouteChat, Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed, Tokens: tokens(100, 0, 0, 20), CostMicros: new(int64(0))},
		// Router rejection (empty upstream) and empty model must be excluded.
		{RequestID: "r4", TS: now.Add(-1 * time.Minute), KeyID: k1, Route: upstream.RouteMessages, Model: "claude-opus-5-5", Status: 429, Outcome: Rejected, ErrorCode: "pool_saturated"},
		{RequestID: "r5", TS: now.Add(-1 * time.Minute), KeyID: k2, Route: upstream.RouteMessages, Upstream: "claude", Model: "", Status: 400, Outcome: usage.Failed},
	} {
		if err := led.Insert(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	us, err := led.UsageSeries(ctx, "24h", "key")
	if err != nil {
		t.Fatal(err)
	}
	if len(us.Items) != 3 || len(us.Flame) != 3 {
		t.Fatalf("got %d items / %d flame, want 3: %+v", len(us.Items), len(us.Flame), us.Items)
	}
	// Sorted by cost DESC: laptop (900), laptop (#1) (300), old-agent (0, 120 tok).
	want := []struct {
		key       string
		revokedAt int64
		req       int64
		cost      int64
	}{
		{"laptop", 0, 1, 900},
		{"laptop (#1)", revokedAt1.UnixMilli(), 1, 300},
		{"old-agent", revokedAtSolo.UnixMilli(), 1, 0},
	}
	for i, w := range want {
		it, fl := us.Items[i], us.Flame[i]
		if it.Key != w.key || it.RevokedAt != w.revokedAt || it.Requests != w.req || it.CostMicros != w.cost {
			t.Errorf("item %d = %+v, want %+v", i, it, w)
		}
		if fl.Label != w.key || fl.RevokedAt != w.revokedAt || fl.Requests != w.req || fl.CostMicros != w.cost || len(fl.Children) != 1 {
			t.Errorf("flame %d = %+v, want %+v", i, fl, w)
		}
	}
}

func TestHeatmap(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	// Row 400 days old: outside default 365d, inside 730d.
	if err := f.ledger.Insert(ctx, Row{
		RequestID: "ancient", TS: now.AddDate(0, 0, -400), KeyID: f.laptop,
		Route: upstream.RouteChat, Upstream: "local", Model: "local/qwen3",
		Status: 200, Outcome: usage.Completed, Tokens: tokens(200, 0, 0, 50), CostMicros: new(int64(9000)),
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("default_365d", func(t *testing.T) {
		hm, err := f.ledger.Heatmap(ctx, 0, Filter{})
		if err != nil {
			t.Fatal(err)
		}
		if hm.Days != 365 || !hm.Now.Equal(now) {
			t.Fatalf("meta = days:%d now:%v", hm.Days, hm.Now)
		}
		// Fixture has 3 active days within 365d:
		// 2026-10-31: old (1 req, 14 tok, 0 cost)
		// 2026-11-21: req4 (1 req, 1100 tok, 0 cost)
		// 2026-11-22: req1, req2, req5, req6 (4 req — req3 is router rejection upstream=="" and excluded!),
		//             1365 tok, 5000 cost, 1 unpriced.
		want := []HeatmapDay{
			{Day: "2026-10-31", Requests: 1, Tokens: 14, CostMicros: 0},
			{Day: "2026-11-21", Requests: 1, Tokens: 1100, CostMicros: 0},
			{Day: "2026-11-22", Requests: 4, Tokens: 1365, CostMicros: 5000, Unpriced: 1},
		}
		if !slices.Equal(hm.Cells, want) || hm.MaxCost != 5000 || hm.MaxTokens != 1365 {
			t.Errorf("heatmap = maxCost:%d maxTok:%d cells:%+v\nwant %+v", hm.MaxCost, hm.MaxTokens, hm.Cells, want)
		}
	})

	t.Run("clamping", func(t *testing.T) {
		hmShort, err := f.ledger.Heatmap(ctx, 3, Filter{})
		if err != nil {
			t.Fatal(err)
		}
		if hmShort.Days != 7 || len(hmShort.Cells) != 2 {
			t.Errorf("days=3 clamped = days:%d cells:%+v", hmShort.Days, hmShort.Cells)
		}
		hmLong, err := f.ledger.Heatmap(ctx, 999, Filter{})
		if err != nil {
			t.Fatal(err)
		}
		if hmLong.Days != 730 || len(hmLong.Cells) != 4 || hmLong.MaxCost != 9000 {
			t.Errorf("days=999 clamped = days:%d maxCost:%d cells:%+v", hmLong.Days, hmLong.MaxCost, hmLong.Cells)
		}
	})

	t.Run("filters", func(t *testing.T) {
		byKey, err := f.ledger.Heatmap(ctx, 365, Filter{Key: "agent"})
		if err != nil {
			t.Fatal(err)
		}
		// agent has req4 (2026-11-21, 1100 tok) and req5 (2026-11-22, 0 tok); req3 excluded.
		wantAgent := []HeatmapDay{
			{Day: "2026-11-21", Requests: 1, Tokens: 1100, CostMicros: 0},
			{Day: "2026-11-22", Requests: 1, Tokens: 0, CostMicros: 0},
		}
		if !slices.Equal(byKey.Cells, wantAgent) || byKey.MaxTokens != 1100 || byKey.MaxCost != 0 {
			t.Errorf("byKey = %+v", byKey)
		}
		byModel, err := f.ledger.Heatmap(ctx, 365, Filter{Model: "local/qwen3"})
		if err != nil {
			t.Fatal(err)
		}
		if len(byModel.Cells) != 2 || byModel.Cells[0].Day != "2026-10-31" || byModel.Cells[1].Day != "2026-11-21" {
			t.Errorf("byModel = %+v", byModel.Cells)
		}
		byAcct, err := f.ledger.Heatmap(ctx, 365, Filter{Account: "max-1"})
		if err != nil {
			t.Fatal(err)
		}
		if len(byAcct.Cells) != 1 || byAcct.Cells[0] != (HeatmapDay{Day: "2026-11-22", Requests: 3, Tokens: 1365, CostMicros: 5000, Unpriced: 1}) {
			t.Errorf("byAcct = %+v", byAcct.Cells)
		}
		byStatic, err := f.ledger.Heatmap(ctx, 365, Filter{Account: "local"})
		if err != nil {
			t.Fatal(err)
		}
		if len(byStatic.Cells) != 2 {
			t.Errorf("byStatic = %+v", byStatic.Cells)
		}
		none, err := f.ledger.Heatmap(ctx, 365, Filter{Model: "no-such-model"})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(none)
		if none.Cells == nil || len(none.Cells) != 0 || !strings.Contains(string(raw), `"cells":[]`) {
			t.Errorf("empty heatmap = %s", raw)
		}
	})

	t.Run("dst_and_disambiguated_key", func(t *testing.T) {
		loc, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Skip("America/New_York tzdata unavailable:", err)
		}
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		clockNow := time.Date(2026, 11, 22, 12, 0, 0, 0, loc)
		led := New(st.DB(), func() time.Time { return clockNow })
		k1, _ := st.InsertKey(ctx, store.Key{Name: "dup", Hash: []byte("h1"), CreatedAt: clockNow.Add(-time.Hour), Cap: 4, Allow: []string{"*"}})
		_ = st.RevokeKey(ctx, "dup", clockNow.Add(-30*time.Minute))
		k2, _ := st.InsertKey(ctx, store.Key{Name: "dup", Hash: []byte("h2"), CreatedAt: clockNow.Add(-15 * time.Minute), Cap: 4, Allow: []string{"*"}})
		for _, r := range []Row{
			{RequestID: "d1", TS: time.Date(2026, 11, 1, 0, 30, 0, 0, loc), KeyID: k1, Route: upstream.RouteChat, Upstream: "local", Model: "local/m", Status: 200, Outcome: usage.Completed, Tokens: tokens(10, 0, 0, 5), CostMicros: new(int64(100))},
			{RequestID: "d2", TS: time.Date(2026, 11, 1, 23, 30, 0, 0, loc), KeyID: k1, Route: upstream.RouteChat, Upstream: "local", Model: "local/m", Status: 200, Outcome: usage.Completed, Tokens: tokens(20, 0, 0, 5), CostMicros: new(int64(200))},
			{RequestID: "d3", TS: time.Date(2026, 11, 2, 0, 30, 0, 0, loc), KeyID: k2, Route: upstream.RouteChat, Upstream: "local", Model: "local/m", Status: 200, Outcome: usage.Completed, Tokens: tokens(30, 0, 0, 5), CostMicros: new(int64(300))},
		} {
			if err := led.Insert(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		hmOld, err := led.Heatmap(ctx, 30, Filter{Key: "dup (#1)"})
		if err != nil {
			t.Fatal(err)
		}
		wantOld := []HeatmapDay{{Day: "2026-11-01", Requests: 2, Tokens: 40, CostMicros: 300}}
		if !slices.Equal(hmOld.Cells, wantOld) {
			t.Errorf("disambiguated key heatmap = %+v, want %+v", hmOld.Cells, wantOld)
		}
		hmNew, err := led.Heatmap(ctx, 30, Filter{Key: "dup"})
		if err != nil {
			t.Fatal(err)
		}
		wantNew := []HeatmapDay{{Day: "2026-11-02", Requests: 1, Tokens: 35, CostMicros: 300}}
		if !slices.Equal(hmNew.Cells, wantNew) {
			t.Errorf("active key heatmap = %+v, want %+v", hmNew.Cells, wantNew)
		}
	})
}

func mapsEqual[K comparable](a, b map[K]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestScrubLedgerStatsAndFilter(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	led := New(st.DB(), func() time.Time { return now })
	kID, _ := st.InsertKey(ctx, store.Key{Name: "agent", Hash: []byte("h1"), CreatedAt: now, Cap: 8, Allow: []string{"*"}, Scrub: "redact"})

	rows := []Row{
		// Clean request today.
		{RequestID: "clean-1", TS: now.Add(-10 * time.Minute), KeyID: kID, Route: upstream.RouteMessages, Upstream: "claude", Model: "claude-x", Status: 200, Outcome: usage.Completed},
		// Redacted request with 2 failover attempts today (same request_id, must count once).
		{
			RequestID: "redact-retry", TS: now.Add(-5 * time.Minute), KeyID: kID, Route: upstream.RouteMessages, Upstream: "claude", Model: "claude-x",
			Status: 503, Outcome: usage.Failed, ErrorCode: "overloaded_error",
			ScrubHits: 3, ScrubRules: map[string]int{"github_pat": 2, "aws_access_key": 1},
		},
		{
			RequestID: "redact-retry", TS: now.Add(-5*time.Minute + time.Second), KeyID: kID, Route: upstream.RouteMessages, Upstream: "claude", Model: "claude-x",
			Status: 200, Outcome: usage.Completed,
			ScrubHits: 3, ScrubRules: map[string]int{"github_pat": 2, "aws_access_key": 1},
		},
		// Blocked request today.
		{
			RequestID: "blocked-1", TS: now.Add(-2 * time.Minute), KeyID: kID, Route: upstream.RouteMessages, Model: "claude-x",
			Status: 400, Outcome: Rejected, ErrorCode: "secret_blocked",
			ScrubHits: 2, ScrubRules: map[string]int{"github_pat": 1, "slack_token": 1},
		},
		// Earlier this month (yesterday).
		{
			RequestID: "month-1", TS: now.Add(-26 * time.Hour), KeyID: kID, Route: upstream.RouteMessages, Upstream: "claude", Model: "claude-x",
			Status: 200, Outcome: usage.Completed,
			ScrubHits: 1, ScrubRules: map[string]int{"aws_access_key": 1},
		},
		// Prior month (must be excluded from month stats).
		{
			RequestID: "prev-month", TS: time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC), KeyID: kID, Route: upstream.RouteMessages, Upstream: "claude", Model: "claude-x",
			Status: 200, Outcome: usage.Completed,
			ScrubHits: 5, ScrubRules: map[string]int{"stripe_key": 5},
		},
	}
	for _, r := range rows {
		if err := led.Insert(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	// Clean row stored NULL scrub_rules.
	var nullRules *string
	if err := st.DB().QueryRowContext(ctx, `SELECT scrub_rules FROM attempts WHERE request_id = 'clean-1'`).Scan(&nullRules); err != nil {
		t.Fatal(err)
	}
	if nullRules != nil {
		t.Fatalf("clean row scrub_rules = %q, want NULL", *nullRules)
	}

	// Totals.ScrubbedRequests deduplicates by request_id.
	ov, err := led.Overview(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Today.ScrubbedRequests != 2 || ov.Month.ScrubbedRequests != 3 {
		t.Fatalf("ScrubbedRequests today=%d month=%d, want 2/3", ov.Today.ScrubbedRequests, ov.Month.ScrubbedRequests)
	}

	// Filter{Scrubbed: true} excludes clean-1 and JSON output never includes rule names.
	list, err := led.Attempts(ctx, Filter{Since: StartOfDay(now), Scrubbed: true}, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("scrubbed attempts today = %d, want 3", len(list))
	}
	for _, a := range list {
		if a.ScrubHits <= 0 || len(a.ScrubRules) == 0 {
			t.Fatalf("attempt missing scrub fields: %+v", a)
		}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		for _, secretRule := range []string{"github_pat", "aws_access_key", "slack_token", "scrub_rules"} {
			if strings.Contains(string(raw), secretRule) {
				t.Fatalf("Attempt JSON leaked %q: %s", secretRule, raw)
			}
		}
	}

	// ScrubStats deduplicates failover attempts and separates today/month/blocked.
	stats, err := led.ScrubStats(ctx, StartOfDay(now), StartOfMonth(now))
	if err != nil {
		t.Fatal(err)
	}
	if stats.TodayRequests != 2 || stats.TodayHits != 5 || stats.BlockedToday != 1 ||
		stats.MonthRequests != 3 || stats.MonthHits != 6 || stats.BlockedMonth != 1 {
		t.Fatalf("ScrubStats = %+v", stats)
	}
	wantRules := []RuleStat{
		{Rule: "github_pat", Hits: 3, Blocked: 1},
		{Rule: "aws_access_key", Hits: 2, Blocked: 0},
		{Rule: "slack_token", Hits: 1, Blocked: 1},
	}
	if !slices.Equal(stats.ByRule, wantRules) {
		t.Fatalf("ByRule = %+v, want %+v", stats.ByRule, wantRules)
	}

	// Verify attempts_scrubbed partial index is used.
	planRows, err := st.DB().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT request_id, ts, scrub_hits, COALESCE(error_code, ''), COALESCE(scrub_rules, '') FROM attempts WHERE scrub_hits > 0 AND ts >= ?`, StartOfMonth(now).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	defer planRows.Close()
	var plan strings.Builder
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "\n")
	}
	if !strings.Contains(plan.String(), "attempts_scrubbed") {
		t.Fatalf("query plan did not use attempts_scrubbed:\n%s", plan.String())
	}
}

func TestHeadlineCacheAndInvalidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var clockMu sync.Mutex
	cur := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		cur = cur.Add(d)
		clockMu.Unlock()
	}

	led := New(st.DB(), getNow)

	h1, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h1.Seq <= 0 || h1.Today.Requests != 0 || h1.Month.Requests != 0 || !h1.Now.Equal(getNow()) {
		t.Fatalf("initial headline = %+v", h1)
	}

	advance(5 * time.Minute)
	h2, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h2.Seq != h1.Seq || !h2.Now.Equal(getNow()) {
		t.Fatalf("cache hit headline = %+v, want seq=%d now=%v", h2, h1.Seq, getNow())
	}

	ov, err := led.OverviewSpan(ctx, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if ov.TotalsSeq != h1.Seq || !ov.Now.Equal(getNow()) {
		t.Fatalf("overview seq=%d now=%v, want seq=%d now=%v", ov.TotalsSeq, ov.Now, h1.Seq, getNow())
	}

	if err := led.Insert(ctx, Row{
		RequestID: "r1", TS: getNow(), Route: upstream.RouteMessages,
		Upstream: "claude", Model: "claude-x", Status: 200, Outcome: usage.Completed,
		Tokens: tokens(100, 50, 0, 20), ScrubHits: 1, ScrubRules: map[string]int{"r": 1},
	}); err != nil {
		t.Fatal(err)
	}
	h3, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h3.Seq <= h1.Seq || h3.Today.Requests != 1 || h3.Today.Attempts != 1 ||
		h3.Today.Input != 100 || h3.Today.CacheRead != 50 || h3.Today.Output != 20 ||
		h3.Today.Unpriced != 1 || h3.Today.ScrubbedRequests != 1 {
		t.Fatalf("after insert headline = %+v (prev seq=%d)", h3, h1.Seq)
	}

	// Retry attempt on same request_id keeps Requests=1 while Attempts=2.
	if err := led.Insert(ctx, Row{
		RequestID: "r1", TS: getNow(), Route: upstream.RouteMessages,
		Upstream: "claude", Model: "claude-x", Status: 503, Outcome: usage.Failed,
		ErrorCode: "overloaded_error", ScrubHits: 1, ScrubRules: map[string]int{"r": 1},
	}); err != nil {
		t.Fatal(err)
	}
	h4, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h4.Seq <= h3.Seq || h4.Today.Requests != 1 || h4.Today.Attempts != 2 ||
		h4.Today.ScrubbedRequests != 1 || h4.TodayEvents.Overloaded != 1 {
		t.Fatalf("after retry insert headline = %+v (prev seq=%d)", h4, h3.Seq)
	}

	ov, err = led.OverviewSpan(ctx, "6h")
	if err != nil {
		t.Fatal(err)
	}
	if ov.TotalsSeq != h4.Seq || ov.Today != h4.Today || ov.Month != h4.Month || ov.TodayEvents != h4.TodayEvents {
		t.Fatalf("overview mismatch: ov=%+v headline=%+v", ov, h4)
	}

	n, err := led.Reprice(ctx, func(string, string, upstream.Route, string, usage.Tokens) *int64 {
		return new(int64(1234))
	})
	if err != nil || n != 1 {
		t.Fatalf("reprice = %d, %v", n, err)
	}
	h5, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h5.Seq <= h4.Seq || h5.Today.Unpriced != 0 || h5.Today.CostMicros != 1234 || h5.Month.CostMicros != 1234 {
		t.Fatalf("after reprice headline = %+v (prev seq=%d)", h5, h4.Seq)
	}

	// No-op reprice preserves cache and seq.
	n, err = led.Reprice(ctx, func(string, string, upstream.Route, string, usage.Tokens) *int64 {
		return new(int64(9999))
	})
	if err != nil || n != 0 {
		t.Fatalf("noop reprice = %d, %v", n, err)
	}
	h5b, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h5b.Seq != h5.Seq {
		t.Fatalf("noop reprice bumped seq: %d != %d", h5b.Seq, h5.Seq)
	}

	// Raw SQL insert bypasses Ledger.Insert; MAX(id) invalidates cache.
	if _, err := st.DB().ExecContext(ctx, `
		INSERT INTO attempts (request_id, ts, route, upstream, model, status, outcome, duration_ms, input, output, cost_micros)
		VALUES ('raw-1', ?, 'messages', 'claude', 'claude-x', 200, 'completed', 10, 40, 10, 500)`,
		getNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	h6, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h6.Seq <= h5.Seq || h6.Today.Requests != 2 || h6.Today.Attempts != 3 || h6.Today.CostMicros != 1734 {
		t.Fatalf("after raw sql insert headline = %+v (prev seq=%d)", h6, h5.Seq)
	}

	// Midnight rollover resets today while keeping month intact.
	advance(14 * time.Hour)
	h7, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h7.Seq <= h6.Seq || h7.Today.Requests != 0 || h7.Today.Attempts != 0 || h7.TodayEvents != (Events{}) ||
		h7.Month.Requests != 2 || h7.Month.Attempts != 3 || h7.Month.CostMicros != 1734 {
		t.Fatalf("after midnight rollover headline = %+v (prev seq=%d)", h7, h6.Seq)
	}

	// Explicit Invalidate bumps seq.
	led.Invalidate()
	h8, err := led.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h8.Seq <= h7.Seq {
		t.Fatalf("Invalidate did not bump seq: %d <= %d", h8.Seq, h7.Seq)
	}

	// New ledger after restart starts with a strictly higher seq.
	time.Sleep(2 * time.Millisecond)
	led2 := New(st.DB(), getNow)
	hRestart, err := led2.Headline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if hRestart.Seq <= h8.Seq {
		t.Fatalf("restart seq not monotonic: %d <= %d", hRestart.Seq, h8.Seq)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, err := led.Headline(ctx)
			if err != nil {
				errs <- err
				return
			}
			if h.Seq != h8.Seq || h.Month.Requests != 2 {
				errs <- context.DeadlineExceeded
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent headline error: %v", err)
	}
}

func TestAttemptsAndKeysLastUsedPreserveLocation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 15, 12, 0, 0, 0, ny)
	led := New(st.DB(), func() time.Time { return now })
	keyID, err := st.InsertKey(ctx, store.Key{Name: "laptop", Hash: []byte("hash-tz"), CreatedAt: now, Cap: 16, Allow: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := led.Insert(ctx, Row{
		RequestID: "tz-1", TS: now.Add(-5 * time.Minute), KeyID: keyID,
		Route: upstream.RouteChat, Upstream: "claude", Model: "claude-x",
		Status: 200, Outcome: usage.Completed,
	}); err != nil {
		t.Fatal(err)
	}
	attempts, err := led.Attempts(ctx, Filter{Since: now.Add(-time.Hour)}, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 {
		t.Fatalf("attempts len = %d, want 1", len(attempts))
	}
	if abbr, off := attempts[0].TS.Zone(); abbr != "EST" || off != -5*3600 {
		t.Fatalf("attempt TS zone = %s (%d), want EST (-18000)", abbr, off)
	}
	lastUsed, err := led.KeysLastUsed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if abbr, off := lastUsed[keyID].Zone(); abbr != "EST" || off != -5*3600 {
		t.Fatalf("lastUsed zone = %s (%d), want EST (-18000)", abbr, off)
	}
}

func TestProbeExcludedFromAggregatesAndAuditableInAttempts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC)
	led := New(st.DB(), func() time.Time { return now })
	keyID, err := st.InsertKey(ctx, store.Key{Name: "desktop", Hash: []byte("hash-probe"), CreatedAt: now, Cap: 16, Allow: []string{"*"}, Color: "#d8734f"})
	if err != nil {
		t.Fatal(err)
	}
	acctID, err := st.InsertAccount(ctx, store.Account{Kind: "claude", Alias: "claude-1"}, now)
	if err != nil {
		t.Fatal(err)
	}

	// Real completed request + three local health probes.
	cost := int64(500)
	if err := led.Insert(ctx, Row{
		RequestID: "real-1", TS: now.Add(-2 * time.Minute), KeyID: keyID,
		Route: upstream.RouteMessages, Upstream: "claude", AccountID: acctID,
		Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed,
		Tokens: tokens(100, 0, 0, 20), CostMicros: &cost,
	}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := led.Insert(ctx, Row{
			RequestID: fmt.Sprintf("probe-%d", i), TS: now.Add(-time.Duration(i+1) * time.Minute),
			KeyID: keyID, Route: upstream.RouteMessages, Model: "claude-haiku-5-5",
			Status: 200, Outcome: Probe,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Auditable in Attempts.
	attempts, err := led.Attempts(ctx, Filter{Since: now.Add(-time.Hour), Key: "desktop"}, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 4 {
		t.Fatalf("Attempts len = %d, want 4", len(attempts))
	}
	probes := 0
	for _, a := range attempts {
		if a.Outcome == Probe {
			probes++
			if a.Upstream != "" || a.Account != "" || a.Status != 200 || a.CostMicros != nil {
				t.Errorf("probe row = %+v", a)
			}
		}
	}
	if probes != 3 {
		t.Fatalf("probe rows = %d, want 3", probes)
	}

	// Excluded from Overview (fixed buckets + daily buckets + headline + last60s + quarters).
	for _, span := range []string{"1h", "30d"} {
		ov, err := led.OverviewSpan(ctx, span)
		if err != nil {
			t.Fatalf("OverviewSpan(%s): %v", span, err)
		}
		if ov.Today.Requests != 1 || ov.Today.Attempts != 1 || ov.Today.Failed != 0 || ov.Today.Unpriced != 0 {
			t.Errorf("span=%s today = %+v, want 1 req/1 att/0 failed/0 unpriced", span, ov.Today)
		}
		if ov.TodayEvents != (Events{}) {
			t.Errorf("span=%s today_events = %+v, want zero", span, ov.TodayEvents)
		}
		if ov.Month.Requests != 1 || ov.Month.Attempts != 1 {
			t.Errorf("span=%s month = %+v, want 1 req/1 att", span, ov.Month)
		}
		if ov.Last60s.Requests != 0 || ov.Last60s.Attempts != 0 {
			t.Errorf("span=%s last_60s = %+v, want zero", span, ov.Last60s)
		}
		var totalAtt, totalRej, totalFail int64
		for _, b := range ov.Activity.Buckets {
			for _, n := range b.Attempts {
				totalAtt += n
			}
			totalRej += b.Rejected
			totalFail += b.Failed
			if b.Events != (Events{}) {
				t.Errorf("span=%s bucket events = %+v, want zero", span, b.Events)
			}
		}
		if totalAtt != 1 || totalRej != 0 || totalFail != 0 {
			t.Errorf("span=%s activity att=%d rej=%d fail=%d, want 1/0/0", span, totalAtt, totalRej, totalFail)
		}
	}

	// Excluded from Usage (all groupings), ModelTotals, KeyTotals, MemberTotals, UsageSeries, Heatmap.
	for _, by := range []string{"key", "model", "account", "day"} {
		groups, total, err := led.Usage(ctx, Filter{Since: now.Add(-time.Hour)}, by)
		if err != nil {
			t.Fatalf("Usage(%s): %v", by, err)
		}
		if len(groups) != 1 || total.Requests != 1 || total.Attempts != 1 || total.Failed != 0 {
			t.Errorf("Usage(%s) groups=%+v total=%+v", by, groups, total)
		}
	}
	mt, err := led.ModelTotals(ctx, now.Add(-time.Hour))
	if err != nil || len(mt) != 1 || mt[0].Label != "claude-opus-5-5" {
		t.Errorf("ModelTotals = %+v, err=%v", mt, err)
	}
	kt, err := led.KeyTotals(ctx, now.Add(-time.Hour))
	if err != nil || kt[keyID].Requests != 1 || kt[keyID].Attempts != 1 {
		t.Errorf("KeyTotals = %+v, err=%v", kt, err)
	}
	mem, err := led.MemberTotals(ctx, now.Add(-time.Hour))
	if err != nil || len(mem) != 1 || mem[0].Attempts != 1 {
		t.Errorf("MemberTotals = %+v, err=%v", mem, err)
	}
	us, err := led.UsageSeries(ctx, "24h", "key")
	if err != nil || len(us.Items) != 1 || us.Items[0].Requests != 1 ||
		us.Items[0].Color != "#d8734f" || us.Items[0].LastUsedAt != now.Add(-2*time.Minute).UnixMilli() ||
		len(us.Flame) != 1 || us.Flame[0].Color != "#d8734f" {
		t.Errorf("UsageSeries = %+v flame=%+v err=%v", us.Items, us.Flame, err)
	}
	hm, err := led.Heatmap(ctx, 7, Filter{})
	if err != nil || len(hm.Cells) != 1 || hm.Cells[0].Requests != 1 {
		t.Errorf("Heatmap = %+v, err=%v", hm.Cells, err)
	}
	lu, err := led.KeysLastUsed(ctx)
	if err != nil || !lu[keyID].Equal(now.Add(-2*time.Minute)) {
		t.Errorf("KeysLastUsed = %v, err=%v; want %v (real request, not later probe)", lu[keyID], err, now.Add(-2*time.Minute))
	}

	// Never treated as unpriced by Reprice.
	n, err := led.Reprice(ctx, func(string, string, upstream.Route, string, usage.Tokens) *int64 {
		return new(int64(999))
	})
	if err != nil || n != 0 {
		t.Errorf("Reprice = %d, %v; want 0, nil", n, err)
	}
}

func TestClientFallbackExcludedFromAggregatesAndAuditableInAttempts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 5, 0, 30, 0, 0, time.UTC)
	led := New(st.DB(), func() time.Time { return now })
	keyID, err := st.InsertKey(ctx, store.Key{Name: "ty", Hash: []byte("hash-fb"), CreatedAt: now, Cap: 16, Allow: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	acctID, err := st.InsertAccount(ctx, store.Account{Kind: "claude", Alias: "claude-1"}, now)
	if err != nil {
		t.Fatal(err)
	}

	cost := int64(250)
	if err := led.Insert(ctx, Row{
		RequestID: "real-1", TS: now.Add(-3 * time.Minute), KeyID: keyID,
		Route: upstream.RouteMessages, Upstream: "claude", AccountID: acctID,
		Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed,
		Tokens: tokens(100, 0, 0, 20), CostMicros: &cost,
	}); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := led.Insert(ctx, Row{
			RequestID: fmt.Sprintf("fallback-%d", i), TS: now.Add(-time.Duration(i+1) * time.Minute),
			KeyID: keyID, Route: upstream.RouteMessages, Model: "claude-haiku-5-5",
			Status: 403, Outcome: Rejected, ErrorCode: ClientFallback,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Auditable in Attempts.
	attempts, err := led.Attempts(ctx, Filter{Since: now.Add(-time.Hour), Key: "ty"}, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 3 {
		t.Fatalf("Attempts len = %d, want 3", len(attempts))
	}
	fallbacks := 0
	for _, a := range attempts {
		if a.ErrorCode == ClientFallback {
			fallbacks++
			if a.Outcome != Rejected || a.Status != 403 || a.Upstream != "" || a.CostMicros != nil {
				t.Errorf("fallback row = %+v", a)
			}
		}
	}
	if fallbacks != 2 {
		t.Fatalf("fallback rows = %d, want 2", fallbacks)
	}

	// Excluded from Overview (fixed + daily buckets, headline, last_60s, policy, failed).
	for _, span := range []string{"1h", "30d"} {
		ov, err := led.OverviewSpan(ctx, span)
		if err != nil {
			t.Fatalf("OverviewSpan(%s): %v", span, err)
		}
		if ov.Today.Requests != 1 || ov.Today.Attempts != 1 || ov.Today.Failed != 0 || ov.TodayEvents != (Events{}) {
			t.Errorf("span=%s today=%+v events=%+v, want 1 req/1 att/0 failed/zero events", span, ov.Today, ov.TodayEvents)
		}
		if ov.Month.Requests != 1 || ov.Month.Attempts != 1 || ov.Month.Failed != 0 {
			t.Errorf("span=%s month=%+v", span, ov.Month)
		}
		if ov.Last60s.Requests != 0 || ov.Last60s.Attempts != 0 {
			t.Errorf("span=%s last_60s=%+v, want zero", span, ov.Last60s)
		}
		var totalAtt, totalRej, totalFail int64
		for _, b := range ov.Activity.Buckets {
			for _, n := range b.Attempts {
				totalAtt += n
			}
			totalRej += b.Rejected
			totalFail += b.Failed
			if b.Events != (Events{}) {
				t.Errorf("span=%s bucket events=%+v, want zero", span, b.Events)
			}
		}
		if totalAtt != 1 || totalRej != 0 || totalFail != 0 {
			t.Errorf("span=%s activity att=%d rej=%d fail=%d, want 1/0/0", span, totalAtt, totalRej, totalFail)
		}
	}

	// Excluded from Usage, KeyTotals, KeysLastUsed.
	for _, by := range []string{"key", "model", "account", "day"} {
		groups, total, err := led.Usage(ctx, Filter{Since: now.Add(-time.Hour)}, by)
		if err != nil {
			t.Fatalf("Usage(%s): %v", by, err)
		}
		if len(groups) != 1 || total.Requests != 1 || total.Attempts != 1 || total.Failed != 0 {
			t.Errorf("Usage(%s) groups=%+v total=%+v", by, groups, total)
		}
	}
	kt, err := led.KeyTotals(ctx, now.Add(-time.Hour))
	if err != nil || kt[keyID].Requests != 1 || kt[keyID].Failed != 0 {
		t.Errorf("KeyTotals = %+v, err=%v", kt, err)
	}
	lu, err := led.KeysLastUsed(ctx)
	if err != nil || !lu[keyID].Equal(now.Add(-3*time.Minute)) {
		t.Errorf("KeysLastUsed = %v, err=%v; want %v (real request, not later client_fallback)", lu[keyID], err, now.Add(-3*time.Minute))
	}

	// A real client_not_allowed rejection IS still counted in failed and policy.
	if err := led.Insert(ctx, Row{
		RequestID: "gate-1", TS: now.Add(-30 * time.Second), KeyID: keyID,
		Route: upstream.RouteMessages, Model: "claude-haiku-5-5",
		Status: 403, Outcome: Rejected, ErrorCode: "client_not_allowed",
	}); err != nil {
		t.Fatal(err)
	}
	ov, err := led.OverviewSpan(ctx, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if ov.Today.Failed != 1 || ov.TodayEvents.Policy != 1 {
		t.Errorf("real gate refusal not counted: today=%+v events=%+v", ov.Today, ov.TodayEvents)
	}
}
