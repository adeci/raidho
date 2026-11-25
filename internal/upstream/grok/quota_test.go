package grok

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// tier is the plan name the settings carry; empty means they answer 404.
var tier string

// billingServer answers ?format=credits with credits and the bare billing
// path with monthly, an empty payload with a 500. It records the queries.
func billingServer(t *testing.T, credits, monthly string) (*httptest.Server, *[]string) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/settings" {
			if tier == "" {
				http.NotFound(w, r)
				return
			}
			io.WriteString(w, `{"subscription_tier_display":"`+tier+`","default_model":"grok-4.7"}`)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/v1/billing" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		for name, want := range map[string]string{"Authorization": "Bearer at_1", "Accept": "application/json", "X-Xai-Token-Auth": ""} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("%s: %q, want %q", name, got, want)
			}
		}
		queries = append(queries, r.URL.RawQuery)
		body := monthly
		if r.URL.RawQuery == "format=credits" {
			body = credits
		}
		if body == "" {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func TestQuotaHeaders(t *testing.T) {
	h := http.Header{
		"X-Ratelimit-Limit-Requests":     {"480"},
		"X-Ratelimit-Remaining-Requests": {"479"},
		"X-Ratelimit-Limit-Tokens":       {"2000000"},
		"X-Ratelimit-Remaining-Tokens":   {"1999696"},
	}
	if q := newTest("", "").Quota(h, testNow); q != nil {
		t.Errorf("quota %+v from rate limit headers", q)
	}
}

// testdata/billing-credits.json and billing.json are the billing endpoint's
// answers for a SuperGrok account, recorded 2026-11-23.
func TestFetchQuota(t *testing.T) {
	tier = "SuperGrok"
	t.Cleanup(func() { tier = "" })
	srv, queries := billingServer(t, string(fixture(t, "billing-credits.json")), string(fixture(t, "billing.json")))
	q, err := newTest(srv.URL, "").FetchQuota(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	want := &upstream.Quota{
		Plan:       "SuperGrok",
		ObservedAt: testNow,
		Windows:    []upstream.Window{{Name: "7d", Used: 0.04, ResetsAt: time.Date(2026, 11, 27, 18, 15, 47, 337e6, time.UTC), Shared: true}},
		Notes:      map[string]string{"Api": "3% of 7d", "GrokBot": "1% of 7d"},
	}
	if !equalQuota(q, want) {
		t.Errorf("got %+v, want %+v", q, want)
	}
	// Unified billing has the monthly payload read too; a zero limit there
	// is no quota.
	if !slices.Equal(*queries, []string{"format=credits", ""}) {
		t.Errorf("queries %q", *queries)
	}
	if !q.Headroom() || !q.ExhaustedUntil(testNow).IsZero() {
		t.Error("4% used left no headroom")
	}
}

func TestFetchQuotaShapes(t *testing.T) {
	const (
		week   = `"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-11-19T11:11:10.769917+00:00","end":"2026-11-26T11:11:10.769917+00:00"}`
		ended  = `"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-11-12T11:11:10.769917+00:00","end":"2026-11-19T11:11:10.769917+00:00"}`
		month  = `"billingPeriodStart":"2026-11-01T00:00:00+00:00","billingPeriodEnd":"2026-12-01T00:00:00+00:00"`
		fresh  = `{"config":{` + week + `,"onDemandCap":{"val":0},"onDemandUsed":{"val":0},"isUnifiedBillingUser":true}}`
		noQuot = `{"config":{"monthlyLimit":{"val":0},"used":{"val":0},"onDemandCap":{"val":0},` + month + `}}`
	)
	weekEnd := time.Date(2026, 11, 26, 11, 11, 10, 769917000, time.UTC)
	monthEnd := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name             string
		credits, monthly string
		queries          int
		windows          []upstream.Window
		notes            map[string]string
		exhausted        time.Time
	}{
		{
			name:    "weekly billing",
			credits: `{"config":{` + week + `,"creditUsagePercent":18,"productUsage":[{"product":"GrokBuild","usagePercent":16},{"product":"Api","usagePercent":2}]}}`,
			queries: 1,
			windows: []upstream.Window{{Name: "7d", Used: 0.18, ResetsAt: weekEnd, Shared: true}},
			notes:   map[string]string{"GrokBuild": "16% of 7d", "Api": "2% of 7d"},
		},
		{
			name:    "unified, monthly included quota",
			credits: fresh,
			monthly: `{"config":{"monthlyLimit":{"val":15000},"used":{"val":10548},"onDemandCap":{"val":0},` + month + `,"history":[]}}`,
			queries: 2,
			windows: []upstream.Window{{Name: "month", Used: 10548.0 / 15000, ResetsAt: monthEnd, Shared: true}},
		},
		{
			name:    "unified, amounts as strings",
			credits: fresh,
			monthly: `{"config":{"monthlyLimit":{"val":"15000"},"used":{"val":"3000"},` + month + `}}`,
			queries: 2,
			windows: []upstream.Window{{Name: "month", Used: 0.2, ResetsAt: monthEnd, Shared: true}},
		},
		{
			name:    "unified, no monthly quota",
			credits: fresh,
			monthly: noQuot,
			queries: 2,
			windows: []upstream.Window{{Name: "7d", ResetsAt: weekEnd, Shared: true}},
		},
		{
			name:    "unified, monthly counter over its limit beside fresh credits",
			credits: fresh,
			monthly: `{"config":{"monthlyLimit":{"val":9516},"used":{"val":9624},` + month + `}}`,
			queries: 2,
			windows: []upstream.Window{{Name: "month", Used: 9624.0 / 9516, ResetsAt: monthEnd}},
		},
		{
			name:      "credits spent, on-demand cap with room still cools included quota",
			credits:   `{"config":{` + week + `,"creditUsagePercent":100,"onDemandCap":{"val":50},"onDemandUsed":{"val":10}}}`,
			queries:   1,
			windows:   []upstream.Window{{Name: "7d", Used: 1, ResetsAt: weekEnd, Shared: true}, {Name: "on_demand", Used: 0.2}},
			exhausted: weekEnd,
		},
		{
			name:      "credits and on-demand cap spent",
			credits:   `{"config":{` + week + `,"creditUsagePercent":100,"onDemandCap":{"val":50},"onDemandUsed":{"val":50}}}`,
			queries:   1,
			windows:   []upstream.Window{{Name: "7d", Used: 1, ResetsAt: weekEnd, Shared: true}, {Name: "on_demand", Used: 1}},
			exhausted: weekEnd,
		},
		{
			name:    "unified with zero monthlyLimit and omitted onDemandUsed",
			credits: `{"config":{` + week + `,"creditUsagePercent":12,"isUnifiedBillingUser":true}}`,
			monthly: `{"config":{"monthlyLimit":{"val":0},"used":{"val":0},"onDemandCap":{"val":50},` + month + `}}`,
			queries: 2,
			windows: []upstream.Window{{Name: "7d", Used: 0.12, ResetsAt: weekEnd, Shared: true}, {Name: "on_demand", Used: 0}},
		},
		{
			name:      "weekly credits burst over 100 percent",
			credits:   `{"config":{` + week + `,"creditUsagePercent":112}}`,
			queries:   1,
			windows:   []upstream.Window{{Name: "7d", Used: 1.12, ResetsAt: weekEnd, Shared: true}},
			exhausted: weekEnd,
		},
		{
			name:    "ended period without a percentage",
			credits: `{"config":{` + ended + `}}`,
			monthly: noQuot,
			queries: 2,
		},
		{
			name:    "both refused",
			queries: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, queries := billingServer(t, tc.credits, tc.monthly)
			q, err := newTest(srv.URL, "").FetchQuota(context.Background(), account)
			if len(*queries) != tc.queries {
				t.Errorf("queries %q", *queries)
			}
			if tc.windows == nil {
				if err == nil {
					t.Fatalf("quota %+v, want an error", q)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := &upstream.Quota{ObservedAt: testNow, Windows: tc.windows, Notes: tc.notes}
			if !equalQuota(q, want) {
				t.Errorf("got %+v\nwant %+v", q, want)
			}
			if got := q.ExhaustedUntil(testNow); !got.Equal(tc.exhausted) {
				t.Errorf("exhausted until %v, want %v", got, tc.exhausted)
			}
		})
	}
}
