package grok

import (
	"bytes"
	"context"
	"fmt"
	"net/http"

	"github.com/adeci/raidho/internal/upstream"
)

// Prepare forwards the client's request as it came, with the account's token:
// api.x.ai takes a SuperGrok token from any client.
func (g *Grok) Prepare(ctx context.Context, r *upstream.Request, acct *upstream.Account) (*http.Request, error) {
	if r.Path != "/v1/responses" {
		return nil, fmt.Errorf("grok serves /v1/responses, not %s", r.Path)
	}
	target := g.apiURL + r.Path
	if r.Query != "" {
		target += "?" + r.Query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	return req, nil
}
