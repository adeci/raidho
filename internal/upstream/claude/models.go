package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// maxModelPages stops a list that never ends. One page of 1000 holds every
// model there is.
const maxModelPages = 10

// capability is one entry of a model's "capabilities".
type capability struct {
	Supported bool `json:"supported"`
}

// Models sends anthropic-version because the endpoint requires it.
func (c *Claude) Models(ctx context.Context, acct *upstream.Account) ([]upstream.Model, error) {
	var models []upstream.Model
	after := ""
	for range maxModelPages {
		u := c.apiURL + "/v1/models?limit=1000"
		if after != "" {
			u += "&after_id=" + url.QueryEscape(after)
		}
		body, err := c.get(ctx, u, acct.AccessToken, http.Header{
			"Anthropic-Version": {upstream.AnthropicVersion},
			"Anthropic-Beta":    {oauthBeta},
		})
		if err != nil {
			return nil, fmt.Errorf("claude models: %w", err)
		}
		var page struct {
			Data []struct {
				ID             string `json:"id"`
				DisplayName    string `json:"display_name"`
				MaxInputTokens int64  `json:"max_input_tokens"`
				MaxTokens      int64  `json:"max_tokens"`
				CreatedAt      string `json:"created_at"`
				Capabilities   struct {
					ImageInput *capability `json:"image_input"`
					Thinking   *capability `json:"thinking"`
				} `json:"capabilities"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("claude models: %w", err)
		}
		for _, m := range page.Data {
			if m.ID == "" {
				continue
			}
			var released time.Time
			if t, err := time.Parse(time.RFC3339, m.CreatedAt); err == nil {
				released = t.UTC()
			}
			model := upstream.Model{
				ID: m.ID, DisplayName: m.DisplayName, ContextWindow: m.MaxInputTokens, MaxOutputTokens: m.MaxTokens,
				Released: released,
			}
			if c := m.Capabilities.Thinking; c != nil {
				model.Reasoning = &c.Supported
			}
			if c := m.Capabilities.ImageInput; c != nil {
				model.Images = &c.Supported
			}
			models = append(models, model)
		}
		if !page.HasMore || page.LastID == "" {
			return models, nil
		}
		after = page.LastID
	}
	return nil, errors.New("claude models: the list did not end after 10 pages")
}
