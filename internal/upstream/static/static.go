package static

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

const (
	AuthBearer = "bearer"
	AuthAPIKey = "x-api-key"
	AuthNone   = "none"
)

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type Config struct {
	Name    string
	BaseURL string
	Auth    string
	APIKey  string
	Formats []upstream.Format
	// PriceProvider is a models.dev provider id or upstream.PriceFree. Empty
	// leaves the prices the upstream lists itself.
	PriceProvider string
}

// Validate also normalizes c.
func (c *Config) Validate() error {
	if !validName.MatchString(c.Name) {
		return fmt.Errorf("upstream name %q: use 1-64 lower-case letters, digits, '.', '_' or '-'", c.Name)
	}
	if slices.Contains([]upstream.Kind{upstream.KindClaude, upstream.KindCodex, upstream.KindGrok}, upstream.Kind(c.Name)) {
		return fmt.Errorf("upstream name %q is reserved", c.Name)
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || strings.Contains(c.BaseURL, "#") {
		return fmt.Errorf("base URL %q: want http(s)://host[:port][/path]", c.BaseURL)
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	switch c.Auth {
	case AuthBearer, AuthAPIKey:
		if c.APIKey == "" {
			return fmt.Errorf("auth %s needs a key", c.Auth)
		}
	case AuthNone:
		c.APIKey = ""
	default:
		return fmt.Errorf("auth %q: want bearer, x-api-key or none", c.Auth)
	}
	if len(c.Formats) == 0 {
		return errors.New("list at least one format: messages, responses, chat")
	}
	for _, f := range c.Formats {
		if f != upstream.Messages && f != upstream.Responses && f != upstream.Chat {
			return fmt.Errorf("format %q: want messages, responses or chat", f)
		}
	}
	slices.Sort(c.Formats)
	c.Formats = slices.Compact(c.Formats)
	c.PriceProvider = strings.ToLower(strings.TrimSpace(c.PriceProvider))
	return nil
}

type Static struct {
	cfg    Config
	client *http.Client
}

// New takes a validated config.
func New(cfg Config, env upstream.Env) *Static {
	return &Static{cfg: cfg, client: env.Client}
}

func (s *Static) Config() Config                { return s.cfg }
func (s *Static) Name() string                  { return s.cfg.Name }
func (s *Static) Kind() upstream.Kind           { return upstream.KindStatic }
func (s *Static) Formats() []upstream.Format    { return s.cfg.Formats }
func (s *Static) PriceProvider() string         { return s.cfg.PriceProvider }
func (s *Static) Admit(*upstream.Request) error { return nil }

func (s *Static) Quota(http.Header, time.Time) *upstream.Quota { return nil }

// maxModelsBody caps the model list response read from a static upstream.
const maxModelsBody = 16 << 20

// Classify passes 403 through to the client: on a static upstream a 403 is
// typically a content-policy, WAF, or per-model permission refusal, not an
// invalid API key. Only 401 triggers AuthRejected.
func (s *Static) Classify(status int, h http.Header, body []byte, now time.Time) upstream.Outcome {
	if status == http.StatusForbidden {
		return upstream.Outcome{Action: upstream.Return}
	}
	return upstream.Classify(status, h, body, now)
}

// endpointURL joins s.cfg.BaseURL with a canonical "/v1/..." path. If BaseURL's
// path ends with a version segment (e.g. "/v1", "/api/v1", "/api/paas/v4"), or
// carries an interior version segment whose trailing segment is not "anthropic"
// (e.g. Gemini's "/v1beta/openai", Cloudflare AI Gateway's
// ".../v1/{acct}/{gw}/openai" and ".../v1/{acct}/{gw}/compat"), the leading
// "/v1" is dropped from path. Gateway paths ending in "/anthropic" (e.g.
// Cloudflare AI Gateway ".../v1/{acct}/{gw}/anthropic") keep "/v1" so Messages
// hits ".../anthropic/v1/messages".
func (s *Static) endpointURL(path string) string {
	if u, err := url.Parse(s.cfg.BaseURL); err == nil && hasVersionPath(u.Path) {
		path = strings.TrimPrefix(path, "/v1")
	}
	return s.cfg.BaseURL + path
}

func hasVersionPath(p string) bool {
	p = strings.Trim(p, "/")
	if p == "" {
		return false
	}
	segs := strings.Split(p, "/")
	last := segs[len(segs)-1]
	if isVersionSegment(last) {
		return true
	}
	if strings.EqualFold(last, "anthropic") {
		return false
	}
	for _, seg := range segs[:len(segs)-1] {
		if isVersionSegment(seg) {
			return true
		}
	}
	return false
}

func isVersionSegment(seg string) bool {
	if len(seg) < 2 || (seg[0] != 'v' && seg[0] != 'V') || seg[1] < '0' || seg[1] > '9' {
		return false
	}
	i := 2
	for i < len(seg) && seg[i] >= '0' && seg[i] <= '9' {
		i++
	}
	for i < len(seg) && ((seg[i] >= 'a' && seg[i] <= 'z') || (seg[i] >= 'A' && seg[i] <= 'Z')) {
		i++
	}
	return i == len(seg)
}

func (s *Static) Prepare(ctx context.Context, r *upstream.Request, _ *upstream.Account) (*http.Request, error) {
	body, err := upstream.EditJSON(r.Body, func(f map[string]json.RawMessage) error {
		model, err := json.Marshal(r.Model)
		if err != nil {
			return err
		}
		f["model"] = model
		if r.Route == upstream.RouteChat && r.Stream {
			// Streamed Chat reports usage only when asked.
			return includeUsage(f)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	target := s.endpointURL(r.Path)
	if r.Query != "" {
		target += "?" + r.Query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	s.authorize(req.Header)
	if r.Route.Format() == upstream.Messages && req.Header.Get("Anthropic-Version") == "" {
		req.Header.Set("Anthropic-Version", upstream.AnthropicVersion)
	}
	return req, nil
}

func includeUsage(f map[string]json.RawMessage) error {
	opts := map[string]json.RawMessage{}
	if raw, ok := f["stream_options"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &opts) != nil {
			return nil // not an object: leave the client's value alone
		}
		if _, set := opts["include_usage"]; set {
			return nil
		}
	}
	opts["include_usage"] = json.RawMessage("true")
	raw, err := json.Marshal(opts)
	if err != nil {
		return err
	}
	f["stream_options"] = raw
	return nil
}

func (s *Static) authorize(h http.Header) {
	switch s.cfg.Auth {
	case AuthBearer:
		h.Set("Authorization", "Bearer "+s.cfg.APIKey)
	case AuthAPIKey:
		h.Set("X-Api-Key", s.cfg.APIKey)
	}
}

func (s *Static) Models(ctx context.Context, _ *upstream.Account) ([]upstream.Model, error) {
	var out []upstream.Model
	after := ""
	base := s.endpointURL("/v1/models")
	isAnthropic := slices.Contains(s.cfg.Formats, upstream.Messages) &&
		(s.cfg.Auth == AuthAPIKey || len(s.cfg.Formats) == 1)
	for range 50 {
		target := base
		q := url.Values{}
		if isAnthropic {
			q.Set("limit", "1000")
		}
		if after != "" {
			q.Set("after_id", after)
		}
		if len(q) > 0 {
			target += "?" + q.Encode()
		}
		page, err := s.modelsPage(ctx, target)
		if err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			id := m.text("id")
			if id == "" {
				continue
			}
			out = append(out, upstream.Model{
				ID:              id,
				DisplayName:     cmp.Or(m.text("display_name"), m.text("name")),
				ContextWindow:   m.number("context_window", "max_input_tokens", "context_length", "max_model_len"),
				MaxOutputTokens: m.number("max_output_tokens", "max_tokens", "max_output"),
				Released:        creation(m.top["created"], m.top["created_at"]),
				Reasoning:       m.flag("supports_reasoning"),
				Rates:           m.rates(),
			})
		}
		if !page.HasMore || page.LastID == "" || page.LastID == after {
			break
		}
		after = page.LastID
	}
	// Many servers put one constant, or the time of the request, in every
	// row: when multiple rows carry timestamps that all fall within a day,
	// treat them as synthetic rather than release dates.
	var first, last time.Time
	dated := 0
	for _, m := range out {
		if m.Released.IsZero() {
			continue
		}
		dated++
		if first.IsZero() || m.Released.Before(first) {
			first = m.Released
		}
		if m.Released.After(last) {
			last = m.Released
		}
	}
	if dated > 1 && last.Sub(first) <= 24*time.Hour {
		for i := range out {
			out[i].Released = time.Time{}
		}
	}
	return out, nil
}

// creation reads a row's creation time, Unix seconds as OpenAI sends it or
// RFC 3339 as Anthropic does, from the first value that holds one.
func creation(values ...json.RawMessage) time.Time {
	for _, v := range values {
		var secs float64
		if json.Unmarshal(v, &secs) == nil && secs > 0 {
			return time.Unix(int64(secs), 0).UTC()
		}
		var s string
		if json.Unmarshal(v, &s) == nil {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				return t.UTC()
			}
		}
	}
	return time.Time{}
}

type modelsPage struct {
	Data    []row  `json:"data"`
	HasMore bool   `json:"has_more"`
	LastID  string `json:"last_id"`
}

// row is one model as its server lists it. Servers name the same facts
// differently, and some put them in an object of the row, as unlid does in
// "unlid": inner holds non-null fields from those objects without overriding
// top-level keys.
type row struct {
	top, inner map[string]json.RawMessage
}

func isJSONNull(v json.RawMessage) bool {
	return len(v) == 0 || bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

func (r *row) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, &r.top); err != nil {
		return err
	}
	r.inner = map[string]json.RawMessage{}
	for _, key := range slices.Sorted(maps.Keys(r.top)) {
		if key == "pricing" {
			continue
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(r.top[key], &object) != nil {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(object)) {
			v := object[name]
			if isJSONNull(v) {
				continue
			}
			if _, taken := r.inner[name]; !taken {
				r.inner[name] = v
			}
		}
	}
	return nil
}

func (r *row) find(name string) json.RawMessage {
	if v, ok := r.top[name]; ok && !isJSONNull(v) {
		return v
	}
	return r.inner[name]
}

// text reads the row's own field only: an object in the row may name
// something else.
func (r *row) text(name string) string {
	var s string
	json.Unmarshal(r.top[name], &s)
	return s
}

// number is the first positive number among names.
func (r *row) number(names ...string) int64 {
	for _, name := range names {
		var n float64
		if json.Unmarshal(r.find(name), &n) == nil && n > 0 {
			return int64(n)
		}
	}
	return 0
}

func (r *row) flag(name string) *bool {
	var b *bool
	if json.Unmarshal(r.find(name), &b) != nil {
		return nil
	}
	return b
}

// rates reads a "pricing" object that states USD per million tokens.
func (r *row) rates() *upstream.Rates {
	var p struct {
		Input  *float64 `json:"input_usd_per_m"`
		Output *float64 `json:"output_usd_per_m"`
		Cached *float64 `json:"cached_input_usd_per_m"`
	}
	if json.Unmarshal(r.find("pricing"), &p) != nil || p.Input == nil || p.Output == nil {
		return nil
	}
	rates := &upstream.Rates{Input: *p.Input, Output: *p.Output, CacheRead: *p.Input, CacheWrite: *p.Input}
	if p.Cached != nil {
		rates.CacheRead = *p.Cached
	}
	return rates
}

func (s *Static) modelsPage(ctx context.Context, target string) (modelsPage, error) {
	h := http.Header{
		"Accept": {"application/json"},
		// Anthropic rejects a model list call without anthropic-version.
		"Anthropic-Version": {upstream.AnthropicVersion},
	}
	s.authorize(h)
	body, err := upstream.Get(ctx, s.client, target, h, maxModelsBody)
	if err != nil {
		return modelsPage{}, fmt.Errorf("list models of %s: %w", s.cfg.Name, err)
	}
	var page modelsPage
	if err := json.Unmarshal(body, &page); err != nil {
		return modelsPage{}, fmt.Errorf("list models of %s: %w", s.cfg.Name, err)
	}
	return page, nil
}
