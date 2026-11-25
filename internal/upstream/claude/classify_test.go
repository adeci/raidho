package claude

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

func apiError(typ, message string) string {
	return `{"type":"error","error":{"type":"` + typ + `","message":"` + message + `"},"request_id":"req_011"}`
}

// windowRejected is a 429 for a spent shared window as the API sends it to
// subscribers: no retry-after, and x-should-retry true.
func windowRejected(kv ...string) http.Header {
	return headers(append([]string{
		"anthropic-ratelimit-unified-status", "rejected",
		"anthropic-ratelimit-unified-representative-claim", "five_hour",
		"anthropic-ratelimit-unified-5h-status", "rejected",
		"anthropic-ratelimit-unified-5h-utilization", "1.0",
		"anthropic-ratelimit-unified-5h-reset", unix(reset5h),
		"anthropic-ratelimit-unified-7d-status", "allowed",
		"anthropic-ratelimit-unified-7d-utilization", "0.41",
		"anthropic-ratelimit-unified-7d-reset", unix(reset7d),
		"anthropic-ratelimit-unified-overage-status", "rejected",
		"anthropic-ratelimit-unified-overage-disabled-reason", "org_level_disabled",
		"x-should-retry", "true",
	}, kv...)...)
}

func TestClassify(t *testing.T) {
	resetOI := t0.Add(6 * 24 * time.Hour)
	billing := t0.Add(20 * 24 * time.Hour)
	rateLimit := apiError("rate_limit_error", "This request would exceed your account's rate limit. Please try again later.")
	tests := []struct {
		name   string
		status int
		h      http.Header
		body   string
		want   upstream.Outcome
		drift  string
	}{
		{"expired token", 401, nil, apiError("authentication_error", "OAuth token has expired."), upstream.Outcome{Action: upstream.AuthRejected}, ""},
		{"revoked token", 403, nil, apiError("permission_error", "OAuth token has been revoked."), upstream.Outcome{Action: upstream.AuthRejected}, ""},
		{"OAuth disabled for the organization", 403, nil, apiError("permission_error", "OAuth authentication is currently not allowed for this organization."), upstream.Outcome{Action: upstream.Return}, "claude_org_disabled"},
		{"third-party traffic", 400, nil, apiError("invalid_request_error", "Third-party apps now draw from your extra usage, not your plan limits."), upstream.Outcome{Action: upstream.Return}, "claude_third_party_400"},
		{"bad request", 400, nil, apiError("invalid_request_error", "messages: at least one message is required"), upstream.Outcome{Action: upstream.Return}, ""},
		{"unknown model", 404, nil, apiError("not_found_error", "model: claude-nope"), upstream.Outcome{Action: upstream.Return}, ""},
		{"too large", 413, nil, apiError("request_too_large", "Request exceeds the maximum allowed number of bytes."), upstream.Outcome{Action: upstream.Return}, ""},

		{"5h window rejected: unified reset", 429, windowRejected("anthropic-ratelimit-unified-reset", unix(reset5h.Add(time.Minute))), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: reset5h.Add(time.Minute)}, ""},
		{"5h window rejected: its own reset", 429, windowRejected(), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: reset5h}, ""},
		{"7d window rejected", 429, headers(
			"anthropic-ratelimit-unified-status", "rejected",
			"anthropic-ratelimit-unified-7d-status", "rejected",
			"anthropic-ratelimit-unified-7d-reset", unix(reset7d),
		), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: reset7d}, ""},
		{"window rejected, a billing boundary as unified reset", 429, windowRejected("anthropic-ratelimit-unified-reset", unix(billing)), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: reset5h}, ""},
		{"window rejected without resets: retry-after", 429, headers("anthropic-ratelimit-unified-5h-status", "rejected", "retry-after", "120"), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: t0.Add(2 * time.Minute)}, ""},
		{"window rejected, no time at all: 30 min", 429, headers("anthropic-ratelimit-unified-5h-status", "rejected"), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: t0.Add(30 * time.Minute)}, ""},
		{"window rejected wins over x-should-retry false", 429, windowRejected("x-should-retry", "false"), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: reset5h}, ""},
		{"window rejected wins over a request-scoped message", 429, windowRejected(), apiError("rate_limit_error", "Usage credits are required to continue."), upstream.Outcome{Action: upstream.CoolAccount, Until: reset5h}, ""},

		{"family window rejected", 429, headers(
			"anthropic-ratelimit-unified-status", "rejected",
			"anthropic-ratelimit-unified-representative-claim", "seven_day_oi",
			"anthropic-ratelimit-unified-reset", unix(resetOI),
			"anthropic-ratelimit-unified-5h-status", "allowed",
			"anthropic-ratelimit-unified-7d-status", "allowed",
			"anthropic-ratelimit-unified-7d_oi-status", "rejected",
			"anthropic-ratelimit-unified-7d_oi-utilization", "1.0",
			"anthropic-ratelimit-unified-7d_oi-reset", unix(resetOI),
			"anthropic-ratelimit-unified-overage-status", "rejected",
		), rateLimit, upstream.Outcome{Action: upstream.CoolModel, Until: resetOI}, ""},
		{"unified rejected by a family claim", 429, headers(
			"anthropic-ratelimit-unified-status", "rejected",
			"anthropic-ratelimit-unified-representative-claim", "seven_day_opus",
			"anthropic-ratelimit-unified-reset", unix(reset7d),
		), rateLimit, upstream.Outcome{Action: upstream.CoolModel, Until: reset7d}, ""},
		{"unified rejected by the overage claim", 429, headers(
			"anthropic-ratelimit-unified-status", "rejected",
			"anthropic-ratelimit-unified-representative-claim", "overage",
			"anthropic-ratelimit-unified-reset", unix(billing),
			"anthropic-ratelimit-unified-overage-status", "rejected",
		), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: t0.Add(30 * time.Minute)}, ""},
		{"unified rejected by short 5h claim", 429, headers(
			"anthropic-ratelimit-unified-status", "rejected",
			"anthropic-ratelimit-unified-representative-claim", "5h",
			"anthropic-ratelimit-unified-5h-reset", unix(reset5h),
		), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: reset5h}, ""},
		{"unified rejected by short 7d claim", 429, headers(
			"anthropic-ratelimit-unified-status", "rejected",
			"anthropic-ratelimit-unified-representative-claim", "7d",
			"anthropic-ratelimit-unified-7d-reset", unix(reset7d),
		), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: reset7d}, ""},
		{"unified rejected by a shared claim", 429, headers(
			"anthropic-ratelimit-unified-status", "rejected",
			"anthropic-ratelimit-unified-representative-claim", "seven_day",
			"anthropic-ratelimit-unified-7d-reset", unix(reset7d),
		), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: reset7d}, ""},

		{"fast mode refused", 429, okHeaders(), apiError("rate_limit_error", "Fast request rejected: fast mode is unavailable right now."), upstream.Outcome{Action: upstream.Return}, ""},
		{"credits required", 429, okHeaders(), apiError("rate_limit_error", "Usage credits are required for this request."), upstream.Outcome{Action: upstream.Return}, ""},
		{"throttled with retry-after, nothing rejected", 429, func() http.Header { h := okHeaders(); h.Set("retry-after", "30"); return h }(), apiError("rate_limit_error", "This request would exceed the requests per minute rate limit. Please try again later."), upstream.Outcome{Action: upstream.CoolAccount, Until: t0.Add(30 * time.Second)}, ""},
		{"nothing rejected, x-should-retry false", 429, func() http.Header { h := okHeaders(); h.Set("x-should-retry", "false"); return h }(), rateLimit, upstream.Outcome{Action: upstream.Return}, ""},
		// Anthropic's answer to a request that is not shaped like Claude Code.
		{"429 without unified headers", 429, headers("x-should-retry", "true"), apiError("rate_limit_error", "Error"), upstream.Outcome{Action: upstream.Return}, "claude_429_without_unified"},
		{"429 without unified headers, retry-after", 429, headers("retry-after", "20"), rateLimit, upstream.Outcome{Action: upstream.CoolAccount, Until: t0.Add(20 * time.Second)}, "claude_429_without_unified"},

		{"overloaded", 529, nil, apiError("overloaded_error", "Overloaded"), upstream.Outcome{Action: upstream.Overloaded}, ""},
		{"unavailable", 503, nil, "upstream connect error", upstream.Outcome{Action: upstream.Overloaded}, ""},
		{"server error", 500, nil, apiError("api_error", "Internal server error"), upstream.Outcome{Action: upstream.Transient}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newFixture("", "")
			h := tt.h
			if h == nil {
				h = http.Header{}
			}
			got := c.Classify(tt.status, h, []byte(tt.body), t0)
			if got.Action != tt.want.Action || !got.Until.Equal(tt.want.Until) {
				t.Errorf("Classify = %v until %v, want %v until %v", got.Action, got.Until, tt.want.Action, tt.want.Until)
			}
			var want []string
			if tt.drift != "" {
				want = []string{tt.drift}
			}
			if !slices.Equal(c.drift, want) {
				t.Errorf("drift %v, want %v", c.drift, want)
			}
		})
	}
}
