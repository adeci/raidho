package pool

import (
	"errors"
	"fmt"
	"time"

	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
)

const bindingTTL = 24 * time.Hour

// Sticky is recorded in the ledger.
type Sticky string

const (
	Bound Sticky = "bound"
	ByKey Sticky = "key"
	Fresh Sticky = "new"
)

// Target.Model is the model id as that upstream lists it.
type Target struct {
	Upstream string
	Model    string
}

// The caller must Release a Pick.
type Pick struct {
	Key      Key
	Upstream upstream.Upstream
	Alias    string
	Sticky   Sticky
}

var ErrNoAccount = errors.New("no account can serve this request")

// SaturatedError.Until is the earliest time a cooling account can serve again.
type SaturatedError struct {
	Until time.Time
}

func (e *SaturatedError) Error() string {
	return fmt.Sprintf("every eligible account is cooling until %s", e.Until.Format(time.RFC3339))
}

// Select prefers the session's bound account (per upstream) when session is
// non-empty, or the client key's last account on the upstream when session is
// empty. Otherwise it picks by (not avoided, fewest in flight, most shared-window
// headroom, lowest account ID). Cooling and already tried accounts are skipped.
// Accounts avoided after a capacity error are used only when nothing else is
// left. Bindings are committed separately via CommitBinding once a 2xx starts.
func (p *Pool) Select(t Target, session string, client int64, tried map[Key]bool) (Pick, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	ready := func(m *member) bool {
		return m.key.Upstream == t.Upstream && !tried[m.key] && m.state(now) == Healthy && !m.models[t.Model].After(now)
	}
	preferred := func(b binding, ok bool) *member {
		if !ok || now.Sub(b.at) >= bindingTTL {
			return nil
		}
		if m := p.members[b.key]; m != nil && ready(m) && !m.avoid.After(now) {
			return m
		}
		return nil
	}

	if session != "" {
		b, ok := p.sessions[sessionKey{session: session, upstream: t.Upstream}]
		if m := preferred(b, ok); m != nil {
			return p.take(m, Bound, now), nil
		}
	} else {
		b, ok := p.affinity[affinity{client, t.Upstream}]
		if m := preferred(b, ok); m != nil {
			return p.take(m, ByKey, now), nil
		}
	}
	var best *member
	for _, k := range p.sortedKeys() {
		m := p.members[k]
		if !ready(m) {
			continue
		}
		if best == nil || less(m, best, now) {
			best = m
		}
	}
	if best != nil {
		return p.take(best, Fresh, now), nil
	}

	var earliest time.Time
	for k, m := range p.members {
		if k.Upstream != t.Upstream || tried[k] || m.status != store.StatusActive {
			continue
		}
		at := m.until
		if until := m.models[t.Model]; until.After(at) {
			at = until
		}
		if at.After(now) && (earliest.IsZero() || at.Before(earliest)) {
			earliest = at
		}
	}
	if !earliest.IsZero() {
		return Pick{}, &SaturatedError{Until: earliest}
	}
	return Pick{}, ErrNoAccount
}

func less(a, b *member, now time.Time) bool {
	if aa, ba := a.avoid.After(now), b.avoid.After(now); aa != ba {
		return !aa
	}
	if a.inflight != b.inflight {
		return a.inflight < b.inflight
	}
	return a.headroom(now) > b.headroom(now)
}

// take must be called with p.mu held.
func (p *Pool) take(m *member, sticky Sticky, now time.Time) Pick {
	m.inflight++
	m.used = now
	return Pick{Key: m.key, Upstream: m.up, Alias: m.alias, Sticky: sticky}
}

// CommitBinding records session and client-key affinity for k once an upstream
// begins a 2xx response.
func (p *Pool) CommitBinding(k Key, session string, client int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.members[k] == nil {
		return
	}
	now := p.now()
	if session != "" {
		p.sessions[sessionKey{session: session, upstream: k.Upstream}] = binding{key: k, at: now}
	}
	p.affinity[affinity{client, k.Upstream}] = binding{key: k, at: now}
}

func (p *Pool) Release(k Key) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m := p.members[k]; m != nil && m.inflight > 0 {
		m.inflight--
	}
}

func (p *Pool) Sweep() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for s, b := range p.sessions {
		if now.Sub(b.at) >= bindingTTL {
			delete(p.sessions, s)
		}
	}
	for a, b := range p.affinity {
		if now.Sub(b.at) >= bindingTTL {
			delete(p.affinity, a)
		}
	}
	for _, m := range p.members {
		for model, until := range m.models {
			if !until.After(now) {
				delete(m.models, model)
			}
		}
	}
}
