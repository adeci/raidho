package codex

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

func TestClassify(t *testing.T) {
	resets := testNow.Add(3 * time.Hour)
	usageLimit := fmt.Sprintf(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"pro","resets_at":%d,"eligible_promo":null}}`, resets.Unix())
	cool := func(a upstream.Action, until time.Time) upstream.Outcome {
		return upstream.Outcome{Action: a, Until: until}
	}
	is := func(a upstream.Action) upstream.Outcome { return upstream.Outcome{Action: a} }
	cases := []struct {
		name   string
		status int
		header http.Header
		body   string
		want   upstream.Outcome
	}{
		{"usage limit", 429, nil, usageLimit, cool(upstream.CoolAccount, resets)},
		{"usage limit, later retry-after", 429, http.Header{"Retry-After": {"14400"}}, usageLimit, cool(upstream.CoolAccount, testNow.Add(4*time.Hour))},
		{"usage limit, earlier retry-after", 429, http.Header{"Retry-After": {"60"}}, usageLimit, cool(upstream.CoolAccount, resets)},
		{"usage limit, only retry-after", 429, http.Header{"Retry-After": {"600"}}, `{"error":{"type":"usage_limit_reached"}}`, cool(upstream.CoolAccount, testNow.Add(10*time.Minute))},
		{"usage limit, no reset", 429, nil, `{"error":{"type":"usage_limit_reached","plan_type":"plus"}}`, cool(upstream.CoolAccount, testNow.Add(30*time.Minute))},
		{"usage limit, past reset", 429, nil, `{"error":{"type":"usage_limit_reached","resets_at":1700000000}}`, cool(upstream.CoolAccount, testNow.Add(30*time.Minute))},
		{"usage limit as code", 429, nil, fmt.Sprintf(`{"error":{"code":"usage_limit_reached","resets_at":%d}}`, resets.Unix()), cool(upstream.CoolAccount, resets)},
		{"usage limit, shared family", 429, http.Header{"X-Codex-Active-Limit": {"codex"}}, usageLimit, cool(upstream.CoolAccount, resets)},
		{"usage limit, model family", 429, http.Header{"X-Codex-Active-Limit": {"codex_other"}}, usageLimit, cool(upstream.CoolModel, resets)},
		{"usage not included", 429, nil, `{"error":{"type":"usage_not_included","message":"To use Codex with your ChatGPT plan, upgrade to Plus"}}`, cool(upstream.CoolAccount, testNow.Add(30*time.Minute))},
		{"model not on plan", 400, nil, `{"detail":"The 'gpt-6-astra' model is not supported when using Codex with a ChatGPT account."}`, cool(upstream.CoolModel, testNow.Add(time.Hour))},
		{"other detail", 400, nil, `{"detail":"Bad Request"}`, is(upstream.Return)},
		{"unsupported parameter", 400, nil, `{"error":{"message":"Unsupported parameter: max_output_tokens","type":"invalid_request_error","param":"max_output_tokens","code":"unsupported_parameter"}}`, is(upstream.Return)},
		{"context too long", 400, nil, `{"error":{"message":"Your input exceeds the context window of this model.","type":"invalid_request_error","code":"context_length_exceeded"}}`, is(upstream.Return)},
		{"cyber policy", 400, nil, `{"error":{"code":"cyber_policy","message":"This request has been flagged for possible cybersecurity risk."}}`, is(upstream.Return)},
		{"unauthorized", 401, nil, `{"error":{"message":"Provided authentication token is expired. Please try signing in again.","type":null,"code":"token_expired","param":null}}`, is(upstream.AuthRejected)},
		{"forbidden", 403, nil, `{"detail":"Forbidden"}`, is(upstream.AuthRejected)},
		{"policy refusal", 403, nil, `{"error":{"code":"misalignment_policy_violation","message":"This request was blocked."}}`, is(upstream.Return)},
		{"cloudflare block", 403, nil, `<!DOCTYPE html><html><head><title>Attention Required! | Cloudflare</title></head><body><h1>Sorry, you have been blocked</h1></body></html>`, is(upstream.Transient)},
		{"overloaded", 503, nil, `{"error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}`, is(upstream.Overloaded)},
		{"slow down", 503, nil, `{"error":{"code":"slow_down"}}`, is(upstream.Overloaded)},
		{"overloaded 429", 429, nil, `{"error":{"type":"server_is_overloaded"}}`, is(upstream.Overloaded)},
		{"slow down 429 with retry-after", 429, http.Header{"Retry-After": {"30"}}, `{"error":{"type":"rate_limit_error","code":"slow_down"}}`, is(upstream.Overloaded)},
		{"unavailable", 503, nil, `upstream connect error`, is(upstream.Overloaded)},
		{"rate limited with retry-after", 429, http.Header{"Retry-After": {"20"}}, `{"error":{"code":"rate_limit_exceeded","message":"Rate limit reached. Please try again in 20s."}}`, cool(upstream.CoolAccount, testNow.Add(20*time.Second))},
		{"rate limited", 429, nil, `{"error":{"code":"rate_limit_exceeded"}}`, is(upstream.Return)},
		{"server error", 500, nil, `{"error":{"message":"An error occurred while processing your request."}}`, is(upstream.Transient)},
		{"bad gateway", 502, nil, `<html><body>502 Bad Gateway</body></html>`, is(upstream.Transient)},
		{"not found", 404, nil, `{"detail":"Not Found"}`, is(upstream.Return)},
		{"too large", 413, nil, ``, is(upstream.Return)},
	}
	c := newTest("", "")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := c.Classify(tc.status, tc.header, []byte(tc.body), testNow)
			if got.Action != tc.want.Action || !got.Until.Equal(tc.want.Until) {
				t.Errorf("got %v until %v, want %v until %v", got.Action, got.Until, tc.want.Action, tc.want.Until)
			}
		})
	}
}
