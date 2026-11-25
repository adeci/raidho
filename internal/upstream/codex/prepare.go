package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/adeci/raidho/internal/upstream"
)

// Prepare keeps the client's originator and User-Agent.
func (c *Codex) Prepare(ctx context.Context, r *upstream.Request, acct *upstream.Account) (*http.Request, error) {
	if r.Path != "/v1/responses" {
		return nil, fmt.Errorf("codex serves /v1/responses, not %s", r.Path)
	}
	body, err := upstream.EditJSON(r.Body, func(fields map[string]json.RawMessage) error {
		// The backend requires store:false and rejects max_output_tokens.
		fields["store"] = json.RawMessage("false")
		delete(fields, "max_output_tokens")
		return nil
	})
	if err != nil {
		return nil, err
	}
	target := c.apiURL + "/codex/responses"
	if r.Query != "" {
		target += "?" + r.Query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	setAccount(req.Header, acct)
	return req, nil
}
