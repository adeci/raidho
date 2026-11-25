package grok

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

const (
	defaultAPIURL  = "https://api.x.ai"
	defaultAuthURL = "https://auth.x.ai"
	// defaultBillingURL is the Grok CLI's billing proxy, apart from the API.
	defaultBillingURL = "https://cli-chat-proxy.grok.com"
	discoveryTTL      = time.Hour
)

// maxBody caps the responses to calls the router makes itself.
const maxBody = 1 << 20

type Grok struct {
	env        upstream.Env
	apiURL     string
	authURL    string
	billingURL string

	mu            sync.Mutex
	tokenURL      string
	tokenURLUntil time.Time

	sleep func(context.Context, time.Duration) error // test hook; nil uses a real timer
}

var _ upstream.OAuth = (*Grok)(nil)

// New takes empty URLs as the defaults. An API URL replaces the billing host
// too, so that one mock serves both.
func New(env upstream.Env, apiURL, authURL string) *Grok {
	return &Grok{
		env:        env,
		apiURL:     strings.TrimRight(cmp.Or(apiURL, defaultAPIURL), "/"),
		authURL:    strings.TrimRight(cmp.Or(authURL, defaultAuthURL), "/"),
		billingURL: strings.TrimRight(cmp.Or(apiURL, defaultBillingURL), "/"),
	}
}

func (*Grok) Name() string                  { return "grok" }
func (*Grok) Kind() upstream.Kind           { return upstream.KindGrok }
func (*Grok) Formats() []upstream.Format    { return []upstream.Format{upstream.Responses} }
func (*Grok) PriceProvider() string         { return "xai" }
func (*Grok) Admit(*upstream.Request) error { return nil }

func bearer(token string) http.Header {
	return http.Header{"Accept": {"application/json"}, "Authorization": {"Bearer " + token}}
}

func (g *Grok) get(ctx context.Context, target string, h http.Header) ([]byte, error) {
	return upstream.Get(ctx, g.env.Client, target, h, maxBody)
}

// postForm sends an OAuth request the way omp and pi do.
func (g *Grok) postForm(ctx context.Context, target string, form url.Values) (int, []byte, error) {
	return upstream.Post(ctx, g.env.Client, target, http.Header{
		"Accept":       {"application/json"},
		"Content-Type": {"application/x-www-form-urlencoded"},
	}, []byte(form.Encode()), maxBody)
}
