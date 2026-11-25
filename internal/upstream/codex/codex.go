package codex

import (
	"cmp"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

const (
	// defaultAPIURL is the ChatGPT backend; the Codex endpoints hang off it.
	defaultAPIURL  = "https://chatgpt.com/backend-api"
	defaultAuthURL = "https://auth.openai.com"
)

// maxBody caps the responses to calls the router makes itself. The model
// list carries each model's instructions and runs to hundreds of KiB.
const maxBody = 16 << 20

type Codex struct {
	env     upstream.Env
	apiURL  string
	authURL string

	sleep func(context.Context, time.Duration) error // test hook; nil uses a real timer
}

var _ upstream.OAuth = (*Codex)(nil)

// New takes empty URLs as the defaults.
func New(env upstream.Env, apiURL, authURL string) *Codex {
	return &Codex{
		env:     env,
		apiURL:  strings.TrimRight(cmp.Or(apiURL, defaultAPIURL), "/"),
		authURL: strings.TrimRight(cmp.Or(authURL, defaultAuthURL), "/"),
	}
}

func (*Codex) Name() string                  { return "codex" }
func (*Codex) Kind() upstream.Kind           { return upstream.KindCodex }
func (*Codex) Formats() []upstream.Format    { return []upstream.Format{upstream.Responses} }
func (*Codex) PriceProvider() string         { return "openai" }
func (*Codex) Admit(*upstream.Request) error { return nil }

func setAccount(h http.Header, acct *upstream.Account) {
	h.Set("Authorization", "Bearer "+acct.AccessToken)
	if acct.AccountID == "" {
		h.Del("ChatGPT-Account-Id")
		return
	}
	h.Set("ChatGPT-Account-Id", acct.AccountID)
}

func (c *Codex) get(ctx context.Context, acct *upstream.Account, url string) ([]byte, error) {
	h := http.Header{"User-Agent": {upstream.CodexUserAgent}}
	setAccount(h, acct)
	return upstream.Get(ctx, c.env.Client, url, h, maxBody)
}

// post with an empty ua sends no User-Agent, as the Codex CLI's login does.
func (c *Codex) post(ctx context.Context, url, contentType string, body []byte, ua string) (int, []byte, error) {
	return upstream.Post(ctx, c.env.Client, url, http.Header{
		"Content-Type": {contentType},
		"User-Agent":   {ua},
	}, body, maxBody)
}
