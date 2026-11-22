package claude

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

const loginTTL = 15 * time.Minute

// The PKCE verifier never leaves the kind.
type pendingLogin struct {
	verifier string
	expires  time.Time
}

// LoginStart begins Claude Code's paste-back login: the admin signs in at the
// URL and pastes the code#state the callback page shows.
func (c *Claude) LoginStart(context.Context) (*upstream.Login, error) {
	verifier, state := randomString(), randomString()
	sum := sha256.Sum256([]byte(verifier))
	now := c.env.Now()
	c.mu.Lock()
	for s, p := range c.pending {
		if now.After(p.expires) {
			delete(c.pending, s)
		}
	}
	c.pending[state] = pendingLogin{verifier: verifier, expires: now.Add(loginTTL)}
	c.mu.Unlock()
	return &upstream.Login{URL: c.authorizeLink(base64.RawURLEncoding.EncodeToString(sum[:]), state), State: state}, nil
}

// Parameter order follows Claude Code.
func (c *Claude) authorizeLink(challenge, state string) string {
	params := [][2]string{
		{"code", "true"},
		{"client_id", upstream.ClaudeOAuthClientID},
		{"response_type", "code"},
		{"redirect_uri", redirectURI},
		{"scope", upstream.ClaudeOAuthScopes},
		{"code_challenge", challenge},
		{"code_challenge_method", "S256"},
		{"state", state},
	}
	var b strings.Builder
	b.WriteString(c.authorizeURL)
	sep := "?"
	for _, p := range params {
		b.WriteString(sep + p[0] + "=" + url.QueryEscape(p[1]))
		sep = "&"
	}
	return b.String()
}

// LoginFinish keeps the pending login until it succeeds or expires, so a
// mistyped paste can be retried.
func (c *Claude) LoginFinish(ctx context.Context, l *upstream.Login, pasted string) (*upstream.Enrollment, error) {
	code, state, err := parsePasted(pasted)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(state), []byte(l.State)) != 1 {
		return nil, errors.New("claude login: the pasted state belongs to another login; paste this login's code#state")
	}
	c.mu.Lock()
	p, ok := c.pending[l.State]
	c.mu.Unlock()
	if !ok || c.env.Now().After(p.expires) {
		return nil, errors.New("claude login: expired or unknown; start it again")
	}
	t, err := c.token(ctx, exchangeGrant{
		GrantType:    "authorization_code",
		Code:         code,
		RedirectURI:  redirectURI,
		ClientID:     upstream.ClaudeOAuthClientID,
		CodeVerifier: p.verifier,
		State:        state,
	})
	if err != nil {
		return nil, fmt.Errorf("claude login: %w", err)
	}
	c.mu.Lock()
	delete(c.pending, l.State)
	c.mu.Unlock()
	if t.Scope != "" && !strings.Contains(" "+t.Scope+" ", " user:inference ") {
		return nil, errors.New("claude login: the account granted no user:inference scope; it needs a Claude subscription")
	}
	e := &upstream.Enrollment{Credentials: c.credentials(t, upstream.Credentials{}), Label: t.Account.EmailAddress}
	if prof, err := c.profile(ctx, t.AccessToken); err != nil {
		c.env.Log.Warn("claude profile unavailable at login; label from the token response, no plan", "err", err)
	} else {
		e.Label = cmp.Or(prof.Account.Email, e.Label)
		e.Plan = strings.TrimPrefix(prof.Organization.OrganizationType, "claude_")
	}
	return e, nil
}

// parsePasted accepts code#state or the whole callback URL.
func parsePasted(s string) (code, state string, err error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			code, state = u.Query().Get("code"), u.Query().Get("state")
		}
	} else {
		code, state, _ = strings.Cut(s, "#")
	}
	code, state = strings.TrimSpace(code), strings.TrimSpace(state)
	if code == "" || state == "" {
		return "", "", errors.New("claude login: paste code#state as the callback page shows it, or the whole callback URL")
	}
	return code, state, nil
}

// Field order follows Claude Code.
type exchangeGrant struct {
	GrantType    string `json:"grant_type"`
	Code         string `json:"code"`
	RedirectURI  string `json:"redirect_uri"`
	ClientID     string `json:"client_id"`
	CodeVerifier string `json:"code_verifier"`
	State        string `json:"state"`
}

type profile struct {
	Account struct {
		Email string `json:"email"`
	} `json:"account"`
	Organization struct {
		OrganizationType string `json:"organization_type"` // claude_max, claude_pro, ...
	} `json:"organization"`
}

func (c *Claude) profile(ctx context.Context, token string) (profile, error) {
	var p profile
	body, err := c.get(ctx, c.apiURL+"/api/oauth/profile", token, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(body, &p)
}

// randomString makes a PKCE verifier or OAuth state the way Claude Code does.
func randomString() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
