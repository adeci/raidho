package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/adeci/raidho/internal/upstream"
)

// knownOAuthCodes bounds the error codes placed on *upstream.OAuthError for
// HTTP 401 responses so Prometheus label cardinality stays bounded.
var knownOAuthCodes = map[string]bool{
	"invalid_grant":             true,
	"invalid_token":             true,
	"invalid_client":            true,
	"unauthorized_client":       true,
	"access_denied":             true,
	"refresh_token_expired":     true,
	"refresh_token_reused":      true,
	"refresh_token_invalidated": true,
}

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
	if t.AccessToken == "" {
		return upstream.Credentials{}, errors.New("codex refresh: token response without access_token")
	}
	next := cr
	next.AccessToken = t.AccessToken
	next.ExpiresAt = expiry(upstream.ParseJWTClaims[claims](t.AccessToken), t.ExpiresIn, c.env.Now())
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
		if !knownOAuthCodes[code] {
			code = "http_401"
		}
		return &upstream.OAuthError{Code: code, Description: desc}
	}
	return fmt.Errorf("codex refresh: %w", upstream.StatusError(status, code))
}
