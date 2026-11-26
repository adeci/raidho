package prices

import (
	"math"
	"slices"
	"strings"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

// longWriteRate returns the USD-per-million rate for long-TTL cache writes:
// Anthropic Messages 1 h writes cost 2× input regardless of pricing provider
// (e.g. anthropic, openrouter, bedrock or vertex), and OpenAI Responses 12 h
// writes cost 2.5× input. Other providers (e.g. non-OpenAI Responses
// upstreams) fall back to their regular cache-write rate rather than assuming
// OpenAI's 2.5× multiplier.
func longWriteRate(provider string, f upstream.Format, r Rates) float64 {
	if f == upstream.Messages {
		return r.Input * 2
	}
	if f == upstream.Responses {
		switch provider {
		case "openai", "":
			return r.Input * 2.5
		}
	}
	return r.CacheWrite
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
		float64(usage.Val(t.CacheWriteLong))*longWriteRate(pr.Provider, f, r) +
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
