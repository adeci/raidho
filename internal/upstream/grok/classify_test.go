package grok

import (
	"net/http"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// The bad key and missing model bodies were recorded from api.x.ai on
// 2026-11-23, the team id replaced. The credit texts are as omp and
// hermes-agent recorded them, in the same envelope.
func TestClassify(t *testing.T) {
	const (
		badKey      = `{"code":"invalid-argument","error":"Incorrect API key provided. You can obtain an API key from https://console.x.ai."}`
		noModel     = `{"code":"not-found","error":"The model grok-nope does not exist or your team 00000000-0000-0000-0000-000000000000 does not have access to it. If you believe this is a mistake, please contact support and quote your team ID and the model name."}`
		noCredits   = `{"error":"You have run out of credits or need a Grok subscription. Add credits at https://grok.com/?_s=usage or upgrade at https://grok.com/supergrok.","type":"personal-team-blocked:spending-limit"}`
		noResources = `{"code":"permission-denied","error":"You have either run out of available resources or do not have an active Grok subscription. Manage at https://grok.com"}`
	)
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
		{"rejected token", 400, nil, badKey, is(upstream.AuthRejected)},
		{"unauthorized", 401, nil, `{"code":"unauthenticated","error":"Unauthorized"}`, is(upstream.AuthRejected)},
		{"other bad request", 400, nil, `{"code":"invalid-argument","error":"Invalid request content."}`, is(upstream.Return)},
		{"model not on the account", 404, nil, noModel, cool(upstream.CoolModel, testNow.Add(time.Hour))},
		{"other not found", 404, nil, `{"code":"not-found","error":"Response not found."}`, is(upstream.Return)},
		{"out of credits", 403, nil, noCredits, cool(upstream.CoolAccount, testNow.Add(30*time.Minute))},
		{"out of resources", 403, nil, noResources, cool(upstream.CoolAccount, testNow.Add(30*time.Minute))},
		{"spending limit, later retry-after", 429, http.Header{"Retry-After": {"7200"}}, noCredits, cool(upstream.CoolAccount, testNow.Add(2*time.Hour))},
		{"spending limit, earlier retry-after", 429, http.Header{"Retry-After": {"60"}}, noCredits, cool(upstream.CoolAccount, testNow.Add(30*time.Minute))},
		{"other refusal", 403, nil, `{"code":"permission-denied","error":"The caller does not have permission to execute the specified operation for grok-4.3"}`, is(upstream.Return)},
		{"proxy page", 403, nil, `<html><title>Attention Required! | Cloudflare</title></html>`, is(upstream.Return)},
		{"rate limited with retry-after", 429, http.Header{"Retry-After": {"20"}}, `{"code":"resource-exhausted","error":"Too many requests"}`, cool(upstream.CoolAccount, testNow.Add(20*time.Second))},
		{"rate limited", 429, nil, `{"code":"resource-exhausted","error":"Too many requests"}`, is(upstream.Return)},
		{"unavailable", 503, nil, `upstream connect error`, is(upstream.Overloaded)},
		{"server error", 500, nil, `{"code":"internal","error":"Internal error"}`, is(upstream.Transient)},
		{"too large", 413, nil, ``, is(upstream.Return)},
	}
	g := newTest("", "")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := g.Classify(tc.status, tc.header, []byte(tc.body), testNow)
			if got.Action != tc.want.Action || !got.Until.Equal(tc.want.Until) {
				t.Errorf("got %v until %v, want %v until %v", got.Action, got.Until, tc.want.Action, tc.want.Until)
			}
		})
	}
}
