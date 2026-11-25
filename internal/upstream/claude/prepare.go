package claude

import (
	"bytes"
	"context"
	"net/http"
	"strings"

	"github.com/adeci/raidho/internal/upstream"
)

func (c *Claude) Prepare(ctx context.Context, r *upstream.Request, acct *upstream.Account) (*http.Request, error) {
	url := c.apiURL + r.Path
	if r.Query != "" {
		url += "?" + r.Query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	addBeta(req.Header, oauthBeta)
	if req.Header.Get("Anthropic-Version") == "" {
		req.Header.Set("Anthropic-Version", upstream.AnthropicVersion)
	}
	return req, nil
}

func addBeta(h http.Header, beta string) {
	vals := h["Anthropic-Beta"]
	for _, v := range vals {
		for b := range strings.SplitSeq(v, ",") {
			if strings.TrimSpace(b) == beta {
				return
			}
		}
	}
	if len(vals) == 0 {
		h.Set("Anthropic-Beta", beta)
		return
	}
	last := len(vals) - 1
	if strings.TrimSpace(vals[last]) == "" {
		vals[last] = beta
		return
	}
	vals[last] += "," + beta
}
