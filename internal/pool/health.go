package pool

import (
	"context"
	"fmt"
	"time"

	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
)

const (
	pollEvery   = 10 * time.Minute
	coolSettle  = 10 * time.Minute
	pollTimeout = time.Minute
	// Cooling changes are written at once; quota snapshots seen on traffic
	// at most this often.
	quotaSaveEvery = time.Minute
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
// when poll is set. Snapshots from responses are saved off the request path.
func (p *Pool) ObserveQuota(k Key, q *upstream.Quota, poll bool) {
	if q == nil {
		return
	}
	p.mu.Lock()
	m := p.members[k]
	if m == nil || (m.quota != nil && q.ObservedAt.Before(m.quota.ObservedAt)) {
		p.mu.Unlock()
		return
	}
	now := p.now()
	m.quota = q
	if q.Plan != "" {
		m.plan = q.Plan
	}
	changed := false
	if m.status == store.StatusActive {
		if until := q.ExhaustedUntil(now); until.After(m.until) {
			m.until, m.cooledAt, m.coolReason, m.coolKnownReset, changed = until, now, coolQuotaWindow, true, true
		} else if poll && m.until.After(now) && q.Headroom() &&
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

// PollQuotas asks the usage endpoint, at most every 10 minutes per account,
// for cooling accounts (after a settle delay when the reset time is known, or
// sooner when unknown so FetchQuota can learn the reset time, and never for
// Retry-After cooldowns) and for healthy ones whose reading is stale.
func (p *Pool) PollQuotas(ctx context.Context) {
	now := p.now()
	var due []Key
	p.mu.Lock()
	for _, k := range p.sortedKeys() {
		m := p.members[k]
		if _, ok := m.up.(upstream.OAuth); !ok || now.Sub(m.polled) < pollEvery {
			continue
		}
		s := m.state(now)
		switch {
		case s == Cooling:
			if m.coolReason == coolRetryAfter {
				continue
			}
			if m.coolKnownReset && !m.cooledAt.IsZero() && now.Sub(m.cooledAt) < coolSettle {
				continue
			}
		case s == Healthy && m.stale(now):
		default:
			continue
		}
		m.polled = now
		due = append(due, k)
	}
	p.mu.Unlock()
	for _, k := range due {
		if err := p.RefreshQuota(ctx, k); err != nil {
			p.log.Warn("quota poll failed", "upstream", k.Upstream, "account", k.Account, "err", err)
		}
	}
}

func (p *Pool) RefreshQuota(ctx context.Context, k Key) error {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	p.mu.Lock()
	m := p.members[k]
	if m != nil {
		m.polled = p.now()
	}
	p.mu.Unlock()
	if m == nil {
		return errUnknown(k)
	}
	kind, ok := m.up.(upstream.OAuth)
	if !ok {
		return fmt.Errorf("%s has no usage endpoint", k.Upstream)
	}
	acct, err := p.Account(ctx, k)
	if err != nil {
		return err
	}
	q, err := kind.FetchQuota(ctx, &acct)
	if err != nil {
		return fmt.Errorf("fetch quota of %s account %d: %w", k.Upstream, k.Account, err)
	}
	p.ObserveQuota(k, q, true)
	return nil
}
