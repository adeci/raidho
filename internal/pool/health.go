package pool

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
)

const (
	pollEvery      = 5 * time.Minute
	resetRetryMin  = 2 * time.Minute
	coolSettle     = 10 * time.Minute
	pollTimeout    = time.Minute
	pollPace       = 250 * time.Millisecond
	pollRetryDelay = 500 * time.Millisecond
	// Cooling changes are written at once; quota snapshots seen on traffic
	// at most this often.
	quotaSaveEvery = time.Minute

	// Per-account manual refresh cooldowns to stay within per-IP usage limits.
	ManualRefreshAllCooldown = 30 * time.Second
	ManualRefreshOneCooldown = 15 * time.Second
)

type coolReason uint8

const (
	coolNone coolReason = iota
	coolQuotaWindow
	coolRetryAfter
)

// Responses and quota polls only move an account between healthy and
// cooling. They never touch disabled, auth_error or removed accounts and
// never shorten a cooldown, except that a poll showing headroom after the
// settle delay ends a quota-window cooldown (never a Retry-After floor).

func (p *Pool) Cool(k Key, until time.Time) {
	p.CoolAccount(k, until, time.Time{})
}

func (p *Pool) CoolRetryAfter(k Key, until time.Time) {
	p.CoolAccount(k, until, until)
}

// CoolAccount cools k until until, recording any Retry-After deadline as a
// floor that quota polls must never shorten or clear.
func (p *Pool) CoolAccount(k Key, until, retryAfter time.Time) {
	p.mu.Lock()
	now := p.now()
	m := p.members[k]
	changed := false
	if m != nil && m.status == store.StatusActive {
		if !retryAfter.IsZero() && retryAfter.After(m.retryAfter) {
			m.retryAfter = retryAfter
		}
		reason := coolQuotaWindow
		if !retryAfter.IsZero() && !until.After(retryAfter) {
			reason = coolRetryAfter
		}
		if until.After(m.until) {
			m.until = until
			m.cooledAt = now
			m.coolReason = reason
			m.coolKnownReset = false
			changed = true
		} else if reason == coolRetryAfter && until.Equal(m.until) && until.After(now) {
			m.coolReason = coolRetryAfter
		}
	}
	p.mu.Unlock()
	if changed {
		p.save(k)
	}
}

func (p *Pool) CoolModel(k Key, model string, until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.members[k]
	if m == nil || m.status != store.StatusActive {
		return
	}
	if until.After(m.models[model]) {
		m.models[model] = until
	}
}

// Avoid unbinds the session and makes the account a last resort until
// until, so the client's own retry after a capacity error lands elsewhere.
func (p *Pool) Avoid(k Key, session string, until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.members[k]
	if m == nil {
		return
	}
	if until.After(m.avoid) {
		m.avoid = until
	}
	if session != "" {
		sk := sessionKey{session: session, upstream: k.Upstream}
		if b, ok := p.sessions[sk]; ok && b.key == k {
			delete(p.sessions, sk)
		}
	}
}

// MarkAuthError keeps the account out of rotation until Enable or Relogin.
func (p *Pool) MarkAuthError(k Key) {
	p.mu.Lock()
	m := p.members[k]
	changed := m != nil && m.status == store.StatusActive
	if changed {
		m.status = store.StatusAuthError
	}
	p.mu.Unlock()
	if changed {
		p.save(k)
	}
}

// Enable keeps any cooling deadline. Works for both OAuth and static members.
func (p *Pool) Enable(k Key) error { return p.setStatus(k, store.StatusActive) }

func (p *Pool) Disable(k Key) error { return p.setStatus(k, store.StatusDisabled) }

func (p *Pool) setStatus(k Key, status string) error {
	if k.Account == 0 {
		p.mu.Lock()
		defer p.mu.Unlock()
		m := p.members[k]
		if m == nil {
			return errUnknown(k)
		}
		m.status = status
		return nil
	}
	p.saving.Lock()
	defer p.saving.Unlock()
	p.mu.Lock()
	m := p.members[k]
	var st store.AccountState
	if m != nil {
		st = m.accountState()
		st.Status = status
	}
	p.mu.Unlock()
	if m == nil {
		return errUnknown(k)
	}
	if err := p.store.SaveAccountState(context.Background(), k.Account, st); err != nil {
		p.log.Error("save account state", "account", k.Account, "err", err)
		return err
	}
	p.mu.Lock()
	if p.members[k] == m {
		m.status = status
	}
	p.mu.Unlock()
	return nil
}

// save writes the state as it is when the write starts. Writes run one at a
// time and outside p.mu, so the last one carries the latest change and
// routing never waits for the disk.
func (p *Pool) save(k Key) error {
	if k.Account == 0 {
		return nil
	}
	p.saving.Lock()
	defer p.saving.Unlock()
	p.mu.Lock()
	m := p.members[k]
	var st store.AccountState
	if m != nil {
		st = m.accountState()
	}
	p.mu.Unlock()
	if m == nil {
		return nil // removed: its row was retired with it
	}
	err := p.store.SaveAccountState(context.Background(), k.Account, st)
	if err != nil {
		p.log.Error("save account state", "account", k.Account, "err", err)
	}
	return err
}

// ObserveQuota takes a snapshot from a response, or from the usage endpoint
// when poll is set. Full polls replace m.quota and stamp PolledAt; passive
// response headers merge into a deep copy of m.quota so poll-only windows,
// Plan and PolledAt survive live traffic. Snapshots from responses are saved
// off the request path.
func (p *Pool) ObserveQuota(k Key, q *upstream.Quota, poll bool) {
	if q == nil {
		return
	}
	p.mu.Lock()
	m := p.members[k]
	if m == nil {
		p.mu.Unlock()
		return
	}
	now := p.now()
	obs := q.ObservedAt
	if obs.IsZero() {
		obs = now
	}
	if m.quota != nil {
		if poll {
			if !m.quota.PolledAt.IsZero() && obs.Before(m.quota.PolledAt) {
				p.mu.Unlock()
				return
			}
		} else if obs.Before(m.quota.ObservedAt) {
			p.mu.Unlock()
			return
		}
	}
	var next *upstream.Quota
	isClaude := k.Upstream == string(upstream.KindClaude)
	if poll {
		next = cloneQuota(q)
		next.ObservedAt = obs
		next.PolledAt = now
		if isClaude {
			normalizeClaudeQuota(next)
		} else {
			sortQuotaWindows(next.Windows)
		}
		m.polled = now
		m.nextPoll = p.nextPollTime(now)
	} else {
		next = mergePassiveQuota(m.quota, q, obs, isClaude)
	}
	m.quota = next
	if next.Plan != "" {
		m.plan = next.Plan
	}
	changed := false
	if m.status == store.StatusActive {
		if until := next.ExhaustedUntil(now); until.After(m.until) {
			m.until, m.cooledAt, m.coolReason, m.coolKnownReset, changed = until, now, coolQuotaWindow, true, true
		} else if poll && m.until.After(now) && next.Headroom() &&
			m.coolReason != coolRetryAfter && (m.cooledAt.IsZero() || now.Sub(m.cooledAt) >= coolSettle) {
			if m.retryAfter.After(now) {
				if m.until.After(m.retryAfter) {
					m.until, m.coolReason, m.coolKnownReset, changed = m.retryAfter, coolRetryAfter, false, true
				}
			} else {
				m.until, m.cooledAt, m.coolReason, m.coolKnownReset, changed = time.Time{}, time.Time{}, coolNone, false, true
			}
		}
	}
	due := poll || changed || now.Sub(m.quotaSaved) >= quotaSaveEvery
	if due {
		m.quotaSaved = now
	}
	p.mu.Unlock()
	switch {
	case !due || k.Account == 0:
	case poll:
		p.save(k)
	default:
		p.writes.Go(func() { p.save(k) })
	}
}

func cloneQuota(q *upstream.Quota) *upstream.Quota {
	if q == nil {
		return nil
	}
	cp := *q
	if q.Windows != nil {
		cp.Windows = slices.Clone(q.Windows)
	} else {
		cp.Windows = []upstream.Window{}
	}
	if len(q.Notes) > 0 {
		cp.Notes = maps.Clone(q.Notes)
	} else {
		cp.Notes = nil
	}
	return &cp
}

func mergePassiveQuota(prev, incoming *upstream.Quota, obs time.Time, isClaude bool) *upstream.Quota {
	if prev == nil {
		next := cloneQuota(incoming)
		next.ObservedAt = obs
		next.PolledAt = time.Time{}
		if isClaude {
			normalizeClaudeQuota(next)
		} else {
			sortQuotaWindows(next.Windows)
		}
		return next
	}
	next := cloneQuota(prev)
	if isClaude {
		normalizeClaudeQuota(next)
	}
	next.ObservedAt = obs
	if incoming.Plan != "" {
		next.Plan = incoming.Plan
	}
	if len(incoming.Notes) > 0 {
		next.Notes = maps.Clone(incoming.Notes)
	}
	byName := make(map[string]int, len(next.Windows))
	for i, w := range next.Windows {
		byName[w.Name] = i
	}
	for _, w := range incoming.Windows {
		if isClaude {
			w.Name = canonicalClaudeWindow(w.Name)
			if w.Name == "5h" || w.Name == "7d" {
				w.Shared = true
			}
		}
		if idx, ok := byName[w.Name]; ok {
			next.Windows[idx] = w
		} else {
			byName[w.Name] = len(next.Windows)
			next.Windows = append(next.Windows, w)
		}
	}
	sortQuotaWindows(next.Windows)
	return next
}

func canonicalClaudeWindow(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	switch name {
	case "five_hour":
		return "5h"
	case "seven_day":
		return "7d"
	}
	if rest, ok := strings.CutPrefix(name, "seven_day_"); ok && rest != "" {
		name = "7d_" + rest
	} else if rest, ok := strings.CutPrefix(name, "five_hour_"); ok && rest != "" {
		name = "5h_" + rest
	}
	if name == "7d_oi" {
		return "7d_fable"
	}
	return name
}

func normalizeClaudeQuota(q *upstream.Quota) {
	if q == nil || len(q.Windows) == 0 {
		return
	}
	out := make([]upstream.Window, 0, len(q.Windows))
	byName := make(map[string]int, len(q.Windows))
	for _, w := range q.Windows {
		w.Name = canonicalClaudeWindow(w.Name)
		if w.Name == "5h" || w.Name == "7d" {
			w.Shared = true
		}
		if idx, ok := byName[w.Name]; ok {
			out[idx] = w
		} else {
			byName[w.Name] = len(out)
			out = append(out, w)
		}
	}
	sortQuotaWindows(out)
	q.Windows = out
}

func sortQuotaWindows(ws []upstream.Window) {
	slices.SortFunc(ws, func(a, b upstream.Window) int {
		if a.Shared != b.Shared {
			if a.Shared {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
}

func jitterDuration(base time.Duration) time.Duration {
	// ±25% around base.
	span := base / 4
	offset := time.Duration(rand.Int64N(int64(2*span)+1)) - span
	return base + offset
}

func (p *Pool) nextPollTime(from time.Time) time.Time {
	fn := p.jitter
	if fn == nil {
		fn = jitterDuration
	}
	return from.Add(fn(pollEvery))
}

func (p *Pool) lockQuota(ctx context.Context) error {
	select {
	case p.quotaGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Pool) unlockQuota() {
	<-p.quotaGate
}

func (p *Pool) sleepPace(ctx context.Context) error {
	return sleepDelay(ctx, p.paceDelay)
}

func sleepDelay(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isQuotaTransportError(err error) bool {
	if err == nil {
		return false
	}
	if _, isHTTP := errors.AsType[*upstream.HTTPStatusError](err); isHTTP {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

// PollQuotas polls due OAuth accounts (periodic jitter, missing/reset quota,
// or cooling without a Retry-After floor), pacing same-upstream calls to
// respect per-IP usage rate limits.
func (p *Pool) PollQuotas(ctx context.Context) {
	if err := p.lockQuota(ctx); err != nil {
		return
	}
	defer p.unlockQuota()

	now := p.now()
	var due []Key
	p.mu.Lock()
	for _, k := range p.sortedKeys() {
		m := p.members[k]
		if _, ok := m.up.(upstream.OAuth); !ok {
			continue
		}
		switch m.state(now) {
		case Cooling:
			if m.coolReason == coolRetryAfter {
				continue
			}
			if m.coolKnownReset && !m.cooledAt.IsZero() && now.Sub(m.cooledAt) < coolSettle {
				continue
			}
			if !m.polled.IsZero() && now.Before(m.effectiveNextPoll()) {
				continue
			}
		case Healthy:
			if !m.pollDue(now) {
				continue
			}
		default:
			continue
		}
		due = append(due, k)
	}
	p.mu.Unlock()

	for i, k := range due {
		if ctx.Err() != nil {
			return
		}
		if i > 0 && due[i-1].Upstream == k.Upstream {
			if err := p.sleepPace(ctx); err != nil {
				return
			}
		}
		if err := p.refreshQuotaLocked(ctx, k, false); err != nil {
			p.log.Warn("quota poll failed", "upstream", k.Upstream, "account", k.Account, "err", err)
		}
	}
}

// RefreshQuota polls k immediately. Allows disabled accounts; rejects auth_error.
func (p *Pool) RefreshQuota(ctx context.Context, k Key) error {
	if err := p.lockQuota(ctx); err != nil {
		return err
	}
	defer p.unlockQuota()
	return p.refreshQuotaLocked(ctx, k, true)
}

// RefreshQuotaWithCooldown polls k unless polled within cooldown, returning
// the remaining wait when skipped. Allows disabled accounts; rejects auth_error.
func (p *Pool) RefreshQuotaWithCooldown(ctx context.Context, k Key, cooldown time.Duration) (refreshed bool, wait time.Duration, err error) {
	if err := p.lockQuota(ctx); err != nil {
		return false, 0, err
	}
	defer p.unlockQuota()

	now := p.now()
	p.mu.Lock()
	m := p.members[k]
	if m == nil {
		p.mu.Unlock()
		return false, 0, errUnknown(k)
	}
	_, isOAuth := m.up.(upstream.OAuth)
	status := m.status
	polled := m.polled
	p.mu.Unlock()

	if !isOAuth {
		return false, 0, fmt.Errorf("%s has no usage endpoint", k.Upstream)
	}
	if !statusUsable(status, true) {
		return false, 0, statusError(k, status)
	}
	if cooldown > 0 && !polled.IsZero() {
		elapsed := max(0, now.Sub(polled))
		if elapsed < cooldown {
			return false, cooldown - elapsed, nil
		}
	}
	if err := p.refreshQuotaLocked(ctx, k, true); err != nil {
		return false, 0, err
	}
	return true, 0, nil
}

type RefreshAllResult struct {
	Refreshed   []string
	Skipped     []string
	Errors      map[string]string
	RetryAfterS int
}

// RefreshAllQuotas polls enabled OAuth accounts outside cooldown, pacing same-upstream calls.
func (p *Pool) RefreshAllQuotas(ctx context.Context, cooldown time.Duration) (RefreshAllResult, error) {
	res := RefreshAllResult{
		Refreshed: []string{},
		Skipped:   []string{},
	}
	if err := p.lockQuota(ctx); err != nil {
		return res, err
	}
	defer p.unlockQuota()

	p.mu.Lock()
	var keys []Key
	for _, k := range p.sortedKeys() {
		m := p.members[k]
		if _, ok := m.up.(upstream.OAuth); !ok || m.status != store.StatusActive {
			continue
		}
		keys = append(keys, k)
	}
	p.mu.Unlock()

	var maxWait time.Duration
	var lastFetchedUpstream string
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		now := p.now()
		p.mu.Lock()
		m := p.members[k]
		if m == nil || m.status != store.StatusActive {
			p.mu.Unlock()
			continue
		}
		alias := m.alias
		polled := m.polled
		p.mu.Unlock()

		if cooldown > 0 && !polled.IsZero() {
			elapsed := max(0, now.Sub(polled))
			if elapsed < cooldown {
				res.Skipped = append(res.Skipped, alias)
				if rem := cooldown - elapsed; rem > maxWait {
					maxWait = rem
				}
				continue
			}
		}
		if lastFetchedUpstream == k.Upstream {
			if err := p.sleepPace(ctx); err != nil {
				return res, err
			}
		}
		lastFetchedUpstream = k.Upstream
		if err := p.refreshQuotaLocked(ctx, k, false); err != nil {
			if res.Errors == nil {
				res.Errors = map[string]string{}
			}
			res.Errors[alias] = err.Error()
			continue
		}
		res.Refreshed = append(res.Refreshed, alias)
	}
	if maxWait > 0 {
		res.RetryAfterS = int((maxWait + time.Second - 1) / time.Second)
	}
	return res, nil
}

// refreshQuotaLocked stamps m.polled and m.nextPoll before calling FetchQuota
// so errors and 429s never trigger immediate retries and preserve last-good
// m.quota. Caller must hold p.quotaGate.
func (p *Pool) refreshQuotaLocked(ctx context.Context, k Key, allowDisabled bool) error {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	now := p.now()
	p.mu.Lock()
	m := p.members[k]
	var status, tokenBefore string
	var isOAuth bool
	if m != nil {
		status = m.status
		tokenBefore = m.creds.AccessToken
		_, isOAuth = m.up.(upstream.OAuth)
		if isOAuth && statusUsable(status, allowDisabled) {
			m.polled = now
			m.nextPoll = p.nextPollTime(now)
		}
	}
	p.mu.Unlock()
	if m == nil {
		return errUnknown(k)
	}
	if !isOAuth {
		return fmt.Errorf("%s has no usage endpoint", k.Upstream)
	}
	if !statusUsable(status, allowDisabled) {
		return statusError(k, status)
	}
	kind := m.up.(upstream.OAuth)
	fetchOnce := func(a upstream.Account) (*upstream.Quota, error) {
		q, err := kind.FetchQuota(ctx, &a)
		if err != nil && ctx.Err() == nil && isQuotaTransportError(err) {
			if sleepDelay(ctx, p.retryDelay) == nil {
				q, err = kind.FetchQuota(ctx, &a)
			}
		}
		return q, err
	}

	acct, err := p.credentials(ctx, k, "", allowDisabled)
	if err != nil {
		return err
	}
	q, err := fetchOnce(acct)
	// On HTTP 401 (never 403) with a token that was not already refreshed on
	// entry, force one OAuth refresh. If the token endpoint returns a final
	// OAuthError, credentials() marks active accounts auth_error; if refresh
	// succeeds but the usage endpoint still 401s, leave account health alone so
	// an auxiliary usage outage cannot take down inference.
	if se, isHTTP := errors.AsType[*upstream.HTTPStatusError](err); isHTTP && se.Status == http.StatusUnauthorized && acct.AccessToken != "" && acct.AccessToken == tokenBefore && ctx.Err() == nil {
		refreshed, rerr := p.credentials(ctx, k, acct.AccessToken, allowDisabled)
		if rerr != nil {
			return fmt.Errorf("fetch quota of %s account %d: %w", k.Upstream, k.Account, rerr)
		}
		q, err = fetchOnce(refreshed)
	}
	if err != nil {
		return fmt.Errorf("fetch quota of %s account %d: %w", k.Upstream, k.Account, err)
	}
	p.ObserveQuota(k, q, true)
	return nil
}
