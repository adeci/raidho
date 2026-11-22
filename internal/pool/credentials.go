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
	refreshAhead   = 5 * time.Minute
	refreshTimeout = 30 * time.Second
	saveTimeout    = 10 * time.Second
)

// Account refreshes credentials that expire within refreshAhead first.
func (p *Pool) Account(ctx context.Context, k Key) (upstream.Account, error) {
	return p.credentials(ctx, k, "")
}

// ForceRefresh refreshes unless another request already replaced the
// rejected access token.
func (p *Pool) ForceRefresh(ctx context.Context, k Key, rejected string) (upstream.Account, error) {
	return p.credentials(ctx, k, rejected)
}

// One refresh runs per account at a time. Requests queued behind it take its
// result instead of repeating it.
func (p *Pool) credentials(ctx context.Context, k Key, rejected string) (upstream.Account, error) {
	p.mu.Lock()
	m := p.members[k]
	if m == nil {
		p.mu.Unlock()
		return upstream.Account{}, errUnknown(k)
	}
	acct := m.account()
	kind, ok := m.up.(upstream.OAuth)
	if !ok || !m.unsaved && !p.due(acct, rejected) {
		p.mu.Unlock()
		return acct, nil
	}
	attempts := m.attempts
	m.waiting++
	p.mu.Unlock()

	m.refresh.Lock()
	defer m.refresh.Unlock()
	p.mu.Lock()
	m.waiting--
	p.mu.Unlock()
	if err := p.commit(ctx, m); err != nil {
		return upstream.Account{}, err
	}
	p.mu.Lock()
	acct, status, lastErr := m.account(), m.status, m.refreshErr
	current, finished := p.members[k] == m, m.attempts != attempts
	p.mu.Unlock()
	switch {
	case !current:
		return upstream.Account{}, errUnknown(k)
	case finished && lastErr != nil:
		return upstream.Account{}, lastErr // repeating it would resend the same refresh token
	case !p.due(acct, rejected):
		return acct, nil
	case status != store.StatusActive:
		return upstream.Account{}, fmt.Errorf("%s account %d is %s", k.Upstream, k.Account, status)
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
	p.mu.Lock()
	m.attempts++
	m.refreshErr = err
	if err == nil {
		m.creds, m.unsaved = creds, true
	}
	p.mu.Unlock()
	if err != nil {
		if oe, ok := errors.AsType[*upstream.OAuthError](err); ok {
			p.metrics.Inc(metrics.RefreshFailures, "upstream", k.Upstream, "error", usage.SanitizeCode(oe.Code))
			p.MarkAuthError(k)
		} else {
			p.metrics.Inc(metrics.RefreshFailures, "upstream", k.Upstream, "error", "transient")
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

func (p *Pool) due(acct upstream.Account, rejected string) bool {
	if rejected != "" {
		return acct.AccessToken == rejected
	}
	return acct.ExpiresAt.Sub(p.now()) <= refreshAhead
}
