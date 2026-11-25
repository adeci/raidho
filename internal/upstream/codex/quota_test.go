package codex

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// liveHeaders are the shape a /codex/responses answer carries: the shared
// family, a model family and the credit headers.
func liveHeaders() http.Header {
	h := http.Header{}
	for name, v := range map[string]string{
		"x-codex-primary-used-percent":             "12.5",
		"x-codex-primary-window-minutes":           "300",
		"x-codex-primary-reset-at":                 "1795356000",
		"x-codex-secondary-used-percent":           "80",
		"x-codex-secondary-window-minutes":         "10080",
		"x-codex-secondary-reset-at":               "1795694400",
		"x-codex-bengalfox-primary-used-percent":   "100",
		"x-codex-bengalfox-primary-window-minutes": "300",
		"x-codex-bengalfox-primary-reset-at":       "1795352400",
		"x-codex-bengalfox-limit-name":             "GPT-5.3-Codex-Spark",
		"x-codex-credits-has-credits":              "false",
		"x-codex-credits-unlimited":                "false",
		"x-codex-credits-balance":                  "",
		"x-codex-active-limit":                     "codex",
		"x-request-id":                             "req_123",
	} {
		h.Set(name, v)
	}
	return h
}

func TestQuota(t *testing.T) {
	c := newTest("", "")
	q := c.Quota(liveHeaders(), testNow)
	want := &upstream.Quota{ObservedAt: testNow, Windows: []upstream.Window{
		{Name: "5h", Used: 0.125, ResetsAt: time.Unix(1795356000, 0), Shared: true},
		{Name: "7d", Used: 0.8, ResetsAt: time.Unix(1795694400, 0), Shared: true},
		{Name: "codex_bengalfox_5h", Used: 1, ResetsAt: time.Unix(1795352400, 0)},
	}}
	if !equalQuota(q, want) {
		t.Fatalf("got %+v, want %+v", q, want)
	}
	if !q.ExhaustedUntil(testNow).IsZero() || !q.Headroom() {
		t.Error("a model-family window drove the account")
	}

	h := liveHeaders()
	h.Set("x-codex-primary-used-percent", "100")
	q = c.Quota(h, testNow)
	if until := q.ExhaustedUntil(testNow); !until.Equal(time.Unix(1795356000, 0)) || q.Headroom() {
		t.Errorf("exhausted shared window: until %v, headroom %v", until, q.Headroom())
	}
}

func TestQuotaPartialHeaders(t *testing.T) {
	c := newTest("", "")
	cases := []struct {
		name   string
		header map[string]string
		want   []upstream.Window
	}{
		{name: "none", header: map[string]string{"content-type": "text/event-stream"}},
		{
			name:   "placeholder",
			header: map[string]string{"x-codex-primary-used-percent": "0", "x-codex-primary-window-minutes": "0"},
		},
		{
			name:   "placeholder with zero reset",
			header: map[string]string{"x-codex-primary-used-percent": "0", "x-codex-primary-window-minutes": "0", "x-codex-primary-reset-at": "0"},
		},
		{
			name:   "zero reset-at leaves ResetsAt zero",
			header: map[string]string{"x-codex-primary-used-percent": "25", "x-codex-primary-window-minutes": "300", "x-codex-primary-reset-at": "0"},
			want:   []upstream.Window{{Name: "5h", Used: 0.25, Shared: true}},
		},
		{
			name:   "not a number",
			header: map[string]string{"x-codex-primary-used-percent": "NaN", "x-codex-primary-window-minutes": "300"},
		},
		{
			name:   "no length",
			header: map[string]string{"x-codex-secondary-used-percent": "37"},
			want:   []upstream.Window{{Name: "secondary", Used: 0.37, Shared: true}},
		},
		{
			name:   "odd length",
			header: map[string]string{"x-codex-other-primary-used-percent": "5", "x-codex-other-primary-window-minutes": "90"},
			want:   []upstream.Window{{Name: "codex_other_90m", Used: 0.05}},
		},
		{
			name:   "secondary-only model family",
			header: map[string]string{"x-codex-spark-secondary-used-percent": "40", "x-codex-spark-secondary-window-minutes": "10080"},
			want:   []upstream.Window{{Name: "codex_spark_7d", Used: 0.4}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for name, v := range tc.header {
				h.Set(name, v)
			}
			var want *upstream.Quota
			if tc.want != nil {
				want = &upstream.Quota{ObservedAt: testNow, Windows: tc.want}
			}
			if got := c.Quota(h, testNow); !equalQuota(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestFetchQuota(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/backend-api/wham/usage" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		for name, want := range map[string]string{
			"Authorization":      "Bearer at_1",
			"ChatGPT-Account-Id": "acct-1",
			"User-Agent":         upstream.CodexUserAgent,
			"Originator":         "",
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("%s: %q, want %q", name, got, want)
			}
		}
		w.Write(fixture(t, "usage.json"))
	}))
	defer srv.Close()

	q, err := newTest(srv.URL+"/backend-api", "").FetchQuota(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	want := &upstream.Quota{Plan: "pro", ObservedAt: testNow, Windows: []upstream.Window{
		{Name: "5h", Used: 0.42, ResetsAt: time.Unix(1795356000, 0).UTC(), Shared: true},
		{Name: "7d", Used: 0.17, ResetsAt: time.Unix(1795694400, 0).UTC(), Shared: true},
		{Name: "codex_bengalfox_5h", Used: 1, ResetsAt: time.Unix(1795352400, 0).UTC(), Status: "rejected"},
	}}
	if !equalQuota(q, want) {
		t.Errorf("got %+v, want %+v", q, want)
	}
	if !q.Headroom() {
		t.Error("no headroom")
	}
}

func TestFetchQuotaResetAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"plan_type":"plus","rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"limit_window_seconds":17999,"reset_after_seconds":600,"reset_at":0},"secondary_window":null},"additional_rate_limits":null}`)
	}))
	defer srv.Close()
	q, err := newTest(srv.URL, "").FetchQuota(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	want := &upstream.Quota{Plan: "plus", ObservedAt: testNow, Windows: []upstream.Window{
		{Name: "5h", Used: 1, ResetsAt: testNow.Add(10 * time.Minute), Shared: true, Status: "rejected"},
	}}
	if !equalQuota(q, want) {
		t.Errorf("got %+v, want %+v", q, want)
	}
	if !q.ExhaustedUntil(testNow).Equal(testNow.Add(10 * time.Minute)) {
		t.Errorf("exhausted until %v", q.ExhaustedUntil(testNow))
	}
}

func TestFetchQuotaHonorsAllowedFalseBelow100(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"plan_type":"plus","rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":96,"limit_window_seconds":18000,"reset_after_seconds":600},"secondary_window":{"used_percent":12,"limit_window_seconds":604800,"reset_after_seconds":345600}}}`)
	}))
	defer srv.Close()
	q, err := newTest(srv.URL, "").FetchQuota(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	if q.Headroom() {
		t.Errorf("allowed=false reported headroom: %+v", q)
	}
	if got := q.ExhaustedUntil(testNow); !got.Equal(testNow.Add(10 * time.Minute)) {
		t.Errorf("exhausted until %v, want primary reset %v", got, testNow.Add(10*time.Minute))
	}
}

func TestFetchQuotaFails(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusUnauthorized, `{"detail":"Unauthorized"}`},
		{http.StatusOK, `<html></html>`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		if _, err := newTest(srv.URL, "").FetchQuota(context.Background(), account); err == nil {
			t.Errorf("%d %s: no error", tc.status, tc.body)
		}
		srv.Close()
	}
}
