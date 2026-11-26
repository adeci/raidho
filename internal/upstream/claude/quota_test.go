package claude

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

var (
	reset5h = t0.Add(3 * time.Hour)
	reset7d = t0.Add(4 * 24 * time.Hour)
	unix    = func(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
)

func headers(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

// okHeaders were captured live on 2026-10-20 from a Max account without
// extra usage.
func okHeaders() http.Header {
	return headers(
		"anthropic-ratelimit-unified-status", "allowed",
		"anthropic-ratelimit-unified-5h-status", "allowed",
		"anthropic-ratelimit-unified-7d-status", "allowed",
		"anthropic-ratelimit-unified-representative-claim", "five_hour",
		"anthropic-ratelimit-unified-reset", unix(reset5h),
		"anthropic-ratelimit-unified-5h-utilization", "0.06",
		"anthropic-ratelimit-unified-5h-reset", unix(reset5h),
		"anthropic-ratelimit-unified-7d-utilization", "0.04",
		"anthropic-ratelimit-unified-7d-reset", unix(reset7d),
		"anthropic-ratelimit-unified-overage-status", "rejected",
		"anthropic-ratelimit-unified-overage-disabled-reason", "org_level_disabled",
		"anthropic-ratelimit-unified-fallback-percentage", "0.5",
		"anthropic-organization-id", "org-uuid",
		"request-id", "req_011",
	)
}

func TestQuotaHeaders(t *testing.T) {
	q := newFixture("", "").Quota(okHeaders(), t0)
	want := &upstream.Quota{
		ObservedAt: t0,
		Windows: []upstream.Window{
			{Name: "5h", Used: 0.06, ResetsAt: reset5h, Shared: true, Status: "allowed"},
			{Name: "7d", Used: 0.04, ResetsAt: reset7d, Shared: true, Status: "allowed"},
		},
		Notes: map[string]string{
			"status":                  "allowed",
			"representative_claim":    "five_hour",
			"overage_status":          "rejected",
			"overage_disabled_reason": "org_level_disabled",
			"fallback_percentage":     "0.5",
		},
	}
	if !reflect.DeepEqual(q, want) {
		t.Errorf("quota\n got %+v\nwant %+v", q, want)
	}
	if !q.ExhaustedUntil(t0).IsZero() || !q.Headroom() {
		t.Error("a 6% window cools the account")
	}
}

func TestQuotaHeadersWindows(t *testing.T) {
	resetOI := t0.Add(6 * 24 * time.Hour)
	tests := []struct {
		name      string
		h         http.Header
		want      []upstream.Window
		exhausted time.Time
	}{
		{
			// A success while the account draws on extra usage: the shared
			// window is spent, so the account cools until it resets.
			"5h used up on a success",
			headers(
				"anthropic-ratelimit-unified-status", "rejected",
				"anthropic-ratelimit-unified-5h-status", "rejected",
				"anthropic-ratelimit-unified-5h-utilization", "1.02",
				"anthropic-ratelimit-unified-5h-reset", unix(reset5h),
				"anthropic-ratelimit-unified-7d-utilization", "0.5",
				"anthropic-ratelimit-unified-7d-reset", unix(reset7d),
				"anthropic-ratelimit-unified-overage-status", "allowed",
				"anthropic-ratelimit-unified-overage-utilization", "0.1",
			),
			[]upstream.Window{
				{Name: "5h", Used: 1.02, ResetsAt: reset5h, Shared: true, Status: "rejected"},
				{Name: "7d", Used: 0.5, ResetsAt: reset7d, Shared: true},
				{Name: "overage", Used: 0.1, Status: "allowed"},
			},
			reset5h,
		},
		{
			"both shared windows used up: the later reset",
			headers(
				"anthropic-ratelimit-unified-5h-utilization", "1.0",
				"anthropic-ratelimit-unified-5h-reset", unix(reset5h),
				"anthropic-ratelimit-unified-7d-utilization", "1.0",
				"anthropic-ratelimit-unified-7d-reset", unix(reset7d),
			),
			[]upstream.Window{
				{Name: "5h", Used: 1, ResetsAt: reset5h, Shared: true},
				{Name: "7d", Used: 1, ResetsAt: reset7d, Shared: true},
			},
			reset7d,
		},
		{
			// 7d_oi limits one model family (canonicalized to 7d_fable): shown, never cooling the account.
			"model-family window",
			headers(
				"anthropic-ratelimit-unified-7d-utilization", "0.3",
				"anthropic-ratelimit-unified-7d-reset", unix(reset7d),
				"anthropic-ratelimit-unified-7d_oi-status", "rejected",
				"anthropic-ratelimit-unified-7d_oi-utilization", "1.0",
				"anthropic-ratelimit-unified-7d_oi-reset", unix(resetOI),
			),
			[]upstream.Window{
				{Name: "7d", Used: 0.3, ResetsAt: reset7d, Shared: true},
				{Name: "7d_fable", Used: 1, ResetsAt: resetOI, Status: "rejected"},
			},
			time.Time{},
		},
		{
			"long-form header window names canonicalize",
			headers(
				"anthropic-ratelimit-unified-five_hour-utilization", "0.2",
				"anthropic-ratelimit-unified-seven_day-utilization", "0.4",
				"anthropic-ratelimit-unified-five_hour_opus-utilization", "0.1",
				"anthropic-ratelimit-unified-seven_day_sonnet-utilization", "0.5",
			),
			[]upstream.Window{
				{Name: "5h", Used: 0.2, Shared: true},
				{Name: "7d", Used: 0.4, Shared: true},
				{Name: "5h_opus", Used: 0.1},
				{Name: "7d_sonnet", Used: 0.5},
			},
			time.Time{},
		},
		{
			"rejected without utilization counts as used up",
			headers(
				"anthropic-ratelimit-unified-5h-status", "rejected",
				"anthropic-ratelimit-unified-5h-reset", unix(reset5h),
				"anthropic-ratelimit-unified-7d-status", "allowed",
			),
			[]upstream.Window{{Name: "5h", Used: 1, ResetsAt: reset5h, Shared: true, Status: "rejected"}},
			reset5h,
		},
		{
			"disabled window with utilization is skipped",
			headers(
				"anthropic-ratelimit-unified-5h-utilization", "0.2",
				"anthropic-ratelimit-unified-overage-status", "rejected",
				"anthropic-ratelimit-unified-overage-utilization", "0.0",
				"anthropic-ratelimit-unified-overage-disabled-reason", "org_level_disabled",
			),
			[]upstream.Window{{Name: "5h", Used: 0.2, Shared: true}},
			time.Time{},
		},
		{
			"NaN and Inf utilization ignored",
			headers(
				"anthropic-ratelimit-unified-5h-utilization", "NaN",
				"anthropic-ratelimit-unified-7d-utilization", "Inf",
			),
			[]upstream.Window{},
			time.Time{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := newFixture("", "").Quota(tt.h, t0)
			if !reflect.DeepEqual(q.Windows, tt.want) {
				t.Errorf("windows\n got %+v\nwant %+v", q.Windows, tt.want)
			}
			if got := q.ExhaustedUntil(t0); !got.Equal(tt.exhausted) {
				t.Errorf("exhausted until %v, want %v", got, tt.exhausted)
			}
		})
	}
}

func TestQuotaWithoutUnifiedHeaders(t *testing.T) {
	if q := newFixture("", "").Quota(headers("request-id", "req_1", "retry-after", "60"), t0); q != nil {
		t.Errorf("quota %+v from a response without unified headers", q)
	}
}

// usagePayload has the shape of a real Max account's usage, with a spent
// model-family cap, a legacy family key and extra usage added.
const usagePayload = `{
	"five_hour": {"utilization": 15.0, "resets_at": "2026-11-22T13:59:59Z"},
	"seven_day": {"utilization": 6.0, "resets_at": "2026-11-25T03:59:59Z"},
	"seven_day_opus": {"utilization": 40.0, "resets_at": "2026-11-25T03:59:59Z"},
	"seven_day_sonnet": null,
	"seven_day_oauth_apps": null,
	"extra_usage": {"is_enabled": false, "monthly_limit": null, "used_credits": null, "utilization": null},
	"limits": [
		{"kind": "session", "group": "session", "percent": 15, "scope": null},
		{"kind": "weekly_all", "group": "weekly", "percent": 6, "scope": null},
		{"kind": "weekly_scoped", "group": "weekly", "percent": 100, "resets_at": "2026-11-24T17:00:00Z", "scope": {"model": {"id": null, "display_name": "Fable"}}},
		{"kind": "weekly_scoped", "group": "weekly", "percent": 0, "resets_at": null, "scope": {"model": {"id": null, "display_name": "Opus"}}}
	]
}`

func TestFetchQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := http.Header{
			"Authorization":  {"Bearer sk-ant-oat01-pooled"},
			"Anthropic-Beta": {"oauth-2025-04-20"},
			"Content-Type":   {"application/json"},
			"User-Agent":     {"claude-code/2.1.325"},
		}
		for k, v := range want {
			if r.Header.Get(k) != v[0] {
				t.Errorf("%s: %q, want %q", k, r.Header.Get(k), v[0])
			}
		}
		if r.Method != http.MethodGet || r.URL.Path != "/api/oauth/usage" {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
		io.WriteString(w, usagePayload)
	}))
	defer srv.Close()
	q, err := newFixture(srv.URL, "").FetchQuota(context.Background(), pooled)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time { t, _ := time.Parse(time.RFC3339, s); return t }
	want := &upstream.Quota{ObservedAt: t0, Windows: []upstream.Window{
		{Name: "5h", Used: 0.15, ResetsAt: at("2026-11-22T13:59:59Z"), Shared: true},
		{Name: "7d", Used: 0.06, ResetsAt: at("2026-11-25T03:59:59Z"), Shared: true},
		{Name: "7d_fable", Used: 1, ResetsAt: at("2026-11-24T17:00:00Z")},
		{Name: "7d_opus", Used: 0.4, ResetsAt: at("2026-11-25T03:59:59Z")},
	}}
	if !reflect.DeepEqual(q, want) {
		t.Errorf("quota\n got %+v\nwant %+v", q, want)
	}
	if !q.Headroom() || !q.ExhaustedUntil(t0).IsZero() {
		t.Error("a spent family window decides the account's headroom")
	}
}

func TestParseUsageEmptyResetAndLimitsFallback(t *testing.T) {
	body := `{
		"five_hour": {"utilization": 25.0, "resets_at": ""},
		"limits": [
			{"kind": "session", "group": "session", "percent": 99, "resets_at": ""},
			{"kind": "weekly_all", "group": "weekly", "percent": 40, "resets_at": "2026-11-25T03:59:59Z", "scope": null}
		]
	}`
	q, err := parseUsage([]byte(body), t0)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time { tm, _ := time.Parse(time.RFC3339, s); return tm }
	want := []upstream.Window{
		{Name: "5h", Used: 0.25, Shared: true},
		{Name: "7d", Used: 0.4, ResetsAt: at("2026-11-25T03:59:59Z"), Shared: true},
	}
	if !reflect.DeepEqual(q.Windows, want) {
		t.Errorf("windows\n got %+v\nwant %+v", q.Windows, want)
	}
}

func TestParseUsageDynamicScopedLimitsAndCanonicalization(t *testing.T) {
	body := `{
		"five_hour": {"utilization": 12.0, "resets_at": "2026-11-26T06:00:00Z"},
		"seven_day": {"utilization": 20.0, "resets_at": "2026-12-02T06:00:00Z"},
		"five_hour_sonnet": {"utilization": 5.0, "resets_at": "2026-11-26T06:00:00Z"},
		"seven_day_haiku": {"utilization": 8.0, "resets_at": "2026-12-02T06:00:00Z"},
		"limits": [
			{"kind": "session", "percent": 12, "is_active": true, "scope": null},
			{"kind": "weekly_all", "percent": 20, "is_active": true, "scope": null},
			{"kind": "weekly_scoped", "percent": 65, "resets_at": "2026-12-01T12:00:00Z", "is_active": false, "scope": {"model": {"id": null, "display_name": "Fable"}}},
			{"kind": "session_scoped", "percent": 30, "resets_at": "2026-11-26T05:00:00Z", "is_active": false, "scope": {"model": {"display_name": "Fable"}}},
			{"kind": "custom_tier", "group": "session", "percent": 10, "scope": {"model": {"display_name": "Opus 5"}}},
			{"kind": "monthly_scoped", "percent": 45, "scope": {"model": {"display_name": "Fable Pro"}}},
			{"kind": "weekly_scoped", "percent": 99, "scope": {}},
			{"kind": "weekly_scoped", "percent": 99, "scope": {"model": {"display_name": "   "}}}
		]
	}`
	q, err := parseUsage([]byte(body), t0)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time { tm, _ := time.Parse(time.RFC3339, s); return tm }
	want := []upstream.Window{
		{Name: "5h", Used: 0.12, ResetsAt: at("2026-11-26T06:00:00Z"), Shared: true},
		{Name: "7d", Used: 0.2, ResetsAt: at("2026-12-02T06:00:00Z"), Shared: true},
		{Name: "5h_fable", Used: 0.3, ResetsAt: at("2026-11-26T05:00:00Z")},
		{Name: "5h_opus_5", Used: 0.1},
		{Name: "5h_sonnet", Used: 0.05, ResetsAt: at("2026-11-26T06:00:00Z")},
		{Name: "7d_fable", Used: 0.65, ResetsAt: at("2026-12-01T12:00:00Z")},
		{Name: "7d_haiku", Used: 0.08, ResetsAt: at("2026-12-02T06:00:00Z")},
		{Name: "monthly_scoped_fable_pro", Used: 0.45},
	}
	if !reflect.DeepEqual(q.Windows, want) {
		t.Errorf("windows\n got %+v\nwant %+v", q.Windows, want)
	}
}

func TestFetchQuotaErrors(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
	}{
		{http.StatusUnauthorized, `{"type":"error","error":{"type":"authentication_error","message":"Invalid bearer token"}}`},
		{http.StatusOK, `[]`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tt.status)
			io.WriteString(w, tt.body)
		}))
		if q, err := newFixture(srv.URL, "").FetchQuota(context.Background(), pooled); err == nil {
			t.Errorf("%d %s: quota %+v", tt.status, tt.body, q)
		}
		srv.Close()
	}
}
