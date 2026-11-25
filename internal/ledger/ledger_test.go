package ledger

import (
	"context"
	"path/filepath"
	"slices"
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

	if len(o.Minutes) != 60 || !o.Minutes[0].T.Equal(time.Date(2026, 11, 22, 9, 31, 0, 0, time.UTC)) {
		t.Fatalf("minutes start at %v", o.Minutes[0].T)
	}
	checkMinute := func(i int, attempts map[string]int64, failed int64, ev Events) {
		t.Helper()
		m := o.Minutes[i]
		if !mapsEqual(m.Attempts, attempts) || m.Failed != failed || m.Events != ev {
			t.Errorf("minute %d = %+v", i, m)
		}
	}
	checkMinute(59, map[string]int64{"claude": 1}, 0, Events{})
	checkMinute(54, map[string]int64{"claude": 2}, 1, Events{Quota: 1})
	checkMinute(56, map[string]int64{"claude": 1}, 1, Events{Policy: 1})
	checkMinute(9, map[string]int64{"codex": 1}, 1, Events{Overloaded: 1})
	checkMinute(30, map[string]int64{}, 0, Events{})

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
	if o.Activity.Span != "1h" || o.Activity.BucketMS != 60_000 || len(o.Activity.Buckets) != 60 {
		t.Fatalf("activity = %+v", o.Activity)
	}
	if &o.Minutes[0] != &o.Activity.Buckets[0] {
		t.Error("1h Overview.Minutes should alias Activity.Buckets")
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
		if o.Activity.Span != "1h" || o.Activity.BucketMS != 60_000 || len(o.Activity.Buckets) != 60 {
			t.Fatalf("activity = %+v", o.Activity)
		}
		if len(o.Minutes) != 60 || &o.Minutes[0] != &o.Activity.Buckets[0] {
			t.Fatalf("minutes did not alias activity buckets")
		}
	})

	t.Run("6h", func(t *testing.T) {
		o, err := f.ledger.OverviewSpan(ctx, "6h")
		if err != nil {
			t.Fatal(err)
		}
		if o.Minutes != nil {
			t.Errorf("6h minutes = %v, want nil", o.Minutes)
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
		if o.Minutes != nil {
			t.Errorf("24h minutes = %v, want nil", o.Minutes)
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
		if o.Minutes != nil {
			t.Errorf("7d minutes = %v, want nil", o.Minutes)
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
		if o.Minutes != nil {
			t.Errorf("30d minutes = %v, want nil", o.Minutes)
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
		hasMin   bool
	}{
		{"1h", 60, 60_000, true},
		{"6h", 36, 600_000, false},
		{"24h", 48, 1_800_000, false},
		{"7d", 56, 10_800_000, false},
		{"30d", 30, 86_400_000, false},
	} {
		o, err := led.OverviewSpan(ctx, tc.span)
		if err != nil {
			t.Fatalf("span %s: %v", tc.span, err)
		}
		if o.Activity.Span != tc.span || o.Activity.BucketMS != tc.bucketMS || len(o.Activity.Buckets) != tc.count {
			t.Errorf("span %s: got meta (%q, %d, %d)", tc.span, o.Activity.Span, o.Activity.BucketMS, len(o.Activity.Buckets))
		}
		if tc.hasMin && (len(o.Minutes) != tc.count || &o.Minutes[0] != &o.Activity.Buckets[0]) {
			t.Errorf("span %s: expected Minutes alias", tc.span)
		}
		if !tc.hasMin && o.Minutes != nil {
			t.Errorf("span %s: expected nil Minutes, got %d", tc.span, len(o.Minutes))
		}
		for i, b := range o.Activity.Buckets {
			if b.Attempts == nil || len(b.Attempts) != 0 || b.Rejected != 0 || b.Failed != 0 || b.Events != (Events{}) {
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
