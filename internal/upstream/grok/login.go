package grok

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

const (
	defaultInterval = 5 * time.Second  // RFC 8628
	defaultLifetime = 15 * time.Minute // for a device code that states none
	slowDownStep    = 5 * time.Second  // RFC 8628
	maxPollBackoff  = 30 * time.Second
	maxPollRetries  = 5
)

type deviceState struct {
	DeviceCode string `json:"device_code"`
	Interval   int64  `json:"interval"` // seconds
	Lifetime   int64  `json:"lifetime"` // seconds
}

// LoginStart asks auth.x.ai for a device code with the client and scopes of
// omp's xai-oauth login. The admin enters the user code at the URL while
// signed in to the SuperGrok or X Premium+ account.
func (g *Grok) LoginStart(ctx context.Context) (*upstream.Login, error) {
	status, body, err := g.postForm(ctx, g.authURL+"/oauth2/device/code", url.Values{
		"client_id": {upstream.GrokOAuthClientID},
		"scope":     {upstream.GrokOAuthScopes},
	})
	if err != nil {
		return nil, fmt.Errorf("grok login: %w", err)
	}
	if status/100 != 2 {
		code, _ := oauthError(body)
		return nil, fmt.Errorf("grok login: device code request: %w", upstream.StatusError(status, code))
	}
	var r struct {
		DeviceCode              string  `json:"device_code"`
		UserCode                string  `json:"user_code"`
		VerificationURI         string  `json:"verification_uri"`
		VerificationURIComplete string  `json:"verification_uri_complete"`
		Interval                float64 `json:"interval"`
		ExpiresIn               float64 `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("grok login: device code response: %w", err)
	}
	if r.DeviceCode == "" || r.UserCode == "" {
		return nil, errors.New("grok login: device code response lacks device_code or user_code")
	}
	// The admin page links the page, so only https passes, as in pi.
	page := cmp.Or(r.VerificationURIComplete, r.VerificationURI)
	if u, err := url.Parse(page); err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("grok login: device code response lacks an https verification page")
	}
	st := deviceState{DeviceCode: r.DeviceCode, Interval: int64(r.Interval), Lifetime: int64(r.ExpiresIn)}
	if st.Interval < 1 {
		st.Interval = int64(defaultInterval / time.Second)
	}
	if st.Lifetime < 1 {
		st.Lifetime = int64(defaultLifetime / time.Second)
	}
	state, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	return &upstream.Login{
		URL:       page,
		UserCode:  r.UserCode,
		State:     string(state),
		ExpiresAt: g.env.Now().Add(time.Duration(st.Lifetime) * time.Second).UTC(),
	}, nil
}

func (g *Grok) LoginFinish(ctx context.Context, l *upstream.Login, _ string) (*upstream.Enrollment, error) {
	var st deviceState
	if err := json.Unmarshal([]byte(l.State), &st); err != nil || st.DeviceCode == "" {
		return nil, errors.New("grok login: not a device-code login")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(st.Lifetime)*time.Second)
	defer cancel()
	tokenURL, err := g.tokenEndpoint(ctx)
	if err != nil {
		return nil, fmt.Errorf("grok login: %w", err)
	}
	t, err := g.pollToken(ctx, tokenURL, st)
	if err != nil {
		return nil, err
	}
	return g.enroll(ctx, t), nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

func (g *Grok) wait(ctx context.Context, d time.Duration) error {
	if g.sleep != nil {
		return g.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// pollToken polls as RFC 8628 and omp's device-code engine do: at once, then
// every interval, five seconds longer after each slow_down, retrying transient
// 5xx, 429, and network blips with backoff.
func (g *Grok) pollToken(ctx context.Context, tokenURL string, st deviceState) (tokenResponse, error) {
	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id":   {upstream.GrokOAuthClientID},
		"device_code": {st.DeviceCode},
	}
	interval := time.Duration(st.Interval) * time.Second
	transient := 0
	for {
		status, body, err := g.postForm(ctx, tokenURL, form)
		if err != nil {
			if ctx.Err() != nil {
				return tokenResponse{}, fmt.Errorf("grok login: no approval: %w", ctx.Err())
			}
			transient++
			if transient >= maxPollRetries {
				g.invalidateTokenEndpoint()
				return tokenResponse{}, fmt.Errorf("grok login: %w", err)
			}
			delay := min(interval<<min(transient-1, 3), maxPollBackoff)
			if werr := g.wait(ctx, delay); werr != nil {
				return tokenResponse{}, fmt.Errorf("grok login: no approval: %w", werr)
			}
			continue
		}
		code, _ := oauthError(body)
		waitFor := interval
		switch {
		case status/100 == 2 && code == "":
			var t tokenResponse
			if err := json.Unmarshal(body, &t); err != nil || t.AccessToken == "" || t.RefreshToken == "" {
				return tokenResponse{}, errors.New("grok login: token response lacks a token")
			}
			return t, nil
		case code == "authorization_pending":
			transient = 0
		case code == "slow_down":
			transient = 0
			interval = min(interval+slowDownStep, maxPollBackoff)
			waitFor = interval
		case status == http.StatusTooManyRequests:
			transient++
			if transient >= maxPollRetries {
				return tokenResponse{}, fmt.Errorf("grok login: device authorization failed: %w", upstream.StatusError(status, code))
			}
			interval = min(interval+slowDownStep, maxPollBackoff)
			waitFor = interval
		case status >= 500:
			transient++
			if transient >= maxPollRetries {
				g.invalidateTokenEndpoint()
				return tokenResponse{}, fmt.Errorf("grok login: device authorization failed: %w", upstream.StatusError(status, code))
			}
			waitFor = min(interval<<min(transient-1, 3), maxPollBackoff)
		case code == "access_denied" || code == "authorization_denied":
			return tokenResponse{}, errors.New("grok login: the login was denied")
		case code == "expired_token":
			return tokenResponse{}, errors.New("grok login: the code expired; start again")
		default:
			return tokenResponse{}, fmt.Errorf("grok login: device authorization failed: %w", upstream.StatusError(status, code))
		}
		if err := g.wait(ctx, waitFor); err != nil {
			return tokenResponse{}, fmt.Errorf("grok login: no approval: %w", err)
		}
	}
}

// enroll names the account by its userinfo, as omp does. A failed userinfo
// call costs only the label: the access token's sub is the account id too.
func (g *Grok) enroll(ctx context.Context, t tokenResponse) *upstream.Enrollment {
	c := upstream.ParseJWTClaims[claims](t.AccessToken)
	e := &upstream.Enrollment{Credentials: upstream.Credentials{
		AccessToken:  t.AccessToken,
		RefreshToken: t.RefreshToken,
		ExpiresAt:    expiry(t.ExpiresIn, c, g.env.Now()),
		AccountID:    c.Sub,
	}}
	id, err := g.userinfo(ctx, t.AccessToken)
	if err != nil {
		g.env.Log.Warn("grok userinfo unavailable at login; no label", "err", err)
		return e
	}
	e.Label = strings.TrimSpace(id.Email)
	e.AccountID = cmp.Or(strings.TrimSpace(id.Sub), e.AccountID)
	return e
}

type identity struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
}

func (g *Grok) userinfo(ctx context.Context, token string) (identity, error) {
	var id identity
	body, err := g.get(ctx, g.authURL+"/oauth2/userinfo", bearer(token))
	if err != nil {
		return id, err
	}
	return id, json.Unmarshal(body, &id)
}

// tokenEndpoint reads and caches the token endpoint from the issuer's
// discovery document as omp and hermes-agent do, and like them takes it only
// on an https x.ai host, or else on the issuer's own origin: it receives
// every refresh token.
func (g *Grok) tokenEndpoint(ctx context.Context) (string, error) {
	now := g.env.Now()
	g.mu.Lock()
	if g.tokenURL != "" && now.Before(g.tokenURLUntil) {
		u := g.tokenURL
		g.mu.Unlock()
		return u, nil
	}
	g.mu.Unlock()

	body, err := g.get(ctx, g.authURL+"/.well-known/openid-configuration", http.Header{"Accept": {"application/json"}})
	if err != nil {
		return "", fmt.Errorf("discovery: %w", err)
	}
	var d struct {
		TokenEndpoint string `json:"token_endpoint"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return "", fmt.Errorf("discovery: %w", err)
	}
	u, err := url.Parse(strings.TrimSpace(d.TokenEndpoint))
	if err != nil || !g.trusted(u) {
		return "", fmt.Errorf("discovery: untrusted token endpoint %q", d.TokenEndpoint)
	}
	resolved := u.String()
	g.mu.Lock()
	g.tokenURL = resolved
	g.tokenURLUntil = g.env.Now().Add(discoveryTTL)
	g.mu.Unlock()
	return resolved, nil
}

func (g *Grok) invalidateTokenEndpoint() {
	g.mu.Lock()
	g.tokenURL = ""
	g.tokenURLUntil = time.Time{}
	g.mu.Unlock()
}

func (g *Grok) trusted(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "https" && (host == "x.ai" || strings.HasSuffix(host, ".x.ai")) {
		return true
	}
	issuer, err := url.Parse(g.authURL)
	return err == nil && u.Scheme == issuer.Scheme && u.Host == issuer.Host
}

type claims struct {
	Exp float64 `json:"exp"`
	Sub string  `json:"sub"`
}

// expiry takes the lifetime the token endpoint states, as omp does, else the
// token's exp claim, else an hour.
func expiry(expiresIn int64, c claims, now time.Time) time.Time {
	switch {
	case expiresIn > 0:
		return now.Add(time.Duration(expiresIn) * time.Second).UTC()
	case c.Exp > 0:
		return time.Unix(int64(c.Exp), 0).UTC()
	}
	return now.Add(time.Hour).UTC()
}

// oauthError reads an RFC 6749 error. Free text in the error field, a proxy's
// page or another envelope carries no code.
func oauthError(body []byte) (code, desc string) {
	var v struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	if json.Unmarshal(body, &v) != nil || v.Error == "" || usage.SanitizeCode(v.Error) != v.Error {
		return "", ""
	}
	return v.Error, v.Description
}
