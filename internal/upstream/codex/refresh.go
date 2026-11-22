package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/adeci/raidho/internal/upstream"
)

// Refresh follows request_chatgpt_token_refresh in
// codex-rs/login/src/auth/manager.rs. Fields the issuer leaves out keep their
// old value.
func (c *Codex) Refresh(ctx context.Context, cr upstream.Credentials) (upstream.Credentials, error) {
	payload, err := json.Marshal(struct {
		ClientID     string `json:"client_id"`
		GrantType    string `json:"grant_type"`
		RefreshToken string `json:"refresh_token"`
	}{upstream.CodexOAuthClientID, "refresh_token", cr.RefreshToken})
	if err != nil {
		return upstream.Credentials{}, err
	}
	status, body, err := c.post(ctx, c.authURL+"/oauth/token", "application/json", payload, upstream.CodexUserAgent)
	if err != nil {
		return upstream.Credentials{}, fmt.Errorf("codex refresh: %w", err)
	}
	if status/100 != 2 {
		return upstream.Credentials{}, refreshError(status, body)
	}
	var t tokenResponse
	if err := json.Unmarshal(body, &t); err != nil {
		return upstream.Credentials{}, fmt.Errorf("codex refresh: %w", err)
	}
	next := cr
	if t.AccessToken != "" {
		next.AccessToken = t.AccessToken
		next.ExpiresAt = expiry(parseClaims(t.AccessToken), t.ExpiresIn, c.env.Now())
	}
	next.RefreshToken = cmp.Or(t.RefreshToken, cr.RefreshToken)
	return next, nil
}

// refreshError treats the same errors as final as the Codex CLI does.
func refreshError(status int, body []byte) error {
	code, desc := oauthError(body)
	switch {
	case code == "refresh_token_expired" || code == "refresh_token_reused" || code == "refresh_token_invalidated",
		code == "invalid_grant" && status == http.StatusBadRequest:
		return &upstream.OAuthError{Code: code, Description: desc}
	case status == http.StatusUnauthorized:
		return &upstream.OAuthError{Code: cmp.Or(code, "http_401"), Description: desc}
	}
	return fmt.Errorf("codex refresh: %w", upstream.StatusError(status, code))
}
