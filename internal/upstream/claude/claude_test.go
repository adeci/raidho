package claude

import (
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

var t0 = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

type fixture struct {
	*Claude
	now   time.Time
	drift []string
}

func newFixture(apiURL, authURL string) *fixture {
	f := &fixture{now: t0}
	f.Claude = New(upstream.Env{
		Client: &http.Client{},
		Now:    func() time.Time { return f.now },
		Log:    slog.New(slog.DiscardHandler),
		Drift:  func(signal string) { f.drift = append(f.drift, signal) },
	}, apiURL, authURL)
	return f
}

func TestNewURLs(t *testing.T) {
	c := newFixture("", "")
	if c.apiURL != "https://api.anthropic.com" || c.tokenURL != "https://platform.claude.com/v1/oauth/token" || c.authorizeURL != "https://claude.com/cai/oauth/authorize" {
		t.Errorf("defaults: api %q token %q authorize %q", c.apiURL, c.tokenURL, c.authorizeURL)
	}
	c = newFixture("http://api.test/", "http://auth.test/")
	if c.apiURL != "http://api.test" || c.tokenURL != "http://auth.test/v1/oauth/token" || c.authorizeURL != "http://auth.test/oauth/authorize" {
		t.Errorf("overrides: api %q token %q authorize %q", c.apiURL, c.tokenURL, c.authorizeURL)
	}
	if c.Name() != "claude" || c.Kind() != upstream.KindClaude || c.PriceProvider() != "anthropic" ||
		len(c.Formats()) != 1 || c.Formats()[0] != upstream.Messages {
		t.Errorf("identity: %s %s %s %v", c.Name(), c.Kind(), c.PriceProvider(), c.Formats())
	}
}
