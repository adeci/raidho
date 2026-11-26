package pool

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

const (
	refreshAhead        = 5 * time.Minute
	refreshTimeout      = 30 * time.Second
	refreshRetryBackoff = time.Minute
	saveTimeout         = 10 * time.Second
)

// Account refreshes credentials that expire within refreshAhead first.
func (p *Pool) Account(ctx context.Context, k Key) (upstream.Account, error) {
	return p.credentials(ctx, k, "", false)
}

// ForceRefresh refreshes unless another request already replaced the
// rejected access token.
func (p *Pool) ForceRefresh(ctx context.Context, k Key, rejected string) (upstream.Account, error) {
	return p.credentials(ctx, k, rejected, false)
}

func statusUsable(status string, allowDisabled bool) bool {
	return status == store.StatusActive || (allowDisabled && status == store.StatusDisabled)
}

func statusError(k Key, status string) error {
	if status == store.StatusAuthError {
		return fmt.Errorf("%s account %d is %s: %w", k.Upstream, k.Account, status, ErrAccountAuthError)
	}
	return fmt.Errorf("%s account %d is %s", k.Upstream, k.Account, status)
}

// One refresh runs per account at a time. Requests queued behind it take its
// result instead of repeating it.
func (p *Pool) credentials(ctx context.Context, k Key, rejected string, allowDisabled bool) (upstream.Account, error) {
	p.mu.Lock()
	m := p.members[k]
	if m == nil {
		p.mu.Unlock()
		return upstream.Account{}, errUnknown(k)
	}
	if !statusUsable(m.status, allowDisabled) {
		status := m.status
		p.mu.Unlock()
		return upstream.Account{}, statusError(k, status)
	}
	acct := m.account()
	kind, ok := m.up.(upstream.OAuth)
	now := p.now()
	if !ok || !m.unsaved && !p.due(acct, rejected, now) {
		p.mu.Unlock()
		return acct, nil
	}
	if !m.unsaved && now.Before(m.refreshBackoff) {
		if rejected == "" && acct.ExpiresAt.After(now) {
			p.mu.Unlock()
			return acct, nil
		}
		if m.refreshErr != nil {
			if m.refreshBackoff.After(m.avoid) {
				m.avoid = m.refreshBackoff
			}
			err := m.refreshErr
			p.mu.Unlock()
			return upstream.Account{}, err
		}
	}
	attempts := m.attempts
	hook := p.onRefreshQueue
	p.mu.Unlock()

	if hook != nil {
		hook()
	}
	m.refresh.Lock()
	defer m.refresh.Unlock()
	if err := p.commit(ctx, m); err != nil {
		return upstream.Account{}, err
	}
	p.mu.Lock()
	now = p.now()
	acct, status, lastErr := m.account(), m.status, m.refreshErr
	current, finished, backoff := p.members[k] == m, m.attempts != attempts, m.refreshBackoff
	if current && statusUsable(status, allowDisabled) && now.Before(backoff) && lastErr != nil && !(rejected == "" && acct.ExpiresAt.After(now)) {
		if backoff.After(m.avoid) {
			m.avoid = backoff
		}
	}
	p.mu.Unlock()
	switch {
	case !current:
		return upstream.Account{}, errUnknown(k)
	case finished && lastErr != nil:
		if _, oauthErr := errors.AsType[*upstream.OAuthError](lastErr); !oauthErr && statusUsable(status, allowDisabled) && rejected == "" && acct.ExpiresAt.After(now) {
			return acct, nil
		}
		return upstream.Account{}, lastErr // repeating it would resend the same refresh token
	case !statusUsable(status, allowDisabled):
		return upstream.Account{}, statusError(k, status)
	case !p.due(acct, rejected, now):
		return acct, nil
	case now.Before(backoff):
		if rejected == "" && acct.ExpiresAt.After(now) {
			return acct, nil
		}
		if lastErr != nil {
			return upstream.Account{}, lastErr
		}
	}

	// A client going away must not abort a refresh: the issuer may already
	// have rotated the refresh token, and the new one must reach the disk.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	creds, err := kind.Refresh(refreshCtx, acct.Credentials)
	cancel()
	if err != nil {
		err = fmt.Errorf("refresh %s account %d: %w", k.Upstream, k.Account, err)
	} else if creds.RefreshToken == "" {
		creds.RefreshToken = acct.RefreshToken
	}
	now = p.now()
	oe, isOAuthErr := errors.AsType[*upstream.OAuthError](err)
	p.mu.Lock()
	m.attempts++
	m.refreshErr = err
	if err == nil {
		m.creds, m.unsaved, m.refreshBackoff = creds, true, time.Time{}
	} else if !isOAuthErr {
		until := now.Add(refreshRetryBackoff)
		m.refreshBackoff = until
		if !acct.ExpiresAt.After(now) && until.After(m.avoid) {
			m.avoid = until
		}
	}
	p.mu.Unlock()
	if err != nil {
		if isOAuthErr {
			p.metrics.Inc(metrics.RefreshFailures, "upstream", k.Upstream, "error", usage.SanitizeCode(oe.Code))
			p.MarkAuthError(k)
		} else {
			p.metrics.Inc(metrics.RefreshFailures, "upstream", k.Upstream, "error", "transient")
			if rejected == "" && acct.ExpiresAt.After(now) {
				return acct, nil
			}
		}
		return upstream.Account{}, err
	}
	if err := p.commit(ctx, m); err != nil {
		return upstream.Account{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return m.account(), nil
}

// Rotated credentials are not handed out until commit has saved them.
// m.refresh must be held.
func (p *Pool) commit(ctx context.Context, m *member) error {
	p.mu.Lock()
	creds, unsaved := m.creds, m.unsaved
	p.mu.Unlock()
	if !unsaved {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	if err := p.store.SaveCredentials(ctx, m.key.Account, creds); err != nil {
		p.log.Error("rotated credentials not committed", "upstream", m.key.Upstream, "account", m.key.Account, "err", err)
		return fmt.Errorf("commit rotated credentials of %s account %d: %w", m.key.Upstream, m.key.Account, err)
	}
	p.mu.Lock()
	m.unsaved = false
	p.mu.Unlock()
	return nil
}

func (p *Pool) due(acct upstream.Account, rejected string, now time.Time) bool {
	if rejected != "" && acct.AccessToken == rejected {
		return true
	}
	return acct.ExpiresAt.Sub(now) <= refreshAhead
}
