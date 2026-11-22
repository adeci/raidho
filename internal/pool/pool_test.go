package pool

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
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
	if p := pick("s1", 9, nil); p.Key != a1 || p.Sticky != Bound {
		t.Fatalf("same session = %+v, want its bound account", p)
	}
	if p := pick("s2", 1, nil); p.Key != a1 || p.Sticky != ByKey {
		t.Fatalf("same key = %+v, want the key's last account", p)
	}
	if p := pick("", 2, nil); p.Key != a2 || p.Sticky != Fresh {
		t.Fatalf("new key = %+v, want a2 (fewest in flight)", p)
	}
	// A tried account is skipped at every step, and the session rebinds.
	if p := pick("s1", 1, map[Key]bool{a1: true}); p.Key != a3 || p.Sticky != Fresh {
		t.Fatalf("a1 tried = %+v, want a3", p)
	}
	if p := pick("s1", 5, nil); p.Key != a3 || p.Sticky != Bound {
		t.Fatalf("after rebinding = %+v, want a3 bound", p)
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

	// The usage endpoint is polled for cooling accounts, at most every
	// 10 minutes, and readmits on headroom.
	polls := 0
	e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) { polls++; return room, nil }
	e.pool.PollQuotas(context.Background())
	if s, _ := e.state(a1); s != Healthy || polls != 1 {
		t.Errorf("after a poll with headroom: %s, %d polls", s, polls)
	}
	e.pool.Cool(a1, t0.Add(time.Hour))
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

// A healthy account is asked for its quota again when a window reset since
// the reading, and when it served requests for ten minutes without a
// response replacing the reading.
func TestPollsStaleQuota(t *testing.T) {
	e := newEnv(t, 1)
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
	use := func() {
		t.Helper()
		p, err := e.pool.Select(fake, "", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.pool.Release(p.Key)
	}
	e.pool.ObserveQuota(a1, &upstream.Quota{ObservedAt: t0, Windows: []upstream.Window{
		{Name: "7d", Used: 0.98, ResetsAt: t0.Add(time.Hour), Shared: true},
	}}, true)
	step(0, 0, "a current reading")
	step(2*time.Hour, 1, "the window reset")
	step(time.Hour, 1, "idle with a current reading")
	use()
	step(0, 2, "used since an old reading")
	step(time.Minute, 2, "a reading a minute old")
	use()
	step(10*time.Minute, 3, "used since a reading ten minutes old")
	step(10*time.Minute, 3, "idle again")
}

func TestAvoidAfterCapacityError(t *testing.T) {
	e := newEnv(t, 2)
	a1, a2 := e.keys[0], e.keys[1]
	p, _ := e.pool.Select(fake, "s1", 1, nil)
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
	<-started
	for range 4 {
		wg.Go(account)
	}
	// Release the refresh only once all four are queued behind it.
	for deadline := time.Now().Add(10 * time.Second); e.waiting(e.keys[0]) < 4; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of 4 requests queued", e.waiting(e.keys[0]))
		}
	}
	close(release)
	wg.Wait()
	if n := e.kind.Refreshes(); n != 1 {
		t.Errorf("%d refreshes, want the queued requests to share the first", n)
	}
}

func (e *env) waiting(k Key) int {
	e.pool.mu.Lock()
	defer e.pool.mu.Unlock()
	return e.pool.members[k].waiting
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
	e.pool.PutStatic(upstreamtest.Static(local)) // an edit starts it over
	if s, _ := e.state(p.Key); s != Healthy {
		t.Errorf("edited static upstream = %s", s)
	}
	e.pool.RemoveStatic("local")
	if _, ok := e.pool.Upstream("local"); ok {
		t.Error("removed static upstream still registered")
	}
}
