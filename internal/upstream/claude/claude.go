package claude

import (
	"cmp"
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/adeci/raidho/internal/upstream"
)

const (
	defaultAPIURL  = "https://api.anthropic.com"
	defaultAuthURL = "https://platform.claude.com"
	authorizeURL   = "https://claude.com/cai/oauth/authorize"
	// redirectURI is the hosted callback page that shows code#state.
	redirectURI = "https://platform.claude.com/oauth/code/callback"
	// oauthBeta lets an OAuth access token call the API.
	oauthBeta = "oauth-2025-04-20"
)

// maxBody caps the responses to calls the router makes itself.
const maxBody = 4 << 20

type Claude struct {
	env          upstream.Env
	apiURL       string
	authorizeURL string
	tokenURL     string

	mu      sync.Mutex
	pending map[string]pendingLogin // by OAuth state
}

var _ upstream.OAuth = (*Claude)(nil)

// New takes empty URLs as the defaults. An overridden authURL serves the
// authorize page too, so one mock can stand in for the whole login.
func New(env upstream.Env, apiURL, authURL string) *Claude {
	c := &Claude{
		env:          env,
		apiURL:       strings.TrimRight(cmp.Or(apiURL, defaultAPIURL), "/"),
		authorizeURL: authorizeURL,
		tokenURL:     defaultAuthURL + "/v1/oauth/token",
		pending:      map[string]pendingLogin{},
	}
	if authURL != "" {
		base := strings.TrimRight(authURL, "/")
		c.authorizeURL = base + "/oauth/authorize"
		c.tokenURL = base + "/v1/oauth/token"
	}
	return c
}

func (*Claude) Name() string               { return "claude" }
func (*Claude) Kind() upstream.Kind        { return upstream.KindClaude }
func (*Claude) Formats() []upstream.Format { return []upstream.Format{upstream.Messages} }
func (*Claude) PriceProvider() string      { return "anthropic" }

// get adds the token and Claude Code's User-Agent to h.
func (c *Claude) get(ctx context.Context, url, token string, h http.Header) ([]byte, error) {
	h.Set("Authorization", "Bearer "+token)
	h.Set("User-Agent", upstream.ClaudeUserAgent)
	return upstream.Get(ctx, c.env.Client, url, h, maxBody)
}
