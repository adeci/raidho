package pool

import (
	"cmp"
	"slices"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

type View struct {
	Key
	Kind           upstream.Kind   `json:"kind"`
	Alias          string          `json:"alias"`
	Label          string          `json:"-"` // e-mail, shown to admins only
	Plan           string          `json:"plan"`
	State          State           `json:"state"`
	CoolingUntil   time.Time       `json:"cooling_until,omitzero"`
	ModelCooldowns []ModelCooldown `json:"model_cooldowns"`
	InFlight       int             `json:"in_flight"`
	Sessions       int             `json:"sessions"`
	Quota          *upstream.Quota `json:"quota"`
	CreatedAt      time.Time       `json:"created_at"`
}

type ModelCooldown struct {
	Model string    `json:"model"`
	Until time.Time `json:"until"`
}

func (p *Pool) Views() []View {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	sessions := map[Key]int{}
	for _, b := range p.sessions {
		if now.Sub(b.at) < bindingTTL {
			sessions[b.key]++
		}
	}
	var out []View
	for _, k := range p.sortedKeys() {
		m := p.members[k]
		v := View{
			Key: k, Kind: m.up.Kind(), Alias: m.alias, Label: m.label, Plan: m.plan,
			State: m.state(now), ModelCooldowns: []ModelCooldown{}, InFlight: m.inflight,
			Sessions: sessions[k], Quota: m.quota, CreatedAt: m.created,
		}
		if m.until.After(now) {
			v.CoolingUntil = m.until
		}
		for model, until := range m.models {
			if until.After(now) {
				v.ModelCooldowns = append(v.ModelCooldowns, ModelCooldown{Model: model, Until: until})
			}
		}
		slices.SortFunc(v.ModelCooldowns, func(a, b ModelCooldown) int { return cmp.Compare(a.Model, b.Model) })
		out = append(out, v)
	}
	return out
}
