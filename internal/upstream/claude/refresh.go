package claude

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

// Refresh sends Claude Code's refresh grant without its scope: the login asks
// for org:create_api_key, which the issuer never grants, so naming the
// login's scopes fails with invalid_scope. The old refresh token is spent
// once this returns.
//
// Only invalid_grant is final. Any other OAuth error is about the client or
// the request, the same for every account, so it only counts as drift. A
// protocol change then cannot push the whole pool into auth_error.
func (c *Claude) Refresh(ctx context.Context, cr upstream.Credentials) (upstream.Credentials, error) {
	t, err := c.token(ctx, refreshGrant{
		GrantType:    "refresh_token",
		RefreshToken: cr.RefreshToken,
		ClientID:     upstream.ClaudeOAuthClientID,
	})
	if oe, ok := errors.AsType[*upstream.OAuthError](err); ok && oe.Code != "invalid_grant" {
		c.env.Drift("claude_refresh_" + oe.Code)
		err = fmt.Errorf("%v (only invalid_grant is final)", oe)
	}
	if err != nil {
		return upstream.Credentials{}, fmt.Errorf("claude refresh: %w", err)
	}
	return c.credentials(t, cr), nil
}

// Field order follows Claude Code.
type refreshGrant struct {
	GrantType    string `json:"grant_type"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id"`
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Account      struct {
		UUID         string `json:"uuid"`
		EmailAddress string `json:"email_address"`
	} `json:"account"`
}

// token returns an *upstream.OAuthError for a 4xx answer that carries an
// OAuth error, and a plain error for any other failure.
func (c *Claude) token(ctx context.Context, grant any) (tokenResponse, error) {
	var t tokenResponse
	payload, err := json.Marshal(grant)
	if err != nil {
		return t, err
	}
	status, body, err := upstream.Post(ctx, c.env.Client, c.tokenURL, http.Header{
		"Content-Type": {"application/json"},
		"User-Agent":   {upstream.ClaudeTokenUserAgent},
	}, payload, maxBody)
	if err != nil {
		return t, err
	}
	if status/100 != 2 {
		if oe := oauthError(status, body); oe != nil {
			return t, oe
		}
		return t, upstream.StatusError(status, usage.ErrorCode(body))
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return t, err
	}
	if t.AccessToken == "" {
		return t, errors.New("token response without access_token")
	}
	return t, nil
}

// credentials keeps prev's refresh token and account id where the response
// has none. An issuer that states no lifetime gets an hour, so the token is
// refreshed early rather than on every use.
func (c *Claude) credentials(t tokenResponse, prev upstream.Credentials) upstream.Credentials {
	lifetime := time.Duration(t.ExpiresIn) * time.Second
	if lifetime <= 0 {
		lifetime = time.Hour
	}
	return upstream.Credentials{
		AccessToken:  t.AccessToken,
		RefreshToken: cmp.Or(t.RefreshToken, prev.RefreshToken),
		ExpiresAt:    c.env.Now().Add(lifetime).UTC(),
		AccountID:    cmp.Or(t.Account.UUID, prev.AccountID),
	}
}

// oauthError accepts the error flat as RFC 6749 writes it or nested in
// Anthropic's API error envelope. A 429, a 5xx, a proxy's page or free text in
// place of a code says nothing about the grant and is no OAuth error.
func oauthError(status int, body []byte) *upstream.OAuthError {
	if status/100 != 4 || status == http.StatusTooManyRequests {
		return nil
	}
	var v struct {
		Error       json.RawMessage `json:"error"`
		Description string          `json:"error_description"`
	}
	if json.Unmarshal(body, &v) != nil {
		return nil
	}
	e := &upstream.OAuthError{Description: v.Description}
	if json.Unmarshal(v.Error, &e.Code) != nil {
		var nested struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(v.Error, &nested) != nil {
			return nil
		}
		e.Code, e.Description = nested.Type, nested.Message
	}
	if e.Code == "" || usage.SanitizeCode(e.Code) != e.Code {
		return nil
	}
	return e
}
