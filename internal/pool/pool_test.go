package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/upstream/upstreamtest"
)

var t0 = time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)

type env struct {
	pool  *Pool
	store *store.Store
	kind  *upstreamtest.Kind
	clock *upstreamtest.Clock
	reg   *metrics.Registry
	keys  []Key
}

// newEnv makes a pool with n accounts of the test kind "fake", tokens far
// from expiry.
func newEnv(t *testing.T, n int) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{store: st, clock: upstreamtest.NewClock(t0), reg: metrics.New()}
	e.kind = &upstreamtest.Kind{KindName: "fake", Serves: []upstream.Format{upstream.Messages}}
	for i := range n {
		id, err := st.InsertAccount(ctx, store.Account{
			Kind: "fake", Alias: "a" + string(rune('1'+i)),
			Credentials: upstream.Credentials{AccessToken: "at", RefreshToken: "rt", ExpiresAt: t0.Add(24 * time.Hour)},
		}, t0)
		if err != nil {
			t.Fatal(err)
		}
		e.keys = append(e.keys, Key{Upstream: "fake", Account: id})
	}
	e.reload(t)
	return e
}

func (e *env) reload(t *testing.T) {
	t.Helper()
	p, err := New(context.Background(), e.store, e.reg, slog.New(slog.DiscardHandler), e.clock.Now, e.kind)
	if err != nil {
		t.Fatal(err)
	}
	e.pool = p
}

func (e *env) state(k Key) (State, time.Time) {
	for _, v := range e.pool.Views() {
		if v.Key == k {
			return v.State, v.CoolingUntil
		}
	}
	return "", time.Time{}
}

var fake = Target{Upstream: "fake", Model: "m"}

func TestSelectOrder(t *testing.T) {
	e := newEnv(t, 3)
	a1, a2, a3 := e.keys[0], e.keys[1], e.keys[2]
	pick := func(session string, client int64, tried map[Key]bool) Pick {
		t.Helper()
		p, err := e.pool.Select(fake, session, client, tried)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := pick("s1", 1, nil); p.Key != a1 || p.Sticky != Fresh {
		t.Fatalf("first pick = %+v, want a1 by least in flight", p)
	}
	// Before CommitBinding, another request for s1 is still fresh (a2 has fewer in flight).
	if p := pick("s1", 9, nil); p.Key != a2 || p.Sticky != Fresh {
		t.Fatalf("uncommitted session = %+v, want a2 fresh", p)
	}
	e.pool.Release(a2)
	e.pool.CommitBinding(a1, "s1", 1)

	if p := pick("s1", 9, nil); p.Key != a1 || p.Sticky != Bound {
		t.Fatalf("same session = %+v, want its bound account", p)
	}
	// Fresh keyed sessions do NOT inherit ByKey affinity; they spread by least in flight.
	if p := pick("s2", 1, nil); p.Key != a2 || p.Sticky != Fresh {
		t.Fatalf("fresh keyed session = %+v, want a2 fresh (not ByKey)", p)
	}
	// Sessionless requests DO use ByKey affinity.
	if p := pick("", 1, nil); p.Key != a1 || p.Sticky != ByKey {
		t.Fatalf("sessionless same key = %+v, want a1 ByKey", p)
	}
	if p := pick("", 2, nil); p.Key != a3 || p.Sticky != Fresh {
		t.Fatalf("new key = %+v, want a3 (fewest in flight)", p)
	}
	e.pool.Release(a3)
	// A tried account is skipped at every step; session only rebinds on CommitBinding.
	if p := pick("s1", 1, map[Key]bool{a1: true}); p.Key != a3 || p.Sticky != Fresh {
		t.Fatalf("a1 tried = %+v, want a3", p)
	}
	// Without CommitBinding, s1 is still bound to a1.
	if p := pick("s1", 5, nil); p.Key != a1 || p.Sticky != Bound {
		t.Fatalf("before commit rebinding = %+v, want a1 still bound", p)
	}
	e.pool.Release(a1)
	e.pool.CommitBinding(a3, "s1", 1)
	if p := pick("s1", 5, nil); p.Key != a3 || p.Sticky != Bound {
		t.Fatalf("after committing rebind = %+v, want a3 bound", p)
	}
	for _, v := range e.pool.Views() {
		want := map[Key]int{a1: 3, a2: 1, a3: 2}[v.Key]
		if v.InFlight != want {
			t.Errorf("%s in flight = %d, want %d", v.Alias, v.InFlight, want)
		}
	}
	e.pool.Release(a1)
	e.pool.Release(a1)
	e.pool.Release(a1)
	e.pool.Release(a1) // never below zero
	if p := pick("", 3, nil); p.Key != a1 {
		t.Errorf("after releases = %+v, want a1", p)
	}
}

func TestModelCooldownBeatsBinding(t *testing.T) {
	e := newEnv(t, 2)
	a1, a2 := e.keys[0], e.keys[1]
	first, _ := e.pool.Select(fake, "s1", 1, nil)
	e.pool.CommitBinding(first.Key, "s1", 1)
	e.pool.Release(first.Key)
	e.pool.CoolModel(a1, "m", t0.Add(time.Hour))
	p, err := e.pool.Select(fake, "s1", 1, nil)
	if err != nil || p.Key != a2 {
		t.Fatalf("pick = %+v, %v; want a2 while a1 cools for the model", p, err)
	}
	e.pool.Release(p.Key)
	other := Target{Upstream: "fake", Model: "other"}
	if p, _ := e.pool.Select(other, "", 7, nil); p.Key != a1 {
		t.Errorf("other model = %+v, want a1", p)
	}
}

func TestSaturated(t *testing.T) {
	e := newEnv(t, 3)
	e.pool.Cool(e.keys[0], t0.Add(10*time.Minute))
	e.pool.Cool(e.keys[1], t0.Add(5*time.Minute))
	e.pool.CoolModel(e.keys[2], "m", t0.Add(7*time.Minute))
	_, err := e.pool.Select(fake, "", 1, nil)
	sat, ok := errors.AsType[*SaturatedError](err)
	if !ok || !sat.Until.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("select = %v, want saturated until +5m", err)
	}
	e.clock.Add(5 * time.Minute)
	if p, err := e.pool.Select(fake, "", 1, nil); err != nil || p.Key != e.keys[1] {
		t.Errorf("after the reset = %+v, %v", p, err)
	}
	e.pool.Disable(e.keys[0])
	e.pool.MarkAuthError(e.keys[2])
	if _, err := e.pool.Select(fake, "", 1, map[Key]bool{e.keys[1]: true}); !errors.Is(err, ErrNoAccount) {
		t.Errorf("nothing eligible = %v, want ErrNoAccount", err)
	}
}

func TestObservationsNeverOverrideTheOperator(t *testing.T) {
	e := newEnv(t, 3)
	a1, a2, a3 := e.keys[0], e.keys[1], e.keys[2]
	exhausted := &upstream.Quota{ObservedAt: t0, Windows: []upstream.Window{
		{Name: "5h", Used: 1, ResetsAt: t0.Add(3 * time.Hour), Shared: true},
	}}

	// Deadlines only grow.
	e.pool.Cool(a1, t0.Add(time.Hour))
	e.pool.Cool(a1, t0.Add(10*time.Minute))
	if s, until := e.state(a1); s != Cooling || !until.Equal(t0.Add(time.Hour)) {
		t.Errorf("a1 = %s until %v, want cooling until +1h", s, until)
	}

	// Disabled stays disabled whatever responses say.
	e.pool.Disable(a2)
	e.pool.Cool(a2, t0.Add(time.Hour))
	e.pool.ObserveQuota(a2, exhausted, false)
	e.pool.MarkAuthError(a2)
	if s, _ := e.state(a2); s != Disabled {
		t.Errorf("a2 = %s, want disabled", s)
	}

	// auth_error keeps its cooling deadline through enable.
	e.pool.Cool(a3, t0.Add(2*time.Hour))
	e.pool.MarkAuthError(a3)
	if s, _ := e.state(a3); s != AuthError {
		t.Errorf("a3 = %s, want auth_error", s)
	}
	e.pool.Enable(a3)
	if s, until := e.state(a3); s != Cooling || !until.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("enabled a3 = %s until %v, want cooling until +2h", s, until)
	}

	// The state survives a restart.
	e.reload(t)
	if s, _ := e.state(a2); s != Disabled {
		t.Errorf("reloaded a2 = %s", s)
	}
	if s, until := e.state(a1); s != Cooling || !until.Equal(t0.Add(time.Hour)) {
		t.Errorf("reloaded a1 = %s until %v", s, until)
	}

	// A removed account cannot come back.
	if err := e.pool.Remove(context.Background(), a1.Account); err != nil {
		t.Fatal(err)
	}
	e.pool.ObserveQuota(a1, exhausted, true)
	e.pool.Cool(a1, t0.Add(9*time.Hour))
	if s, _ := e.state(a1); s != "" {
		t.Errorf("removed a1 = %s", s)
	}
}

func TestQuotaObservations(t *testing.T) {
	e := newEnv(t, 1)
	a1 := e.keys[0]
	e.pool.ObserveQuota(a1, &upstream.Quota{ObservedAt: t0, Plan: "max_20x", Windows: []upstream.Window{
		{Name: "5h", Used: 1, ResetsAt: t0.Add(2 * time.Hour), Shared: true},
		{Name: "7d_oi", Used: 1, ResetsAt: t0.Add(90 * time.Hour)},
	}}, false)
	if s, until := e.state(a1); s != Cooling || !until.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("a1 = %s until %v, want cooling until the shared reset", s, until)
	}
	room := &upstream.Quota{ObservedAt: t0, Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}
	e.pool.ObserveQuota(a1, room, false)
	if s, _ := e.state(a1); s != Cooling {
		t.Errorf("a response readmitted a cooling account")
	}

	// The usage endpoint is NOT polled for a freshly cooled account with a known
	// reset until the settle delay (10m) has elapsed.
	polls := 0
	e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
		polls++
		return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}, nil
	}
	e.pool.PollQuotas(context.Background())
	if s, _ := e.state(a1); s != Cooling || polls != 0 {
		t.Errorf("polled/readmitted before settle delay: %s, %d polls", s, polls)
	}
	e.clock.Add(10 * time.Minute)
	e.pool.PollQuotas(context.Background())
	if s, _ := e.state(a1); s != Healthy || polls != 1 {
		t.Errorf("after settle delay + poll with headroom: %s, %d polls", s, polls)
	}
	e.pool.Cool(a1, e.clock.Now().Add(time.Hour))
	e.clock.Add(time.Minute)
	e.pool.PollQuotas(context.Background())
	if polls != 1 {
		t.Errorf("polled again after a minute")
	}
	e.clock.Add(10 * time.Minute)
	e.pool.PollQuotas(context.Background())
	if polls != 2 {
		t.Errorf("not polled after 11 minutes")
	}
	var plan string
	for _, v := range e.pool.Views() {
		plan = v.Plan
	}
	if plan != "max_20x" {
		t.Errorf("plan = %q", plan)
	}
}

// A healthy account is polled periodically (every 5m ± 25%), when a window
// resets since ObservedAt (with a 2m retry guard), and when quota is absent.
func TestPollsStaleQuota(t *testing.T) {
	e := newEnv(t, 1)
	e.pool.jitter = func(d time.Duration) time.Duration { return d } // deterministic 5m
	a1 := e.keys[0]
	ctx := context.Background()
	polls := 0
	e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
		polls++
		now := e.clock.Now()
		return &upstream.Quota{ObservedAt: now, Windows: []upstream.Window{
			{Name: "7d", Used: 0.04, ResetsAt: now.Add(7 * 24 * time.Hour), Shared: true},
		}}, nil
	}
	step := func(d time.Duration, want int, why string) {
		t.Helper()
		e.clock.Add(d)
		e.pool.PollQuotas(ctx)
		if polls != want {
			t.Errorf("%s: %d polls, want %d", why, polls, want)
		}
	}
	// Initial full poll with a window resetting in 3m.
	e.pool.ObserveQuota(a1, &upstream.Quota{ObservedAt: t0, Windows: []upstream.Window{
		{Name: "7d", Used: 0.98, ResetsAt: t0.Add(3 * time.Minute), Shared: true},
	}}, true)
	step(0, 0, "freshly polled")
	step(2*time.Minute, 0, "before periodic deadline and before reset")
	step(time.Minute, 1, "window reset passed with >=2m since poll")
	step(4*time.Minute, 1, "within 5m periodic interval")
	step(time.Minute, 2, "periodic 5m poll even while idle")
	// Passive headers do NOT suppress the next periodic 5m poll.
	e.clock.Add(3 * time.Minute)
	e.pool.ObserveQuota(a1, &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{
		{Name: "7d", Used: 0.08, ResetsAt: e.clock.Now().Add(7 * 24 * time.Hour), Shared: true},
	}}, false)
	step(time.Minute, 2, "4m since last full poll")
	step(time.Minute, 3, "5m since last full poll despite passive header")
}

func TestAvoidAfterCapacityError(t *testing.T) {
	e := newEnv(t, 2)
	a1, a2 := e.keys[0], e.keys[1]
	p, _ := e.pool.Select(fake, "s1", 1, nil)
	e.pool.CommitBinding(p.Key, "s1", 1)
	e.pool.Release(p.Key)
	e.pool.Avoid(a1, "s1", t0.Add(2*time.Minute))
	p, _ = e.pool.Select(fake, "s1", 1, nil)
	if p.Key != a2 || p.Sticky != Fresh {
		t.Fatalf("after avoid = %+v, want a2", p)
	}
	// Still used when nothing else is left.
	if p, err := e.pool.Select(fake, "", 3, map[Key]bool{a2: true}); err != nil || p.Key != a1 {
		t.Errorf("last resort = %+v, %v", p, err)
	}
}

func TestRefreshIsSingleFlightAndDurable(t *testing.T) {
	e := newEnv(t, 1)
	a1 := e.keys[0]
	e.clock.Add(24*time.Hour - 4*time.Minute) // within 5 minutes of expiry
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			acct, err := e.pool.Account(context.Background(), a1)
			if err != nil || acct.AccessToken != "at+" {
				t.Errorf("account = %+v, %v", acct, err)
			}
		})
	}
	wg.Wait()
	if n := e.kind.Refreshes(); n != 1 {
		t.Errorf("%d refreshes, want 1", n)
	}
	stored, _ := e.store.Accounts(context.Background())
	if stored[0].RefreshToken != "rt+" {
		t.Errorf("stored refresh token = %q", stored[0].RefreshToken)
	}

	// A 401 on a token another request already replaced refreshes nothing.
	if acct, err := e.pool.ForceRefresh(context.Background(), a1, "at"); err != nil || acct.AccessToken != "at+" || e.kind.Refreshes() != 1 {
		t.Errorf("force refresh of a stale token: %+v, %v, %d refreshes", acct, err, e.kind.Refreshes())
	}
	if acct, _ := e.pool.ForceRefresh(context.Background(), a1, "at+"); acct.AccessToken != "at++" {
		t.Errorf("forced refresh = %+v", acct)
	}
}

func TestRefreshFailures(t *testing.T) {
	e := newEnv(t, 2)
	a1, a2 := e.keys[0], e.keys[1]
	e.clock.Add(24 * time.Hour)
	e.kind.OnRefresh = func(c upstream.Credentials) (upstream.Credentials, error) {
		return upstream.Credentials{}, errors.New("dial tcp: connection refused")
	}
	if _, err := e.pool.Account(context.Background(), a1); err == nil {
		t.Fatal("refresh error swallowed")
	}
	if s, _ := e.state(a1); s != Healthy {
		t.Errorf("a network error changed a1 to %s", s)
	}
	e.kind.OnRefresh = func(c upstream.Credentials) (upstream.Credentials, error) {
		return upstream.Credentials{}, &upstream.OAuthError{Code: "invalid_grant"}
	}
	if _, err := e.pool.Account(context.Background(), a2); err == nil {
		t.Fatal("oauth error swallowed")
	}
	if s, _ := e.state(a2); s != AuthError {
		t.Errorf("an OAuth error left a2 %s", s)
	}
	var text strings.Builder
	e.reg.Write(&text, nil)
	for _, want := range []string{
		`raidho_refresh_failures_total{upstream="fake",error="transient"} 1`,
		`raidho_refresh_failures_total{upstream="fake",error="invalid_grant"} 1`,
	} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("metrics lack %s:\n%s", want, text.String())
		}
	}
}

func TestQueuedRequestsShareAFailedRefresh(t *testing.T) {
	e := newEnv(t, 1)
	e.clock.Add(24 * time.Hour)
	started, release := make(chan struct{}), make(chan struct{})
	queued := make(chan struct{}, 8)
	e.pool.onRefreshQueue = func() { queued <- struct{}{} }
	e.kind.OnRefresh = func(upstream.Credentials) (upstream.Credentials, error) {
		close(started)
		<-release
		return upstream.Credentials{}, errors.New("503 from the token endpoint")
	}
	var wg sync.WaitGroup
	account := func() {
		if _, err := e.pool.Account(context.Background(), e.keys[0]); err == nil {
			t.Error("a failed refresh handed out credentials")
		}
	}
	wg.Go(account)
	<-queued // first request captured attempts
	<-started
	for range 4 {
		wg.Go(account)
	}
	// Release the refresh only once all four have captured attempts and are queued.
	for range 4 {
		select {
		case <-queued:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for queued requests")
		}
	}
	close(release)
	wg.Wait()
	if n := e.kind.Refreshes(); n != 1 {
		t.Errorf("%d refreshes, want the queued requests to share the first", n)
	}
}

func TestRotatedCredentialsAreCommittedBeforeUse(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	a1 := e.keys[0]
	e.clock.Add(24 * time.Hour)
	// A retired row makes every credential write fail.
	db := e.store.DB()
	db.ExecContext(ctx, `UPDATE accounts SET deleted_at = 1 WHERE id = ?`, a1.Account)
	for i := range 2 {
		if acct, err := e.pool.Account(ctx, a1); err == nil {
			t.Fatalf("try %d: unsaved credentials handed out: %+v", i, acct)
		}
	}
	if n := e.kind.Refreshes(); n != 1 {
		t.Errorf("%d refreshes; a failed save must be retried, not the refresh", n)
	}
	db.ExecContext(ctx, `UPDATE accounts SET deleted_at = NULL WHERE id = ?`, a1.Account)
	acct, err := e.pool.Account(ctx, a1)
	if err != nil || acct.AccessToken != "at+" {
		t.Fatalf("after the disk recovered: %+v, %v", acct, err)
	}
	stored, _ := e.store.Accounts(ctx)
	if stored[0].RefreshToken != "rt+" || e.kind.Refreshes() != 1 {
		t.Errorf("stored %q after %d refreshes", stored[0].RefreshToken, e.kind.Refreshes())
	}
}

func TestTrafficSnapshotsAreWrittenAtMostEveryMinute(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	observe := func(used float64) {
		e.pool.ObserveQuota(e.keys[0], &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{
			{Name: "5h", Used: used, Shared: true},
		}}, false)
		e.pool.Wait()
	}
	stored := func() string {
		list, _ := e.store.Accounts(ctx)
		return string(list[0].Quota)
	}
	observe(0.1)
	first := stored()
	if !strings.Contains(first, `"used":0.1`) {
		t.Fatalf("first snapshot not written: %s", first)
	}
	e.clock.Add(30 * time.Second)
	observe(0.2)
	if stored() != first {
		t.Errorf("a second snapshot within the minute was written: %s", stored())
	}
	e.clock.Add(30 * time.Second)
	observe(0.3)
	if !strings.Contains(stored(), `"used":0.3`) {
		t.Errorf("the snapshot a minute later was not written: %s", stored())
	}
}

func TestStaticMember(t *testing.T) {
	e := newEnv(t, 0)
	local := &upstreamtest.Kind{KindName: "local", Serves: []upstream.Format{upstream.Chat}}
	e.pool.PutStatic(upstreamtest.Static(local))
	p, err := e.pool.Select(Target{Upstream: "local", Model: "qwen3"}, "", 1, nil)
	if err != nil || p.Key != (Key{Upstream: "local"}) || p.Alias != "local" {
		t.Fatalf("pick = %+v, %v", p, err)
	}
	acct, err := e.pool.Account(context.Background(), p.Key)
	if err != nil || acct.AccessToken != "" {
		t.Errorf("static account = %+v, %v", acct, err)
	}
	e.pool.MarkAuthError(p.Key)
	if s, _ := e.state(p.Key); s != AuthError {
		t.Fatalf("static member after auth_error = %s", s)
	}
	if err := e.pool.Enable(p.Key); err != nil {
		t.Fatalf("enable static member: %v", err)
	}
	if s, _ := e.state(p.Key); s != Healthy {
		t.Errorf("enabled static upstream = %s, want healthy", s)
	}
	e.pool.MarkAuthError(p.Key)
	e.pool.PutStatic(upstreamtest.Static(local)) // an edit starts it over
	if s, _ := e.state(p.Key); s != Healthy {
		t.Errorf("edited static upstream = %s", s)
	}
	e.pool.RemoveStatic("local")
	if _, ok := e.pool.Upstream("local"); ok {
		t.Error("removed static upstream still registered")
	}
}

func TestCooldownCancellationProtection(t *testing.T) {
	ctx := context.Background()

	t.Run("retry_after never cleared by poll", func(t *testing.T) {
		e := newEnv(t, 1)
		a1 := e.keys[0]
		polls := 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}, nil
		}
		e.pool.CoolRetryAfter(a1, t0.Add(30*time.Minute))
		// PollQuotas skips retry_after cooldowns even after settle delay.
		e.clock.Add(15 * time.Minute)
		e.pool.PollQuotas(ctx)
		if polls != 0 {
			t.Errorf("PollQuotas polled retry_after account %d times", polls)
		}
		// Direct ObserveQuota(..., poll=true) / manual RefreshQuota must also keep retry_after.
		e.pool.ObserveQuota(a1, &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}, true)
		if s, until := e.state(a1); s != Cooling || !until.Equal(t0.Add(30*time.Minute)) {
			t.Errorf("retry_after modified by poll: %s until %v", s, until)
		}
	})

	t.Run("unknown reset polls immediately to learn reset but enforces settle before clearing", func(t *testing.T) {
		e := newEnv(t, 1)
		a1 := e.keys[0]
		e.pool.Cool(a1, t0.Add(30*time.Minute)) // unknown reset (m.quota == nil, like Grok)
		polls := 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			// Lagging endpoint still shows headroom 1m after cooling.
			return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "7d", Used: 0.8, Shared: true}}}, nil
		}
		e.clock.Add(time.Minute)
		e.pool.PollQuotas(ctx)
		if polls != 1 {
			t.Fatalf("unknown-reset cooling account should be polled, got %d polls", polls)
		}
		if s, until := e.state(a1); s != Cooling || !until.Equal(t0.Add(30*time.Minute)) {
			t.Fatalf("lagging poll cleared cooldown within settle delay: %s until %v", s, until)
		}
		// After settle + poll interval, headroom clears the cooldown.
		e.clock.Add(10 * time.Minute)
		e.pool.PollQuotas(ctx)
		if s, _ := e.state(a1); s != Healthy || polls != 2 {
			t.Fatalf("after settle delay: %s, %d polls", s, polls)
		}
	})

	t.Run("unknown reset poll extends cooldown when exhausted", func(t *testing.T) {
		e := newEnv(t, 1)
		a1 := e.keys[0]
		e.pool.Cool(a1, t0.Add(30*time.Minute))
		realReset := t0.Add(5 * 24 * time.Hour)
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "7d", Used: 1.0, ResetsAt: realReset, Shared: true}}}, nil
		}
		e.clock.Add(time.Minute)
		e.pool.PollQuotas(ctx)
		if s, until := e.state(a1); s != Cooling || !until.Equal(realReset) {
			t.Fatalf("poll did not extend to real reset: %s until %v", s, until)
		}
	})

	t.Run("quota cooldown with retry_after floor never shortens below floor", func(t *testing.T) {
		e := newEnv(t, 1)
		a1 := e.keys[0]
		floor := t0.Add(20 * time.Minute)
		e.pool.CoolAccount(a1, t0.Add(2*time.Hour), floor)
		e.clock.Add(10 * time.Minute)
		e.pool.ObserveQuota(a1, &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}, true)
		if s, until := e.state(a1); s != Cooling || !until.Equal(floor) {
			t.Fatalf("shortened below retry_after floor: %s until %v, want %v", s, until, floor)
		}
		// A second poll while floor is still active cannot clear it either.
		e.clock.Add(5 * time.Minute)
		e.pool.ObserveQuota(a1, &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}, true)
		if s, until := e.state(a1); s != Cooling || !until.Equal(floor) {
			t.Fatalf("cleared retry_after floor early: %s until %v", s, until)
		}
	})
}

func TestStaleQuotaIgnored(t *testing.T) {
	e := newEnv(t, 1)
	a1 := e.keys[0]
	newer := &upstream.Quota{ObservedAt: t0.Add(5 * time.Minute), Windows: []upstream.Window{{Name: "5h", Used: 0.7, Shared: true}}}
	older := &upstream.Quota{ObservedAt: t0.Add(2 * time.Minute), Windows: []upstream.Window{{Name: "5h", Used: 0.2, Shared: true}}}
	e.pool.ObserveQuota(a1, newer, false)
	e.pool.ObserveQuota(a1, older, false)
	v := e.pool.Views()[0]
	if v.Quota == nil || len(v.Quota.Windows) != 1 || v.Quota.Windows[0].Used != 0.7 {
		t.Fatalf("stale quota overwrote newer snapshot: %+v", v.Quota)
	}
}

func TestMultiUpstreamSessionScopingAndHeadroom(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clock := upstreamtest.NewClock(t0)
	kA := &upstreamtest.Kind{KindName: "upA", Serves: []upstream.Format{upstream.Messages}}
	kB := &upstreamtest.Kind{KindName: "upB", Serves: []upstream.Format{upstream.Responses}}
	var keysA, keysB []Key
	for _, kind := range []string{"upA", "upB"} {
		for i := range 2 {
			id, err := st.InsertAccount(ctx, store.Account{
				Kind: kind, Alias: kind + "-" + string(rune('1'+i)),
				Credentials: upstream.Credentials{AccessToken: "at", RefreshToken: "rt", ExpiresAt: t0.Add(24 * time.Hour)},
			}, t0)
			if err != nil {
				t.Fatal(err)
			}
			k := Key{Upstream: kind, Account: id}
			if kind == "upA" {
				keysA = append(keysA, k)
			} else {
				keysB = append(keysB, k)
			}
		}
	}
	p, err := New(ctx, st, metrics.New(), slog.New(slog.DiscardHandler), clock.Now, kA, kB)
	if err != nil {
		t.Fatal(err)
	}

	// Same session on upA and upB maintains independent bindings.
	pA, err := p.Select(Target{Upstream: "upA", Model: "m"}, "shared-sess", 1, nil)
	if err != nil || pA.Key != keysA[0] {
		t.Fatalf("upA pick = %+v, %v", pA, err)
	}
	p.CommitBinding(pA.Key, "shared-sess", 1)
	p.Release(pA.Key)

	pB, err := p.Select(Target{Upstream: "upB", Model: "m"}, "shared-sess", 1, nil)
	if err != nil || pB.Key != keysB[0] {
		t.Fatalf("upB pick = %+v, %v", pB, err)
	}
	p.CommitBinding(pB.Key, "shared-sess", 1)
	p.Release(pB.Key)

	// Re-selecting on upA must still hit Bound keysA[0] (not clobbered by upB).
	pA2, err := p.Select(Target{Upstream: "upA", Model: "m"}, "shared-sess", 1, nil)
	if err != nil || pA2.Key != keysA[0] || pA2.Sticky != Bound {
		t.Fatalf("upA re-pick = %+v, %v; want keysA[0] bound", pA2, err)
	}
	p.Release(pA2.Key)

	// Fresh keyed session picks the account with more shared-window headroom.
	p.ObserveQuota(keysA[0], &upstream.Quota{ObservedAt: t0, Windows: []upstream.Window{{Name: "5h", Used: 0.85, Shared: true}}}, false)
	p.ObserveQuota(keysA[1], &upstream.Quota{ObservedAt: t0, Windows: []upstream.Window{{Name: "5h", Used: 0.25, Shared: true}}}, false)
	p.Wait()
	pFresh, err := p.Select(Target{Upstream: "upA", Model: "m"}, "fresh-sess", 1, nil)
	if err != nil || pFresh.Key != keysA[1] || pFresh.Sticky != Fresh {
		t.Fatalf("fresh session = %+v, %v; want keysA[1] (more headroom)", pFresh, err)
	}
	p.Release(pFresh.Key)
}

func TestCredentialsFastPathStatusAndDue(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	a1 := e.keys[0]

	// Fast path (token far from expiry) must reject disabled and auth_error accounts.
	if err := e.pool.Disable(a1); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Account(ctx, a1); err == nil {
		t.Fatal("fast path returned credentials for disabled account")
	}
	if err := e.pool.Enable(a1); err != nil {
		t.Fatal(err)
	}
	e.pool.MarkAuthError(a1)
	if _, err := e.pool.Account(ctx, a1); err == nil {
		t.Fatal("fast path returned credentials for auth_error account")
	}
	if err := e.pool.Enable(a1); err != nil {
		t.Fatal(err)
	}

	// ForceRefresh with an already-replaced rejected token must STILL refresh if
	// the current token is within refreshAhead.
	e.clock.Add(24*time.Hour - 2*time.Minute)
	acct, err := e.pool.ForceRefresh(ctx, a1, "old-token-already-replaced")
	if err != nil || acct.AccessToken != "at+" || e.kind.Refreshes() != 1 {
		t.Fatalf("ForceRefresh near expiry = %+v, %v, refreshes=%d; want refreshed at+", acct, err, e.kind.Refreshes())
	}
}

func TestTransientRefreshFallbackAndBackoff(t *testing.T) {
	ctx := context.Background()

	t.Run("preemptive transient failure returns still-valid token with 60s backoff", func(t *testing.T) {
		e := newEnv(t, 1)
		a1 := e.keys[0]
		e.clock.Add(24*time.Hour - 3*time.Minute) // within refreshAhead (5m), still valid for 3m
		e.kind.OnRefresh = func(upstream.Credentials) (upstream.Credentials, error) {
			return upstream.Credentials{}, errors.New("503 token endpoint")
		}
		acct, err := e.pool.Account(ctx, a1)
		if err != nil || acct.AccessToken != "at" {
			t.Fatalf("preemptive transient failure = %+v, %v; want still-valid at", acct, err)
		}
		if e.kind.Refreshes() != 1 {
			t.Fatalf("refreshes = %d, want 1", e.kind.Refreshes())
		}
		// Calls during the 60s backoff reuse the still-valid token without hitting Refresh.
		e.clock.Add(30 * time.Second)
		acct, err = e.pool.Account(ctx, a1)
		if err != nil || acct.AccessToken != "at" || e.kind.Refreshes() != 1 {
			t.Fatalf("during backoff = %+v, %v, refreshes=%d", acct, err, e.kind.Refreshes())
		}
		// After 60s backoff, Refresh is retried and succeeds.
		e.clock.Add(30 * time.Second)
		e.kind.OnRefresh = nil
		acct, err = e.pool.Account(ctx, a1)
		if err != nil || acct.AccessToken != "at+" || e.kind.Refreshes() != 2 {
			t.Fatalf("after backoff = %+v, %v, refreshes=%d", acct, err, e.kind.Refreshes())
		}
	})

	t.Run("expired transient failure applies backoff and avoid", func(t *testing.T) {
		e := newEnv(t, 2)
		a1, a2 := e.keys[0], e.keys[1]
		e.clock.Add(24 * time.Hour) // expired
		e.kind.OnRefresh = func(upstream.Credentials) (upstream.Credentials, error) {
			return upstream.Credentials{}, errors.New("dial tcp: timeout")
		}
		if _, err := e.pool.Account(ctx, a1); err == nil {
			t.Fatal("expired transient failure succeeded")
		}
		// Second call within 60s hits backoff without another Refresh storm.
		e.clock.Add(15 * time.Second)
		if _, err := e.pool.Account(ctx, a1); err == nil {
			t.Fatal("expired call during backoff succeeded")
		}
		if e.kind.Refreshes() != 1 {
			t.Fatalf("refreshes during backoff = %d, want 1", e.kind.Refreshes())
		}
		// Select avoids a1 in favor of a2 during the avoid window.
		p, err := e.pool.Select(fake, "", 1, nil)
		if err != nil || p.Key != a2 {
			t.Fatalf("Select during transient refresh avoid = %+v, %v; want a2", p, err)
		}
		e.pool.Release(p.Key)
		// After 60s backoff expires, Refresh is attempted again.
		e.clock.Add(45 * time.Second)
		e.kind.OnRefresh = nil
		acct, err := e.pool.Account(ctx, a1)
		if err != nil || acct.AccessToken != "at+" || e.kind.Refreshes() != 2 {
			t.Fatalf("after backoff recovery = %+v, %v, refreshes=%d", acct, err, e.kind.Refreshes())
		}
	})
}

func TestSetStatusRollbackAndReloginSerialization(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	a1 := e.keys[0]

	// If SaveAccountState fails (retired row), setStatus must not mutate in-memory status.
	db := e.store.DB()
	db.ExecContext(ctx, `UPDATE accounts SET deleted_at = 1 WHERE id = ?`, a1.Account)
	if err := e.pool.Disable(a1); err == nil {
		t.Fatal("Disable succeeded on deleted row")
	}
	if s, _ := e.state(a1); s != Healthy {
		t.Fatalf("failed Disable mutated in-memory status to %s", s)
	}
	db.ExecContext(ctx, `UPDATE accounts SET deleted_at = NULL WHERE id = ?`, a1.Account)

	// Relogin serialized with async ObserveQuota saves must keep active status & new plan.
	e.pool.MarkAuthError(a1)
	e.pool.ObserveQuota(a1, &upstream.Quota{ObservedAt: t0, Windows: []upstream.Window{{Name: "5h", Used: 0.2, Shared: true}}}, false)
	err := e.pool.Relogin(ctx, a1.Account, &upstream.Enrollment{
		Credentials: upstream.Credentials{AccessToken: "at-new", RefreshToken: "rt-new", ExpiresAt: t0.Add(24 * time.Hour)},
		Label:       "user@example.com",
		Plan:        "pro",
	})
	if err != nil {
		t.Fatalf("Relogin: %v", err)
	}
	e.pool.Wait()
	e.reload(t)
	v := e.pool.Views()[0]
	if v.State != Healthy || v.Plan != "pro" || v.Label != "user@example.com" {
		t.Fatalf("after Relogin + reload: %+v", v)
	}
}

func TestPassiveQuotaMergeNonDestructive(t *testing.T) {
	e := newEnv(t, 2)
	a1, a2 := e.keys[0], e.keys[1]
	reset5h := t0.Add(3 * time.Hour)
	reset7d := t0.Add(4 * 24 * time.Hour)
	resetFable := t0.Add(6 * 24 * time.Hour)

	// Full poll populates Plan, PolledAt, 5h, 7d and poll-only 7d_fable.
	e.pool.ObserveQuota(a1, &upstream.Quota{
		Plan: "max",
		Windows: []upstream.Window{
			{Name: "7d_fable", Used: 0.5, ResetsAt: resetFable},
			{Name: "7d", Used: 0.04, ResetsAt: reset7d, Shared: true},
			{Name: "5h", Used: 0.15, ResetsAt: reset5h, Shared: true},
		},
	}, true)
	before := e.pool.Views()[0].Quota
	if before == nil || !before.ObservedAt.Equal(t0) || !before.PolledAt.Equal(t0) {
		t.Fatalf("after full poll: %+v", before)
	}

	// Passive response header arrives 1m later with only 7d + new overage window,
	// empty Plan, and response Notes. It must preserve 5h, 7d_fable, Plan, and PolledAt.
	e.clock.Add(time.Minute)
	e.pool.ObserveQuota(a1, &upstream.Quota{
		ObservedAt: e.clock.Now(),
		Windows: []upstream.Window{
			{Name: "overage", Used: 0.05, Status: "allowed"},
			{Name: "7d", Used: 0.12, ResetsAt: reset7d, Shared: true, Status: "allowed"},
		},
		Notes: map[string]string{"status": "allowed", "representative_claim": "seven_day"},
	}, false)
	e.pool.Wait()

	after := e.pool.Views()[0].Quota
	wantWindows := []upstream.Window{
		{Name: "5h", Used: 0.15, ResetsAt: reset5h, Shared: true},
		{Name: "7d", Used: 0.12, ResetsAt: reset7d, Shared: true, Status: "allowed"},
		{Name: "7d_fable", Used: 0.5, ResetsAt: resetFable},
		{Name: "overage", Used: 0.05, Status: "allowed"},
	}
	if !reflect.DeepEqual(after.Windows, wantWindows) {
		t.Errorf("merged windows\n got %+v\nwant %+v", after.Windows, wantWindows)
	}
	if after.Plan != "max" {
		t.Errorf("Plan = %q, want max", after.Plan)
	}
	if !after.PolledAt.Equal(t0) {
		t.Errorf("PolledAt = %v, want preserved %v", after.PolledAt, t0)
	}
	if !after.ObservedAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("ObservedAt = %v, want %v", after.ObservedAt, t0.Add(time.Minute))
	}
	if after.Notes["status"] != "allowed" || after.Notes["representative_claim"] != "seven_day" {
		t.Errorf("Notes = %+v", after.Notes)
	}
	// Earlier snapshot pointer must not have been mutated in place.
	if len(before.Windows) != 3 || before.Windows[1].Used != 0.04 {
		t.Errorf("prior snapshot was mutated in place: %+v", before)
	}

	// Passive header on nil quota stores zero PolledAt.
	e.pool.ObserveQuota(a2, &upstream.Quota{
		ObservedAt: e.clock.Now(),
		PolledAt:   e.clock.Now(), // must be ignored on passive header
		Windows:    []upstream.Window{{Name: "7d", Used: 0.2, Shared: true}},
	}, false)
	e.pool.Wait()
	v2 := e.pool.Views()[1].Quota
	if v2 == nil || !v2.PolledAt.IsZero() || len(v2.Windows) != 1 || v2.Windows[0].Name != "7d" {
		t.Fatalf("passive on nil quota = %+v", v2)
	}
}

func TestPeriodicPollingJitterBootAnd429Preservation(t *testing.T) {
	ctx := context.Background()

	// Verify jitter bounds [3m45s, 6m15s] and non-degeneracy.
	minD, maxD := pollEvery-pollEvery/4, pollEvery+pollEvery/4
	seen := map[time.Duration]bool{}
	for range 200 {
		d := jitterDuration(pollEvery)
		if d < minD || d > maxD {
			t.Fatalf("jitterDuration(%v) = %v, outside [%v, %v]", pollEvery, d, minD, maxD)
		}
		seen[d] = true
	}
	if len(seen) < 10 {
		t.Errorf("jitterDuration produced too few distinct values: %d", len(seen))
	}

	t.Run("nil quota polls immediately and respects 2m retry guard on 429", func(t *testing.T) {
		e := newEnv(t, 1)
		polls := 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			return nil, upstream.StatusError(429, "rate_limit_error")
		}
		e.pool.PollQuotas(ctx)
		if polls != 1 {
			t.Fatalf("boot poll for nil quota: %d polls, want 1", polls)
		}
		e.clock.Add(time.Minute)
		e.pool.PollQuotas(ctx)
		if polls != 1 {
			t.Fatalf("retried nil quota within 2m guard: %d polls", polls)
		}
		e.clock.Add(time.Minute)
		e.pool.PollQuotas(ctx)
		if polls != 2 {
			t.Fatalf("did not retry nil quota after 2m guard: %d polls", polls)
		}
	})

	t.Run("window reset passed respects 2m retry guard and 429 preserves last-good quota", func(t *testing.T) {
		e := newEnv(t, 1)
		e.pool.jitter = func(d time.Duration) time.Duration { return d }
		a1 := e.keys[0]
		e.pool.ObserveQuota(a1, &upstream.Quota{
			ObservedAt: t0,
			Plan:       "max",
			Windows: []upstream.Window{
				{Name: "5h", Used: 0.4, ResetsAt: t0.Add(30 * time.Second), Shared: true},
				{Name: "7d_fable", Used: 0.7, ResetsAt: t0.Add(5 * 24 * time.Hour)},
			},
		}, true)
		polls := 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			return nil, upstream.StatusError(429, "rate_limit_error")
		}
		// Reset passed at +30s, but at +1m we are still under the 2m retry guard.
		e.clock.Add(time.Minute)
		e.pool.PollQuotas(ctx)
		if polls != 0 {
			t.Fatalf("polled at +1m inside 2m retry guard: %d polls", polls)
		}
		// At +2m the retry guard clears and poll runs (returning 429).
		e.clock.Add(time.Minute)
		e.pool.PollQuotas(ctx)
		if polls != 1 {
			t.Fatalf("did not poll at +2m after reset: %d polls", polls)
		}
		// Last-good quota must be completely preserved on 429.
		q := e.pool.Views()[0].Quota
		if q == nil || len(q.Windows) != 2 || q.Windows[0].Used != 0.4 || q.Windows[1].Name != "7d_fable" {
			t.Fatalf("429 clobbered last-good quota: %+v", q)
		}
		// Must not retry immediately at +1m after the 429.
		e.clock.Add(time.Minute)
		e.pool.PollQuotas(ctx)
		if polls != 1 {
			t.Fatalf("retried 429 after 1m: %d polls", polls)
		}
	})

	t.Run("persisted PolledAt restored on reload skips fresh and refreshes legacy", func(t *testing.T) {
		e := newEnv(t, 2)
		a1, a2 := e.keys[0], e.keys[1]
		// a1 gets a full poll at t0 (persists polled_at).
		e.pool.ObserveQuota(a1, &upstream.Quota{
			ObservedAt: t0,
			Windows:    []upstream.Window{{Name: "7d", Used: 0.2, ResetsAt: t0.Add(24 * time.Hour), Shared: true}},
		}, true)
		// a2 simulates a legacy DB row with quota JSON lacking polled_at.
		legacyJSON, _ := json.Marshal(&upstream.Quota{
			ObservedAt: t0,
			Windows:    []upstream.Window{{Name: "7d", Used: 0.04, ResetsAt: t0.Add(24 * time.Hour), Shared: true}},
		})
		if err := e.store.SaveAccountState(ctx, a2.Account, store.AccountState{Status: store.StatusActive, Quota: legacyJSON}); err != nil {
			t.Fatal(err)
		}

		// Reload 1 minute later: a1 has fresh PolledAt (skip boot poll), a2 has zero PolledAt (poll immediately).
		e.clock.Add(time.Minute)
		e.reload(t)
		var polled []int64
		e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
			polled = append(polled, acct.ID)
			return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "7d", Used: 0.1, ResetsAt: e.clock.Now().Add(24 * time.Hour), Shared: true}}}, nil
		}
		e.pool.PollQuotas(ctx)
		if !slices.Equal(polled, []int64{a2.Account}) {
			t.Fatalf("boot poll after reload = %v, want only legacy account [%d]", polled, a2.Account)
		}
		// Advance past max jitter (6m15s from t0 -> +6m from t0+1m = t0+7m): a1 is now due!
		e.clock.Add(6 * time.Minute)
		e.pool.PollQuotas(ctx)
		if !slices.Contains(polled, a1.Account) {
			t.Fatalf("a1 not polled after max jitter interval: polled=%v", polled)
		}
	})
}

func TestPollQuotasPacingAndCancellation(t *testing.T) {
	e := newEnv(t, 2)
	e.pool.paceDelay = 40 * time.Millisecond
	var times []time.Time
	e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
		times = append(times, time.Now())
		return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}, nil
	}
	e.pool.PollQuotas(context.Background())
	if len(times) != 2 {
		t.Fatalf("polled %d accounts, want 2", len(times))
	}
	if gap := times[1].Sub(times[0]); gap < 30*time.Millisecond {
		t.Errorf("same-upstream pacing gap = %v, want >= 30ms", gap)
	}

	// Context canceled during pacing stops before second account.
	e2 := newEnv(t, 2)
	e2.pool.paceDelay = time.Second
	ctx, cancel := context.WithCancel(context.Background())
	var count int
	e2.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
		count++
		cancel()
		return &upstream.Quota{ObservedAt: e2.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.1, Shared: true}}}, nil
	}
	e2.pool.PollQuotas(ctx)
	if count != 1 {
		t.Errorf("canceled during pacing polled %d accounts, want 1", count)
	}
}

func TestRefreshAllQuotasCooldownAndSerialization(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 4)
	e.pool.paceDelay = 0
	a1, a2, a3, a4 := e.keys[0], e.keys[1], e.keys[2], e.keys[3]
	if err := e.pool.Disable(a3); err != nil {
		t.Fatal(err)
	}
	e.pool.MarkAuthError(a4)
	staticUp := &upstreamtest.Kind{KindName: "local", Serves: []upstream.Format{upstream.Chat}}
	e.pool.PutStatic(upstreamtest.Static(staticUp))

	var calls atomic.Int32
	e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
		calls.Add(1)
		return &upstream.Quota{
			ObservedAt: e.clock.Now(),
			Windows:    []upstream.Window{{Name: "5h", Used: 0.25, Shared: true}},
		}, nil
	}

	// First refresh hits only the two enabled active OAuth accounts (a1, a2).
	res, err := e.pool.RefreshAllQuotas(ctx, ManualRefreshAllCooldown)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Refreshed, []string{"a1", "a2"}) || len(res.Skipped) != 0 || res.Errors != nil || res.RetryAfterS != 0 {
		t.Fatalf("first RefreshAllQuotas = %+v", res)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls.Load())
	}

	// Within 30s cooldown (after 10s), both are skipped with retry_after_s = 20 and 0 upstream calls.
	e.clock.Add(10 * time.Second)
	res, err = e.pool.RefreshAllQuotas(ctx, ManualRefreshAllCooldown)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Refreshed) != 0 || !slices.Equal(res.Skipped, []string{"a1", "a2"}) || res.RetryAfterS != 20 {
		t.Fatalf("cooldown RefreshAllQuotas = %+v", res)
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls during cooldown = %d, want 2", calls.Load())
	}

	// Concurrent calls serialize so the second sees the first's fresh poll and makes 0 duplicate calls.
	e.clock.Add(25 * time.Second) // past 30s cooldown
	started := make(chan struct{})
	release := make(chan struct{})
	var firstOnce sync.Once
	e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
		calls.Add(1)
		if acct.ID == a1.Account {
			firstOnce.Do(func() {
				close(started)
				<-release
			})
		}
		return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.3, Shared: true}}}, nil
	}
	var wg sync.WaitGroup
	var r1, r2 RefreshAllResult
	wg.Go(func() { r1, _ = e.pool.RefreshAllQuotas(ctx, ManualRefreshAllCooldown) })
	<-started
	wg.Go(func() { r2, _ = e.pool.RefreshAllQuotas(ctx, ManualRefreshAllCooldown) })
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if calls.Load() != 4 {
		t.Fatalf("concurrent calls made %d upstream fetches, want 4 (2 + 2, zero duplicates)", calls.Load())
	}
	if !slices.Equal(r1.Refreshed, []string{"a1", "a2"}) || !slices.Equal(r2.Skipped, []string{"a1", "a2"}) || r2.RetryAfterS != 30 {
		t.Fatalf("serialized results r1=%+v r2=%+v", r1, r2)
	}

	// Error on one account records Errors[alias], refreshes the other, preserves last-good quota, and stamps cooldown.
	e.clock.Add(30 * time.Second)
	e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
		if acct.ID == a1.Account {
			return nil, upstream.StatusError(429, "rate_limit_error")
		}
		return &upstream.Quota{ObservedAt: e.clock.Now(), Windows: []upstream.Window{{Name: "5h", Used: 0.5, Shared: true}}}, nil
	}
	res, err = e.pool.RefreshAllQuotas(ctx, ManualRefreshAllCooldown)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Refreshed, []string{"a2"}) || len(res.Skipped) != 0 || !strings.Contains(res.Errors["a1"], "429") {
		t.Fatalf("partial error RefreshAllQuotas = %+v", res)
	}
	// a1 preserved its last-good quota (0.3).
	if q := e.pool.Views()[0].Quota; q == nil || len(q.Windows) != 1 || q.Windows[0].Used != 0.3 {
		t.Fatalf("a1 quota after 429 = %+v, want preserved 0.3", q)
	}
	// Immediate retry skips BOTH a1 and a2 (a1's failed attempt stamped cooldown).
	res, err = e.pool.RefreshAllQuotas(ctx, ManualRefreshAllCooldown)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Refreshed) != 0 || !slices.Equal(res.Skipped, []string{"a1", "a2"}) {
		t.Fatalf("immediate retry after 429 = %+v, want both skipped", res)
	}

	// Single-account RefreshQuotaWithCooldown respects 15s cooldown.
	e.clock.Add(10 * time.Second)
	refreshed, wait, err := e.pool.RefreshQuotaWithCooldown(ctx, a2, ManualRefreshOneCooldown)
	if err != nil || refreshed || wait != 5*time.Second {
		t.Fatalf("within 15s cooldown: refreshed=%v wait=%v err=%v", refreshed, wait, err)
	}
	e.clock.Add(5 * time.Second)
	refreshed, wait, err = e.pool.RefreshQuotaWithCooldown(ctx, a2, ManualRefreshOneCooldown)
	if err != nil || !refreshed || wait != 0 {
		t.Fatalf("after 15s cooldown: refreshed=%v wait=%v err=%v", refreshed, wait, err)
	}

	// Explicit single-account refresh works on disabled accounts (preserving disabled status)
	// and rejects auth_error accounts with ErrAccountAuthError.
	refreshed, wait, err = e.pool.RefreshQuotaWithCooldown(ctx, a3, ManualRefreshOneCooldown)
	if err != nil || !refreshed || wait != 0 {
		t.Fatalf("disabled account single refresh: refreshed=%v wait=%v err=%v", refreshed, wait, err)
	}
	if st, _ := e.state(a3); st != Disabled {
		t.Fatalf("disabled account state changed to %s after refresh", st)
	}
	if _, _, err := e.pool.RefreshQuotaWithCooldown(ctx, a4, ManualRefreshOneCooldown); !errors.Is(err, ErrAccountAuthError) {
		t.Fatalf("auth_error single refresh err = %v, want ErrAccountAuthError", err)
	}
}

func TestPassiveHeaderDoesNotMaskPollOnlyWindowReset(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, 1)
	e.pool.jitter = func(d time.Duration) time.Duration { return d }
	a1 := e.keys[0]

	// Full poll at t0 with poll-only 7d_fable resetting at t0+2m.
	e.pool.ObserveQuota(a1, &upstream.Quota{
		ObservedAt: t0,
		Windows: []upstream.Window{
			{Name: "7d", Used: 0.2, ResetsAt: t0.Add(4 * 24 * time.Hour), Shared: true},
			{Name: "7d_fable", Used: 0.9, ResetsAt: t0.Add(2 * time.Minute)},
		},
	}, true)

	// At t0+2m30s (after 7d_fable reset, before 5m periodic deadline), a passive header
	// arrives updating ObservedAt to t0+2m30s with only 7d.
	e.clock.Add(2*time.Minute + 30*time.Second)
	e.pool.ObserveQuota(a1, &upstream.Quota{
		ObservedAt: e.clock.Now(),
		Windows:    []upstream.Window{{Name: "7d", Used: 0.22, ResetsAt: t0.Add(4 * 24 * time.Hour), Shared: true}},
	}, false)

	polls := 0
	e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
		polls++
		return &upstream.Quota{
			ObservedAt: e.clock.Now(),
			Windows: []upstream.Window{
				{Name: "7d", Used: 0.22, ResetsAt: t0.Add(4 * 24 * time.Hour), Shared: true},
				{Name: "7d_fable", Used: 0, ResetsAt: e.clock.Now().Add(7 * 24 * time.Hour)},
			},
		}, nil
	}
	e.pool.PollQuotas(ctx)
	if polls != 1 {
		t.Fatalf("polls = %d, want 1 (passive ObservedAt must not mask poll-only window reset)", polls)
	}
}

func TestLegacyClaudeWindowNamesCanonicalizedOnLoadAndMerge(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	clock := upstreamtest.NewClock(t0)
	claudeKind := &upstreamtest.Kind{KindName: string(upstream.KindClaude), Serves: []upstream.Format{upstream.Messages}}
	id, err := st.InsertAccount(ctx, store.Account{
		Kind: string(upstream.KindClaude), Alias: "claude-1",
		Credentials: upstream.Credentials{AccessToken: "at", RefreshToken: "rt", ExpiresAt: t0.Add(24 * time.Hour)},
	}, t0)
	if err != nil {
		t.Fatal(err)
	}
	legacyJSON, _ := json.Marshal(&upstream.Quota{
		ObservedAt: t0,
		Windows: []upstream.Window{
			{Name: "seven_day", Used: 0.1, ResetsAt: t0.Add(5 * 24 * time.Hour), Shared: true},
			{Name: "seven_day_fable", Used: 0.5, ResetsAt: t0.Add(6 * 24 * time.Hour)},
			{Name: "7d_oi", Used: 0.6, ResetsAt: t0.Add(6 * 24 * time.Hour)},
			{Name: "five_hour_sonnet", Used: 0.2},
		},
	})
	if err := st.SaveAccountState(ctx, id, store.AccountState{Status: store.StatusActive, Quota: legacyJSON}); err != nil {
		t.Fatal(err)
	}
	p, err := New(ctx, st, metrics.New(), slog.New(slog.DiscardHandler), clock.Now, claudeKind)
	if err != nil {
		t.Fatal(err)
	}
	k := Key{Upstream: string(upstream.KindClaude), Account: id}
	q := p.Views()[0].Quota
	wantLoaded := []string{"7d", "5h_sonnet", "7d_fable"}
	var gotLoaded []string
	for _, w := range q.Windows {
		gotLoaded = append(gotLoaded, w.Name)
	}
	if !slices.Equal(gotLoaded, wantLoaded) {
		t.Fatalf("loaded Claude windows = %v, want %v", gotLoaded, wantLoaded)
	}
	// Passive merge with canonical 7d_fable updates in place with zero duplicates.
	clock.Add(time.Minute)
	p.ObserveQuota(k, &upstream.Quota{
		ObservedAt: clock.Now(),
		Windows:    []upstream.Window{{Name: "7d_fable", Used: 0.75, ResetsAt: t0.Add(6 * 24 * time.Hour)}},
	}, false)
	p.Wait()
	q2 := p.Views()[0].Quota
	if len(q2.Windows) != 3 || q2.Windows[2].Name != "7d_fable" || q2.Windows[2].Used != 0.75 {
		t.Fatalf("merged Claude windows = %+v", q2.Windows)
	}
}

type timeoutNetErr struct{ msg string }

func (e timeoutNetErr) Error() string   { return e.msg }
func (e timeoutNetErr) Timeout() bool   { return true }
func (e timeoutNetErr) Temporary() bool { return true }

func TestQuotaPoll401RefreshAndTransportRetry(t *testing.T) {
	ctx := context.Background()

	t.Run("401 forces refresh and retries once", func(t *testing.T) {
		e := newEnv(t, 1)
		e.pool.retryDelay = 0
		polls := 0
		e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
			polls++
			if acct.AccessToken == "at" {
				return nil, fmt.Errorf("codex usage: %w", upstream.StatusError(401, "invalid_token"))
			}
			return &upstream.Quota{
				ObservedAt: e.clock.Now(),
				Windows:    []upstream.Window{{Name: "5h", Used: 0.35, Shared: true}},
			}, nil
		}
		e.pool.PollQuotas(ctx)
		if polls != 2 || e.kind.Refreshes() != 1 {
			t.Fatalf("polls=%d refreshes=%d, want 2/1", polls, e.kind.Refreshes())
		}
		if s, _ := e.state(e.keys[0]); s != Healthy {
			t.Fatalf("state = %s, want healthy", s)
		}
		q := e.pool.Views()[0].Quota
		if q == nil || len(q.Windows) != 1 || q.Windows[0].Used != 0.35 {
			t.Fatalf("quota = %+v, want 0.35", q)
		}
		stored, _ := e.store.Accounts(ctx)
		if stored[0].AccessToken != "at+" {
			t.Fatalf("stored access token = %q, want at+", stored[0].AccessToken)
		}
	})

	t.Run("401 with revoked refresh token marks active account auth_error", func(t *testing.T) {
		e := newEnv(t, 1)
		e.pool.retryDelay = 0
		a1 := e.keys[0]
		e.pool.ObserveQuota(a1, &upstream.Quota{
			ObservedAt: t0,
			Windows:    []upstream.Window{{Name: "5h", Used: 0.25, Shared: true}},
		}, true)
		e.clock.Add(10 * time.Minute)
		polls := 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			return nil, fmt.Errorf("codex usage: %w", upstream.StatusError(401, "token_revoked"))
		}
		e.kind.OnRefresh = func(upstream.Credentials) (upstream.Credentials, error) {
			return upstream.Credentials{}, &upstream.OAuthError{Code: "refresh_token_revoked"}
		}
		e.pool.PollQuotas(ctx)
		if polls != 1 || e.kind.Refreshes() != 1 {
			t.Fatalf("polls=%d refreshes=%d, want 1/1", polls, e.kind.Refreshes())
		}
		if s, _ := e.state(a1); s != AuthError {
			t.Fatalf("state = %s, want auth_error", s)
		}
		if q := e.pool.Views()[0].Quota; q == nil || len(q.Windows) != 1 || q.Windows[0].Used != 0.25 {
			t.Fatalf("quota after auth_error = %+v, want preserved 0.25", q)
		}
		var text strings.Builder
		e.reg.Write(&text, nil)
		if !strings.Contains(text.String(), `raidho_refresh_failures_total{upstream="fake",error="refresh_token_revoked"} 1`) {
			t.Fatalf("metrics lack refresh_token_revoked:\n%s", text.String())
		}
	})

	t.Run("401 on disabled account admin refresh keeps disabled", func(t *testing.T) {
		e := newEnv(t, 1)
		e.pool.retryDelay = 0
		a1 := e.keys[0]
		if err := e.pool.Disable(a1); err != nil {
			t.Fatal(err)
		}
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			return nil, upstream.StatusError(401, "unauthorized")
		}
		e.kind.OnRefresh = func(upstream.Credentials) (upstream.Credentials, error) {
			return upstream.Credentials{}, &upstream.OAuthError{Code: "invalid_grant"}
		}
		if err := e.pool.RefreshQuota(ctx, a1); err == nil {
			t.Fatal("expected error from revoked disabled refresh")
		}
		if e.kind.Refreshes() != 1 {
			t.Fatalf("refreshes = %d, want 1", e.kind.Refreshes())
		}
		if s, _ := e.state(a1); s != Disabled {
			t.Fatalf("disabled account state changed to %s", s)
		}
	})

	t.Run("401 after successful refresh does not mark auth_error", func(t *testing.T) {
		e := newEnv(t, 1)
		e.pool.retryDelay = 0
		a1 := e.keys[0]
		e.pool.ObserveQuota(a1, &upstream.Quota{
			ObservedAt: t0,
			Windows:    []upstream.Window{{Name: "5h", Used: 0.2, Shared: true}},
		}, true)
		e.clock.Add(10 * time.Minute)
		polls := 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			return nil, upstream.StatusError(401, "usage_endpoint_broken")
		}
		e.pool.PollQuotas(ctx)
		if polls != 2 || e.kind.Refreshes() != 1 {
			t.Fatalf("polls=%d refreshes=%d, want 2/1", polls, e.kind.Refreshes())
		}
		if s, _ := e.state(a1); s != Healthy {
			t.Fatalf("state = %s, want healthy (usage outage must not kill inference)", s)
		}
		if q := e.pool.Views()[0].Quota; q == nil || len(q.Windows) != 1 || q.Windows[0].Used != 0.2 {
			t.Fatalf("quota = %+v, want preserved 0.2", q)
		}
	})

	t.Run("401 after proactive entry refresh does not double-refresh", func(t *testing.T) {
		e := newEnv(t, 1)
		e.pool.retryDelay = 0
		e.clock.Add(24*time.Hour - 2*time.Minute) // triggers entry refresh at -> at+
		polls := 0
		e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
			polls++
			if acct.AccessToken != "at+" {
				t.Errorf("expected refreshed token at+, got %q", acct.AccessToken)
			}
			return nil, upstream.StatusError(401, "still_unauthorized")
		}
		e.pool.PollQuotas(ctx)
		if polls != 1 || e.kind.Refreshes() != 1 {
			t.Fatalf("polls=%d refreshes=%d, want 1/1 (no double refresh)", polls, e.kind.Refreshes())
		}
		if s, _ := e.state(e.keys[0]); s != Healthy {
			t.Fatalf("state = %s, want healthy", s)
		}
	})

	t.Run("403 and 429 never refresh or retry", func(t *testing.T) {
		for _, status := range []int{403, 429} {
			e := newEnv(t, 1)
			e.pool.retryDelay = 0
			a1 := e.keys[0]
			e.pool.ObserveQuota(a1, &upstream.Quota{
				ObservedAt: t0,
				Windows:    []upstream.Window{{Name: "5h", Used: 0.15, Shared: true}},
			}, true)
			e.clock.Add(10 * time.Minute)
			polls := 0
			e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
				polls++
				return nil, upstream.StatusError(status, "blocked")
			}
			e.pool.PollQuotas(ctx)
			if polls != 1 || e.kind.Refreshes() != 0 {
				t.Fatalf("status %d: polls=%d refreshes=%d, want 1/0", status, polls, e.kind.Refreshes())
			}
			if s, _ := e.state(a1); s != Healthy {
				t.Fatalf("status %d: state=%s, want healthy", status, s)
			}
			if q := e.pool.Views()[0].Quota; q == nil || len(q.Windows) != 1 || q.Windows[0].Used != 0.15 {
				t.Fatalf("status %d: quota=%+v, want preserved 0.15", status, q)
			}
		}
	})

	t.Run("pre-response transport errors retry once", func(t *testing.T) {
		e := newEnv(t, 1)
		e.pool.retryDelay = 0
		polls := 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			if polls == 1 {
				return nil, fmt.Errorf("claude usage: %w", timeoutNetErr{"net/http: TLS handshake timeout"})
			}
			return &upstream.Quota{
				ObservedAt: e.clock.Now(),
				Windows:    []upstream.Window{{Name: "5h", Used: 0.42, Shared: true}},
			}, nil
		}
		e.pool.PollQuotas(ctx)
		if polls != 2 || e.kind.Refreshes() != 0 {
			t.Fatalf("polls=%d refreshes=%d, want 2/0", polls, e.kind.Refreshes())
		}
		if q := e.pool.Views()[0].Quota; q == nil || len(q.Windows) != 1 || q.Windows[0].Used != 0.42 {
			t.Fatalf("quota = %+v, want 0.42", q)
		}

		// Persistent EOF retries once and stops without changing state.
		e.clock.Add(10 * time.Minute)
		polls = 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			return nil, fmt.Errorf("codex usage: %w", io.ErrUnexpectedEOF)
		}
		e.pool.PollQuotas(ctx)
		if polls != 2 {
			t.Fatalf("persistent EOF polls = %d, want 2", polls)
		}
		if s, _ := e.state(e.keys[0]); s != Healthy {
			t.Fatalf("state after EOF = %s, want healthy", s)
		}
		if q := e.pool.Views()[0].Quota; q == nil || q.Windows[0].Used != 0.42 {
			t.Fatalf("quota after EOF = %+v, want preserved 0.42", q)
		}

		// context.DeadlineExceeded is not retried.
		e.clock.Add(10 * time.Minute)
		polls = 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			return nil, fmt.Errorf("codex usage: %w", context.DeadlineExceeded)
		}
		e.pool.PollQuotas(ctx)
		if polls != 1 {
			t.Fatalf("DeadlineExceeded polls = %d, want 1", polls)
		}

		// Canceled context suppresses transport retry immediately.
		e.clock.Add(10 * time.Minute)
		e.pool.retryDelay = time.Second
		cctx, cancel := context.WithCancel(ctx)
		polls = 0
		e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) {
			polls++
			cancel()
			return nil, timeoutNetErr{"net/http: TLS handshake timeout"}
		}
		e.pool.PollQuotas(cctx)
		if polls != 1 {
			t.Fatalf("canceled transport retry polls = %d, want 1", polls)
		}
	})
}
