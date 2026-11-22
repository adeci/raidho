package prices

import (
	"math"
	"slices"
	"strings"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

// Long-TTL cache writes cost a multiple of the input rate: Anthropic's 1 h
// writes 2×, OpenAI's 12 h writes 2.5×. The wire format tells which.
func longWriteFactor(f upstream.Format) float64 {
	switch f {
	case upstream.Messages:
		return 2
	case upstream.Responses:
		return 2.5
	}
	return 0
}

// Cost is the API-equivalent cost in micro-USD. A service mode replaces the
// base rates. Otherwise the highest context tier the prompt exceeds applies
// to the whole request.
func (pr Price) Cost(f upstream.Format, tier string, t usage.Tokens) int64 {
	r := pr.Rates
	if m, ok := pr.mode(tier); ok {
		r = m.Rates
	} else {
		for _, tr := range pr.Tiers {
			if t.Prompt() > tr.Size {
				r = tr.Rates
			}
		}
	}
	// Rates are per million tokens, so tokens × rate is micro-USD.
	micros := float64(usage.Val(t.Input))*r.Input +
		float64(usage.Val(t.CacheRead))*r.CacheRead +
		float64(usage.Val(t.CacheWrite))*r.CacheWrite +
		float64(usage.Val(t.CacheWriteLong))*r.Input*longWriteFactor(f) +
		float64(usage.Val(t.Output))*r.Output
	return int64(math.Round(micros))
}

func (pr Price) mode(tier string) (Mode, bool) {
	tier = strings.ToLower(tier)
	if tier == "" {
		return Mode{}, false
	}
	for _, m := range pr.Modes {
		if slices.Contains(m.Match, tier) {
			return m, true
		}
	}
	return Mode{}, false
}
