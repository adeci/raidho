package pool

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
)

type Key struct {
	Upstream string `json:"upstream"`
	Account  int64  `json:"account_id"` // 0 for a static upstream
}

type State string

const (
	Healthy   State = "healthy"
	Cooling   State = "cooling"
	AuthError State = "auth_error"
	Disabled  State = "disabled"
)

var (
	ErrUnknownAccount   = errors.New("no such account")
	ErrAccountAuthError = errors.New("account requires re-login")
)

func errUnknown(k Key) error {
	return fmt.Errorf("%s account %d: %w", k.Upstream, k.Account, ErrUnknownAccount)
}

type member struct {
	key   Key
	up    upstream.Upstream
	alias string
	label string
	plan  string
	// Cooling is tracked by until, separately from status, and outlives
	// disabled and auth_error.
	status         string
	until          time.Time
	cooledAt       time.Time
	coolReason     coolReason
	coolKnownReset bool
	retryAfter     time.Time            // hard floor from Retry-After; never shortened by polls
	avoid          time.Time            // after a capacity error before output or transient refresh failure
	models         map[string]time.Time // per-model cooldowns
	inflight       int
	used           time.Time // the last attempt's start
	quota          *upstream.Quota
	polled         time.Time
	nextPoll       time.Time
	created        time.Time
	quotaSaved     time.Time

	// refresh serializes credential refreshes. attempts and refreshErr keep
	// the last result for the requests queued behind it.
	refresh        sync.Mutex
	creds          upstream.Credentials
	unsaved        bool
	attempts       int
	refreshErr     error
	refreshBackoff time.Time
}

func (m *member) accountState() store.AccountState {
	st := store.AccountState{Status: m.status, CoolingUntil: m.until, Plan: m.plan}
	if m.quota != nil {
		st.Quota, _ = json.Marshal(m.quota)
	}
	return st
}

// headroom returns the minimum remaining fraction [0, 1] across active shared
// windows, or 1 when no shared window is known yet.
func (m *member) headroom(now time.Time) float64 {
	q := m.quota
	if q == nil {
		return 1
	}
	minRoom := 1.0
	for _, w := range q.Windows {
		if !w.Shared || math.IsNaN(w.Used) {
			continue
		}
		used := w.Used
		if !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) {
			used = 0
		} else if w.Status == "rejected" {
			used = 1
		}
		room := max(0.0, 1.0-used)
		if room < minRoom {
			minRoom = room
		}
	}
	return minRoom
}

func (m *member) state(now time.Time) State {
	switch m.status {
	case store.StatusDisabled:
		return Disabled
	case store.StatusAuthError:
		return AuthError
	}
	if m.until.After(now) {
		return Cooling
	}
	return Healthy
}

func (m *member) effectiveNextPoll() time.Time {
	if !m.nextPoll.IsZero() {
		return m.nextPoll
	}
	if m.polled.IsZero() {
		return time.Time{}
	}
	return m.polled.Add(pollEvery)
}

func (m *member) windowResetPassed(now time.Time) bool {
	q := m.quota
	if q == nil {
		return false
	}
	ref := q.PolledAt
	if ref.IsZero() {
		ref = q.ObservedAt
	}
	for _, w := range q.Windows {
		if !w.ResetsAt.IsZero() && w.ResetsAt.After(ref) && !w.ResetsAt.After(now) {
			return true
		}
	}
	return false
}

// pollDue reports whether a healthy OAuth account is due for a usage-endpoint
// poll: never polled yet, its jittered periodic deadline arrived, or its quota
// is missing or had a window reset pass since ObservedAt (with a retry guard
// since the last poll attempt).
func (m *member) pollDue(now time.Time) bool {
	if m.polled.IsZero() {
		return true
	}
	if !now.Before(m.effectiveNextPoll()) {
		return true
	}
	if now.Sub(m.polled) < resetRetryMin {
		return false
	}
	return m.quota == nil || m.windowResetPassed(now)
}

func (m *member) account() upstream.Account {
	return upstream.Account{ID: m.key.Account, Alias: m.alias, Credentials: m.creds}
}

type binding struct {
	key Key
	at  time.Time
}

type sessionKey struct {
	session  string
	upstream string
}

type affinity struct {
	client   int64
	upstream string
}

type Pool struct {
	store   *store.Store
	metrics *metrics.Registry
	log     *slog.Logger
	now     func() time.Time

	// Lock order: quotaGate, then member.refresh, then saving, then mu.
	quotaGate chan struct{}
	mu        sync.Mutex
	ups       map[string]upstream.Upstream
	members   map[Key]*member
	sessions  map[sessionKey]binding
	affinity  map[affinity]binding

	saving sync.Mutex
	writes sync.WaitGroup

	// Test hooks.
	// onRefreshQueue, when set in tests, is called just before waiting on
	// member.refresh after capturing member.attempts.
	onRefreshQueue func()
	jitter         func(time.Duration) time.Duration
	paceDelay      time.Duration
}

// Wait waits for background state writes.
func (p *Pool) Wait() { p.writes.Wait() }

// New loads the OAuth accounts of the given kinds. Static upstreams are added
// with PutStatic.
func New(ctx context.Context, st *store.Store, m *metrics.Registry, log *slog.Logger, now func() time.Time, kinds ...upstream.OAuth) (*Pool, error) {
	p := &Pool{
		store: st, metrics: m, log: log, now: now,
		quotaGate: make(chan struct{}, 1),
		ups:       map[string]upstream.Upstream{},
		members:   map[Key]*member{},
		sessions:  map[sessionKey]binding{},
		affinity:  map[affinity]binding{},
		paceDelay: pollPace,
	}
	for _, k := range kinds {
		p.ups[k.Name()] = k
	}
	accounts, err := st.Accounts(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range accounts {
		up, ok := p.ups[a.Kind]
		if !ok {
			log.Warn("account of an unregistered kind left out of the pool", "account", a.ID, "kind", a.Kind)
			continue
		}
		m := &member{
			key: Key{Upstream: a.Kind, Account: a.ID}, up: up,
			alias: a.Alias, label: a.Label, plan: a.Plan, status: a.Status, until: a.CoolingUntil,
			models: map[string]time.Time{}, creds: a.Credentials, created: a.CreatedAt,
		}
		if !a.CoolingUntil.IsZero() {
			m.coolReason = coolQuotaWindow
		}
		if a.Quota != nil {
			var q upstream.Quota
			if json.Unmarshal(a.Quota, &q) == nil {
				if a.Kind == string(upstream.KindClaude) {
					normalizeClaudeQuota(&q)
				}
				m.quota = &q
				if !q.PolledAt.IsZero() {
					m.polled = q.PolledAt
					m.nextPoll = p.nextPollTime(q.PolledAt)
				}
			}
		}
		p.members[m.key] = m
	}
	return p, nil
}

// PutStatic adds a static upstream or replaces one whose settings changed.
// A replaced upstream starts healthy.
func (p *Pool) PutStatic(u upstream.Upstream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := Key{Upstream: u.Name()}
	m := &member{key: k, up: u, alias: u.Name(), status: store.StatusActive, models: map[string]time.Time{}, created: p.now()}
	if old := p.members[k]; old != nil {
		m.inflight, m.created = old.inflight, old.created
	}
	p.ups[k.Upstream] = u
	p.members[k] = m
}

func (p *Pool) RemoveStatic(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if u, ok := p.ups[name]; ok && u.Kind() == upstream.KindStatic {
		delete(p.ups, name)
		p.drop(Key{Upstream: name})
	}
}

// drop must be called with p.mu held.
func (p *Pool) drop(k Key) {
	delete(p.members, k)
	for s, b := range p.sessions {
		if b.key == k {
			delete(p.sessions, s)
		}
	}
	for a, b := range p.affinity {
		if b.key == k {
			delete(p.affinity, a)
		}
	}
}

func (p *Pool) Upstream(name string) (upstream.Upstream, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	u, ok := p.ups[name]
	return u, ok
}

func (p *Pool) Upstreams() []upstream.Upstream {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]upstream.Upstream, 0, len(p.ups))
	for _, u := range p.ups {
		out = append(out, u)
	}
	slices.SortFunc(out, func(a, b upstream.Upstream) int { return cmp.Compare(a.Name(), b.Name()) })
	return out
}

func (p *Pool) OAuth(name string) (upstream.OAuth, bool) {
	u, ok := p.Upstream(name)
	if !ok {
		return nil, false
	}
	o, ok := u.(upstream.OAuth)
	return o, ok
}

// Members skips disabled and auth_error members but keeps cooling ones.
func (p *Pool) Members(name string) []Key {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Key
	for _, k := range p.sortedKeys() {
		if m := p.members[k]; k.Upstream == name && m.status == store.StatusActive {
			out = append(out, k)
		}
	}
	return out
}

// sortedKeys gives a stable order so ties break the same way every time.
// p.mu must be held.
func (p *Pool) sortedKeys() []Key {
	keys := make([]Key, 0, len(p.members))
	for k := range p.members {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b Key) int {
		return cmp.Or(cmp.Compare(a.Upstream, b.Upstream), cmp.Compare(a.Account, b.Account))
	})
	return keys
}

func (p *Pool) AddAccount(ctx context.Context, kind, alias string, e *upstream.Enrollment) (Key, error) {
	up, ok := p.OAuth(kind)
	if !ok {
		return Key{}, fmt.Errorf("kind %q: no such OAuth kind is registered", kind)
	}
	now := p.now()
	id, err := p.store.InsertAccount(ctx, store.Account{
		Kind: kind, Alias: alias, Label: e.Label, Plan: e.Plan, Credentials: e.Credentials,
	}, now)
	if err != nil {
		return Key{}, err
	}
	k := Key{Upstream: kind, Account: id}
	p.mu.Lock()
	p.members[k] = &member{
		key: k, up: up, alias: alias, label: e.Label, plan: e.Plan, status: store.StatusActive,
		models: map[string]time.Time{}, creds: e.Credentials, created: now,
	}
	p.mu.Unlock()
	return k, nil
}

// Relogin clears auth_error but keeps disabled and any cooling deadline.
func (p *Pool) Relogin(ctx context.Context, id int64, e *upstream.Enrollment) error {
	m, err := p.account(id)
	if err != nil {
		return err
	}
	m.refresh.Lock()
	defer m.refresh.Unlock()
	p.saving.Lock()
	defer p.saving.Unlock()
	if err := p.store.SaveLogin(ctx, id, e.Credentials, e.Label, e.Plan); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	m.creds, m.unsaved, m.refreshErr = e.Credentials, false, nil
	m.refreshBackoff, m.avoid = time.Time{}, time.Time{}
	if e.Label != "" {
		m.label = e.Label
	}
	if e.Plan != "" {
		m.plan = e.Plan
	}
	if m.status == store.StatusAuthError {
		m.status = store.StatusActive
	}
	return nil
}

func (p *Pool) SetAlias(ctx context.Context, id int64, alias string) error {
	m, err := p.account(id)
	if err != nil {
		return err
	}
	if err := p.store.SetAccountAlias(ctx, id, alias); err != nil {
		return err
	}
	p.mu.Lock()
	m.alias = alias
	p.mu.Unlock()
	return nil
}

// Late responses for a removed account change nothing.
func (p *Pool) Remove(ctx context.Context, id int64) error {
	m, err := p.account(id)
	if err != nil {
		return err
	}
	if err := p.store.DeleteAccount(ctx, id, p.now()); err != nil {
		return err
	}
	p.mu.Lock()
	p.drop(m.key)
	p.mu.Unlock()
	return nil
}

func (p *Pool) account(id int64) (*member, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, m := range p.members {
		if k.Account == id && id != 0 {
			return m, nil
		}
	}
	return nil, fmt.Errorf("account %d: %w", id, ErrUnknownAccount)
}

func (p *Pool) AccountKey(id int64) (Key, error) {
	m, err := p.account(id)
	if err != nil {
		return Key{}, err
	}
	return m.key, nil
}
