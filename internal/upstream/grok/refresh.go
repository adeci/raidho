package grok

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/adeci/raidho/internal/upstream"
)

// Refresh sends the refresh grant of omp and pi to the token endpoint that
// discovery names. Fields the issuer leaves out keep their old value.
func (g *Grok) Refresh(ctx context.Context, cr upstream.Credentials) (upstream.Credentials, error) {
	tokenURL, err := g.tokenEndpoint(ctx)
	if err != nil {
		return upstream.Credentials{}, fmt.Errorf("grok refresh: %w", err)
	}
	status, body, err := g.postForm(ctx, tokenURL, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {upstream.GrokOAuthClientID},
		"refresh_token": {cr.RefreshToken},
	})
	if err != nil {
		g.invalidateTokenEndpoint()
		return upstream.Credentials{}, fmt.Errorf("grok refresh: %w", err)
	}
	if status/100 != 2 {
		if status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status >= 500 {
			g.invalidateTokenEndpoint()
		}
		return upstream.Credentials{}, g.refreshError(status, body)
	}
	var t tokenResponse
	if err := json.Unmarshal(body, &t); err != nil {
		return upstream.Credentials{}, fmt.Errorf("grok refresh: %w", err)
	}
	if t.AccessToken == "" {
		return upstream.Credentials{}, errors.New("grok refresh: token response without access_token")
	}
	c := upstream.ParseJWTClaims[claims](t.AccessToken)
	return upstream.Credentials{
		AccessToken:  t.AccessToken,
		RefreshToken: cmp.Or(t.RefreshToken, cr.RefreshToken),
		ExpiresAt:    expiry(t.ExpiresIn, c, g.env.Now()),
		AccountID:    cmp.Or(cr.AccountID, c.Sub),
	}, nil
}

// refreshError treats only invalid_grant as final, as the claude kind does:
// another OAuth error is about the client or the request, alike for every
// account, so it counts as drift. hermes-agent sees a 403 here when xAI keeps
// the account from API access, which signing in again does not change.
func (g *Grok) refreshError(status int, body []byte) error {
	code, desc := oauthError(body)
	if status/100 == 4 && status != http.StatusTooManyRequests && code != "" {
		if code == "invalid_grant" {
			return &upstream.OAuthError{Code: code, Description: desc}
		}
		g.env.Drift("grok_refresh_" + code)
	}
	return fmt.Errorf("grok refresh: %w", upstream.StatusError(status, code))
}
