package grok

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// Models reads GET /v1/models, the list omp reads. Rows state the context
// window and the release time but no output limit. The list also holds image
// and video models, which answer no Responses request: only a row priced per
// output text token produces text. Prices are in $0.0001 per million tokens:
// grok-4.7's 20000 is the $2 xAI's price list states.
func (g *Grok) Models(ctx context.Context, acct *upstream.Account) ([]upstream.Model, error) {
	body, err := g.get(ctx, g.apiURL+"/v1/models", bearer(acct.AccessToken))
	if err != nil {
		return nil, fmt.Errorf("grok models: %w", err)
	}
	var r struct {
		Data []struct {
			ID                   string   `json:"id"`
			ContextLength        int64    `json:"context_length"`
			Created              int64    `json:"created"`
			InputPrice           *float64 `json:"prompt_text_token_price"`
			CachedPrice          *float64 `json:"cached_prompt_text_token_price"`
			OutputPrice          *float64 `json:"completion_text_token_price"`
			LongInputPrice       *float64 `json:"prompt_text_token_price_long_context"`
			LongCachedPrice      *float64 `json:"cached_prompt_text_token_price_long_context"`
			LongOutputPrice      *float64 `json:"completion_text_token_price_long_context"`
			LongContextThreshold int64    `json:"long_context_threshold"`
			ImagePrice           *float64 `json:"prompt_image_token_price"`
			Capabilities         struct {
				ReasoningEffort []string `json:"reasoning_effort"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("grok models: %w", err)
	}
	var models []upstream.Model
	for _, m := range r.Data {
		if m.ID == "" || m.OutputPrice == nil {
			continue
		}
		model := upstream.Model{ID: m.ID, ContextWindow: m.ContextLength, Images: new(m.ImagePrice != nil)}
		if m.Created > 0 {
			model.Released = time.Unix(m.Created, 0).UTC()
		}
		// A model without the capability may still reason; it only takes no
		// effort setting.
		if len(m.Capabilities.ReasoningEffort) > 0 {
			model.Reasoning = new(true)
		}
		if m.InputPrice != nil {
			input := *m.InputPrice / 1e4
			model.Rates = &upstream.Rates{Input: input, Output: *m.OutputPrice / 1e4, CacheRead: input, CacheWrite: input}
			if m.CachedPrice != nil {
				model.Rates.CacheRead = *m.CachedPrice / 1e4
			}
			if m.LongContextThreshold > 0 && m.LongInputPrice != nil && m.LongOutputPrice != nil {
				longIn := *m.LongInputPrice / 1e4
				tier := upstream.Tier{
					Size:  m.LongContextThreshold,
					Rates: upstream.Rates{Input: longIn, Output: *m.LongOutputPrice / 1e4, CacheRead: longIn, CacheWrite: longIn},
				}
				if m.LongCachedPrice != nil {
					tier.CacheRead = *m.LongCachedPrice / 1e4
				}
				model.Tiers = []upstream.Tier{tier}
			}
		}
		models = append(models, model)
	}
	return models, nil
}
