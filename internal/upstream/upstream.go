package upstream

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

type Format string

const (
	Messages  Format = "messages"
	Responses Format = "responses"
	Chat      Format = "chat"
)

type Route string

const (
	RouteMessages    Route = "messages"     // POST /v1/messages
	RouteCountTokens Route = "count_tokens" // POST /v1/messages/count_tokens
	RouteResponses   Route = "responses"    // POST /v1/responses
	RouteChat        Route = "chat"         // POST /v1/chat/completions
)

func (r Route) Format() Format {
	switch r {
	case RouteResponses:
		return Responses
	case RouteChat:
		return Chat
	default:
		return Messages
	}
}

type Kind string

const (
	KindClaude Kind = "claude"
	KindCodex  Kind = "codex"
	KindGrok   Kind = "grok"
	KindStatic Kind = "static"
)

// AnthropicVersion is the anthropic-version the router sends on its own calls
// to Anthropic-style APIs, and to Anthropic when a client sent none.
const AnthropicVersion = "2023-06-01"

type Env struct {
	// Client is used for the upstream's control calls (OAuth, quota and
	// model lists); it decompresses responses and follows redirects,
	// stripping auth headers across hosts or schemes.
	Client *http.Client
	Now    func() time.Time
	Log    *slog.Logger
	// Drift counts a sign that an upstream changed its protocol, e.g.
	// "claude_429_without_unified". It is exported as a metric and alerted on.
	Drift func(signal string)
}

// Prepare and Admit must not modify a Request: the router reuses it across
// attempts.
type Request struct {
	Route Route
	// Path is the canonical path, e.g. /v1/messages even when the client
	// called /messages. Query is the client's raw query.
	Path  string
	Query string
	// Header has the client's credentials, hop-by-hop headers,
	// accept-encoding, cookie and x-forwarded-* removed.
	Header http.Header
	Body   []byte
	// Model is the id as this upstream lists it, without a static
	// upstream's "<name>/" prefix.
	Model  string
	Stream bool
}

type Credentials struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	// AccountID is the upstream's own id for the account, e.g. the ChatGPT
	// account id.
	AccountID string
}

// Account is never nil. For a static upstream ID is 0 and Credentials are
// empty.
type Account struct {
	ID    int64
	Alias string
	Credentials
}

// Rates are USD per million tokens.
type Rates struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

// Tier rates apply to the whole request once the prompt, counting cache reads
// and writes, exceeds Size tokens.
type Tier struct {
	Size int64 `json:"size"`
	Rates
}

type Model struct {
	ID          string
	DisplayName string
	// The limits and release time are zero when the upstream does not report
	// them.
	ContextWindow   int64
	MaxOutputTokens int64
	Released        time.Time
	// Hidden models are served but kept out of the upstream's own picker.
	// The router routes them and does not list them.
	Hidden bool
	// Reasoning, Images (image input), Rates and Tiers are nil when the
	// upstream's list does not state them.
	Reasoning *bool
	Images    *bool
	Rates     *Rates
	Tiers     []Tier
}

// PriceFree as a price provider means the traffic costs nothing.
const PriceFree = "free"

type Upstream interface {
	Name() string
	Kind() Kind
	Formats() []Format
	// PriceProvider is a models.dev provider id or PriceFree. When it is
	// empty, or the provider lacks a model, the price is the one the
	// upstream lists itself, if any.
	PriceProvider() string
	Models(ctx context.Context, acct *Account) ([]Model, error)
	// Admit runs before any account is touched. An error is answered with
	// 403 and its text is shown to the client.
	Admit(r *Request) error
	Prepare(ctx context.Context, r *Request, acct *Account) (*http.Request, error)
	// Classify gets a non-2xx response. body is at most its first 1 MiB.
	Classify(status int, h http.Header, body []byte, now time.Time) Outcome
	// Quota is called on every response and returns nil when it carries no
	// quota headers.
	Quota(h http.Header, now time.Time) *Quota
}

type OAuth interface {
	Upstream
	LoginStart(ctx context.Context) (*Login, error)
	// LoginFinish gets what the admin pasted as code. For a device-code
	// login code is empty and LoginFinish waits for approval until ctx ends.
	LoginFinish(ctx context.Context, l *Login, code string) (*Enrollment, error)
	// Refresh must send no scope and must return the old refresh token if
	// the issuer did not rotate it. Only an *OAuthError marks the account
	// auth_error. Any other error leaves the account alone.
	Refresh(ctx context.Context, c Credentials) (Credentials, error)
	FetchQuota(ctx context.Context, acct *Account) (*Quota, error)
}

type Login struct {
	// URL is the authorize URL for paste-back, or the verification page for
	// a device code.
	URL string
	// UserCode is empty for paste-back.
	UserCode string
	// State is private to the kind and never shown.
	State string
	// ExpiresAt is when this login expires, or zero if unspecified.
	ExpiresAt time.Time
}

type Enrollment struct {
	Credentials
	// Label is the account's e-mail or login name. Only the admin sees it.
	Label string
	Plan  string
}

// OAuthError is a token endpoint's error response as RFC 6749 section 5.2
// defines it.
type OAuthError struct {
	Code        string
	Description string
}

func (e *OAuthError) Error() string {
	if e.Description == "" {
		return "oauth error: " + e.Code
	}
	return fmt.Sprintf("oauth error: %s: %s", e.Code, e.Description)
}
