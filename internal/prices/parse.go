package prices

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// models.dev's api.json: provider id → {models: model id → model}.
type mdRates struct {
	Input      *float64 `json:"input"`
	Output     *float64 `json:"output"`
	CacheRead  *float64 `json:"cache_read"`
	CacheWrite *float64 `json:"cache_write"`
}

type mdModel struct {
	Cost *struct {
		mdRates
		Tiers []struct {
			mdRates
			Tier struct {
				Type string  `json:"type"`
				Size float64 `json:"size"`
			} `json:"tier"`
		} `json:"tiers"`
		// The older form of a single 200k tier; tiers supersede it.
		ContextOver200k *mdRates `json:"context_over_200k"`
	} `json:"cost"`
	Limit struct {
		Context float64 `json:"context"`
		Output  float64 `json:"output"`
	} `json:"limit"`
	ReleaseDate string `json:"release_date"`
	Reasoning   *bool  `json:"reasoning"`
	Modalities  *struct {
		Input []string `json:"input"`
	} `json:"modalities"`
	Experimental struct {
		Modes map[string]struct {
			Cost     *mdRates `json:"cost"`
			Provider struct {
				Body map[string]any `json:"body"`
			} `json:"provider"`
		} `json:"modes"`
	} `json:"experimental"`
}

// parse cuts api.json down to the wanted keys. Providers and models that do
// not decode are skipped, so one odd entry cannot cost the whole table.
func parse(body []byte, wanted []string) (map[string]Price, error) {
	var providers map[string]json.RawMessage
	if err := json.Unmarshal(body, &providers); err != nil {
		return nil, fmt.Errorf("parse prices: %w", err)
	}
	byProvider := map[string]map[string]bool{}
	for _, key := range wanted {
		provider, id, ok := strings.Cut(key, "/")
		if !ok {
			continue
		}
		if byProvider[provider] == nil {
			byProvider[provider] = map[string]bool{}
		}
		byProvider[provider][id] = true
	}
	table := map[string]Price{}
	for name, raw := range providers {
		ids := byProvider[strings.ToLower(name)]
		if ids == nil {
			continue
		}
		var provider struct {
			Models map[string]json.RawMessage `json:"models"`
		}
		if json.Unmarshal(raw, &provider) != nil {
			continue
		}
		for id, raw := range provider.Models {
			if !ids[Normalize(id)] {
				continue
			}
			key := Key(name, id)
			var m mdModel
			if json.Unmarshal(raw, &m) != nil {
				continue
			}
			if price, ok := m.price(); ok {
				table[key] = price
			}
		}
	}
	return table, nil
}

func (m mdModel) price() (Price, bool) {
	if m.Cost == nil {
		return Price{}, false
	}
	base, ok := m.Cost.rates()
	if !ok {
		return Price{}, false
	}
	p := Price{
		Rates: base, ContextWindow: int64(m.Limit.Context), MaxOutput: int64(m.Limit.Output),
		Released: releaseDate(m.ReleaseDate), Reasoning: m.Reasoning,
	}
	if m.Modalities != nil {
		p.Images = new(slices.Contains(m.Modalities.Input, "image"))
	}
	for _, t := range m.Cost.Tiers {
		if r, ok := t.rates(); ok && t.Tier.Type == "context" && t.Tier.Size > 0 {
			p.Tiers = append(p.Tiers, Tier{Size: int64(t.Tier.Size), Rates: r})
		}
	}
	if len(p.Tiers) == 0 && m.Cost.ContextOver200k != nil {
		if r, ok := m.Cost.ContextOver200k.rates(); ok {
			p.Tiers = append(p.Tiers, Tier{Size: 200_000, Rates: r})
		}
	}
	slices.SortFunc(p.Tiers, func(a, b Tier) int { return cmp.Compare(a.Size, b.Size) })
	for name, mode := range m.Experimental.Modes {
		r, ok := mode.Cost.rates()
		if !ok {
			continue
		}
		match := []string{strings.ToLower(name)}
		for _, field := range []string{"service_tier", "speed"} {
			if v, ok := mode.Provider.Body[field].(string); ok && v != "" {
				match = append(match, strings.ToLower(v))
			}
		}
		p.Modes = append(p.Modes, Mode{Name: name, Match: match, Rates: r})
	}
	slices.SortFunc(p.Modes, func(a, b Mode) int { return cmp.Compare(a.Name, b.Name) })
	return p, true
}

// releaseDate reads YYYY-MM-DD or, for some models, YYYY-MM.
func releaseDate(s string) time.Time {
	for _, layout := range []string{time.DateOnly, "2006-01"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// rates needs input and output prices; a missing cache price is the input
// price, as for models that bill cache tokens as plain input.
func (r *mdRates) rates() (Rates, bool) {
	if r == nil || r.Input == nil || r.Output == nil {
		return Rates{}, false
	}
	out := Rates{Input: *r.Input, Output: *r.Output, CacheRead: *r.Input, CacheWrite: *r.Input}
	if r.CacheRead != nil {
		out.CacheRead = *r.CacheRead
	}
	if r.CacheWrite != nil {
		out.CacheWrite = *r.CacheWrite
	}
	return out, true
}
