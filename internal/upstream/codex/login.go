package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

const (
	deviceCodeLifetime  = 15 * time.Minute // as in the Codex CLI
	defaultPollInterval = 5 * time.Second
	slowDownStep        = 5 * time.Second
	maxPollBackoff      = 30 * time.Second
	maxPollRetries      = 5
)

type deviceState struct {
	DeviceAuthID string `json:"device_auth_id"`
	Interval     int64  `json:"interval"` // seconds
}

// LoginStart begins a device-code login as codex-rs/login/src/device_code_auth.rs
// does. The admin enters the user code at the URL while signed in to the
// ChatGPT account.
func (c *Codex) LoginStart(ctx context.Context) (*upstream.Login, error) {
	payload, err := json.Marshal(map[string]string{"client_id": upstream.CodexOAuthClientID})
	if err != nil {
		return nil, err
	}
	status, body, err := c.post(ctx, c.authURL+"/api/accounts/deviceauth/usercode", "application/json", payload, "")
	if err != nil {
		return nil, fmt.Errorf("codex login: %w", err)
	}
	switch {
	case status == http.StatusNotFound:
		return nil, errors.New("codex login: the issuer has device code login disabled")
	case status/100 != 2:
		return nil, fmt.Errorf("codex login: device code request: status %d", status)
	}
	var r struct {
		DeviceAuthID string `json:"device_auth_id"`
		UserCode     string `json:"user_code"`
		UserCodeAlt  string `json:"usercode"`
		Interval     any    `json:"interval"` // "5"; a number is accepted too
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("codex login: device code response: %w", err)
	}
	code := cmp.Or(r.UserCode, r.UserCodeAlt)
	if r.DeviceAuthID == "" || code == "" {
		return nil, errors.New("codex login: device code response lacks device_auth_id or user_code")
	}
	interval := seconds(r.Interval)
	if interval < 1 {
		interval = int64(defaultPollInterval / time.Second)
	}
	state, err := json.Marshal(deviceState{DeviceAuthID: r.DeviceAuthID, Interval: interval})
	if err != nil {
		return nil, err
	}
	return &upstream.Login{
		URL:       c.authURL + "/codex/device",
		UserCode:  code,
		State:     string(state),
		ExpiresAt: c.env.Now().Add(deviceCodeLifetime).UTC(),
	}, nil
}

func (c *Codex) LoginFinish(ctx context.Context, l *upstream.Login, _ string) (*upstream.Enrollment, error) {
	var st deviceState
	if err := json.Unmarshal([]byte(l.State), &st); err != nil || st.DeviceAuthID == "" {
		return nil, errors.New("codex login: not a device-code login")
	}
	ctx, cancel := context.WithTimeout(ctx, deviceCodeLifetime)
	defer cancel()
	grant, err := c.pollDeviceToken(ctx, st, l.UserCode)
	if err != nil {
		return nil, err
	}
	t, err := c.exchangeCode(ctx, grant)
	if err != nil {
		return nil, err
	}
	return enroll(t, c.env.Now()), nil
}

// enroll reads the account from the id token as the Codex CLI does, falling
// back to the access token.
func enroll(t tokenResponse, now time.Time) *upstream.Enrollment {
	id, access := upstream.ParseJWTClaims[claims](t.IDToken), upstream.ParseJWTClaims[claims](t.AccessToken)
	return &upstream.Enrollment{
		Credentials: upstream.Credentials{
			AccessToken:  t.AccessToken,
			RefreshToken: t.RefreshToken,
			ExpiresAt:    expiry(access, t.ExpiresIn, now),
			AccountID:    cmp.Or(id.Auth.AccountID, access.Auth.AccountID),
		},
		Label: cmp.Or(id.Email, id.Profile.Email, access.Profile.Email),
		Plan:  cmp.Or(id.Auth.PlanType, access.Auth.PlanType),
	}
}

type deviceGrant struct {
	AuthorizationCode string `json:"authorization_code"`
	CodeVerifier      string `json:"code_verifier"`
}

func (c *Codex) wait(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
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

func (c *Codex) pollDeviceToken(ctx context.Context, st deviceState, userCode string) (deviceGrant, error) {
	payload, err := json.Marshal(map[string]string{"device_auth_id": st.DeviceAuthID, "user_code": userCode})
	if err != nil {
		return deviceGrant{}, err
	}
	interval := time.Duration(st.Interval) * time.Second
	if interval <= 0 {
		interval = defaultPollInterval
	}
	transient := 0
	for {
		status, body, err := c.post(ctx, c.authURL+"/api/accounts/deviceauth/token", "application/json", payload, "")
		if err != nil {
			if ctx.Err() != nil {
				return deviceGrant{}, fmt.Errorf("codex login: no approval: %w", ctx.Err())
			}
			transient++
			if transient >= maxPollRetries {
				return deviceGrant{}, fmt.Errorf("codex login: %w", err)
			}
			delay := min(interval<<min(transient-1, 3), maxPollBackoff)
			if werr := c.wait(ctx, delay); werr != nil {
				return deviceGrant{}, fmt.Errorf("codex login: no approval: %w", werr)
			}
			continue
		}
		code, _ := oauthError(body)
		waitFor := interval
		switch {
		case status/100 == 2:
			var g deviceGrant
			if err := json.Unmarshal(body, &g); err != nil || g.AuthorizationCode == "" || g.CodeVerifier == "" {
				return deviceGrant{}, errors.New("codex login: malformed device token response")
			}
			return g, nil
		case status == http.StatusForbidden || status == http.StatusNotFound || code == "authorization_pending":
			// 403 and 404 mean not approved yet.
			transient = 0
		case code == "slow_down":
			transient = 0
			interval = min(interval+slowDownStep, maxPollBackoff)
			waitFor = interval
		case status == http.StatusTooManyRequests:
			transient++
			if transient >= maxPollRetries {
				return deviceGrant{}, fmt.Errorf("codex login: device authorization failed: status %d", status)
			}
			interval = min(interval+slowDownStep, maxPollBackoff)
			waitFor = interval
		case status >= 500:
			transient++
			if transient >= maxPollRetries {
				return deviceGrant{}, fmt.Errorf("codex login: device authorization failed: status %d", status)
			}
			waitFor = min(interval<<min(transient-1, 3), maxPollBackoff)
		default:
			return deviceGrant{}, fmt.Errorf("codex login: device authorization failed: status %d", status)
		}
		if err := c.wait(ctx, waitFor); err != nil {
			return deviceGrant{}, fmt.Errorf("codex login: no approval: %w", err)
		}
	}
}

type tokenResponse struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

func (c *Codex) exchangeCode(ctx context.Context, g deviceGrant) (tokenResponse, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {g.AuthorizationCode},
		"redirect_uri":  {c.authURL + "/deviceauth/callback"},
		"client_id":     {upstream.CodexOAuthClientID},
		"code_verifier": {g.CodeVerifier},
	}
	status, body, err := c.post(ctx, c.authURL+"/oauth/token", "application/x-www-form-urlencoded", []byte(form.Encode()), "")
	if err != nil {
		return tokenResponse{}, fmt.Errorf("codex login: token exchange: %w", err)
	}
	if status/100 != 2 {
		code, _ := oauthError(body)
		return tokenResponse{}, fmt.Errorf("codex login: token exchange: %w", upstream.StatusError(status, code))
	}
	var t tokenResponse
	if err := json.Unmarshal(body, &t); err != nil {
		return tokenResponse{}, fmt.Errorf("codex login: token exchange: %w", err)
	}
	if t.IDToken == "" || t.AccessToken == "" || t.RefreshToken == "" {
		return tokenResponse{}, errors.New("codex login: token exchange: response lacks a token")
	}
	return t, nil
}

type claims struct {
	Exp     float64 `json:"exp"`
	Email   string  `json:"email"`
	Profile struct {
		Email string `json:"email"`
	} `json:"https://api.openai.com/profile"`
	Auth struct {
		AccountID string `json:"chatgpt_account_id"`
		PlanType  string `json:"chatgpt_plan_type"`
	} `json:"https://api.openai.com/auth"`
}

// expiry prefers the exp claim, as the Codex CLI does.
func expiry(access claims, expiresIn int64, now time.Time) time.Time {
	switch {
	case access.Exp > 0:
		return time.Unix(int64(access.Exp), 0).UTC()
	case expiresIn > 0:
		return now.Add(time.Duration(expiresIn) * time.Second).UTC()
	}
	return now.Add(time.Hour).UTC()
}

// oauthError reads a token endpoint's error body the way the Codex CLI does.
func oauthError(body []byte) (code, desc string) {
	var v map[string]any
	_ = json.Unmarshal(body, &v)
	switch e := v["error"].(type) {
	case map[string]any:
		code, _ = e["code"].(string)
		desc, _ = e["message"].(string)
	case string:
		code = e
	}
	if code == "" {
		code, _ = v["code"].(string)
	}
	if d, ok := v["error_description"].(string); ok {
		desc = d
	}
	return strings.ToLower(usage.SanitizeCode(code)), desc
}

func seconds(v any) int64 {
	switch v := v.(type) {
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n
	case float64:
		return int64(v)
	}
	return 0
}
