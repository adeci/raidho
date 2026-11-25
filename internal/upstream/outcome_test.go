package upstream

import (
	"math"
	"net/http"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			out.Set(kv[i], kv[i+1])
		}
		return out
	}
	tests := []struct {
		name   string
		status int
		header http.Header
		body   string
		want   Outcome
	}{
		{"401", 401, nil, `{"error":{"type":"authentication_error"}}`, Outcome{Action: AuthRejected}},
		{"403", 403, nil, ``, Outcome{Action: AuthRejected}},
		{"429 with retry-after seconds", 429, h("Retry-After", "120"), ``, Outcome{Action: CoolAccount, Until: now.Add(2 * time.Minute)}},
		{"429 with retry-after date", 429, h("Retry-After", "Sun, 22 Nov 2026 10:05:00 GMT"), ``, Outcome{Action: CoolAccount, Until: now.Add(5 * time.Minute)}},
		{"429 without rate-limit headers", 429, nil, `{"error":{"type":"rate_limit_error"}}`, Outcome{Action: Return}},
		{"429 told not to retry", 429, h("Retry-After", "60", "X-Should-Retry", "false"), ``, Outcome{Action: Return}},
		{"400", 400, nil, `{"error":{"type":"invalid_request_error"}}`, Outcome{Action: Return}},
		{"404", 404, nil, ``, Outcome{Action: Return}},
		{"413", 413, nil, ``, Outcome{Action: Return}},
		{"422", 422, nil, ``, Outcome{Action: Return}},
		{"529", 529, nil, `{"type":"error","error":{"type":"overloaded_error"}}`, Outcome{Action: Overloaded}},
		{"503", 503, nil, ``, Outcome{Action: Overloaded}},
		{"overload before the body", 400, nil, `{"error":{"code":"server_is_overloaded"}}`, Outcome{Action: Overloaded}},
		{"500", 500, nil, `{"error":{"type":"api_error"}}`, Outcome{Action: Transient}},
		{"502", 502, nil, `<html>bad gateway</html>`, Outcome{Action: Transient}},
		{"500 told not to retry", 500, h("X-Should-Retry", "false"), ``, Outcome{Action: Return}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Classify(tt.status, tt.header, []byte(tt.body), now)
			if got.Action != tt.want.Action || !got.Until.Equal(tt.want.Until) {
				t.Errorf("got %v until %v, want %v until %v", got.Action, got.Until, tt.want.Action, tt.want.Until)
			}
		})
	}
}

func TestRetryAfterRejectsNonsense(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	for _, v := range []string{
		"", "0", "-5", "soon", "NaN", "Inf", "+Inf", "-Inf",
		"Sun, 22 Nov 2026 09:00:00 GMT",
		"Fri, 22 Nov 2030 10:00:00 GMT", // beyond 366-day cap
		"99999999999",
	} {
		h := http.Header{}
		h.Set("Retry-After", v)
		if until, ok := RetryAfter(h, now); ok {
			t.Errorf("RetryAfter(%q) = %v, want none", v, until)
		}
	}
}

func TestQuota(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	q := &Quota{Windows: []Window{
		{Name: "5h", Used: 1, ResetsAt: now.Add(time.Hour), Shared: true},
		{Name: "7d", Used: 1.2, ResetsAt: now.Add(48 * time.Hour), Shared: true},
		{Name: "7d_oi", Used: 1, ResetsAt: now.Add(96 * time.Hour)}, // model-scoped: never drives cooling
		{Name: "old", Used: 1, ResetsAt: now.Add(-time.Hour), Shared: true},
	}}
	if got := q.ExhaustedUntil(now); !got.Equal(now.Add(48 * time.Hour)) {
		t.Errorf("ExhaustedUntil = %v", got)
	}
	if q.Headroom() {
		t.Error("an exhausted quota shows headroom")
	}
	ok := &Quota{Windows: []Window{
		{Name: "5h", Used: 0.4, Shared: true},
		{Name: "7d", Used: 0.9, Shared: true},
		{Name: "7d_oi", Used: 1},
	}}
	if !ok.Headroom() || !ok.ExhaustedUntil(now).IsZero() {
		t.Error("a quota with room left is not readmitted")
	}
	if (&Quota{Windows: []Window{{Name: "x", Used: 0.1}}}).Headroom() {
		t.Error("headroom without any shared window")
	}
	rejected := &Quota{Windows: []Window{
		{Name: "5h", Used: 0.99, ResetsAt: now.Add(2 * time.Hour), Shared: true, Status: "rejected"},
		{Name: "7d", Used: 0.1, ResetsAt: now.Add(24 * time.Hour), Shared: true, Status: "allowed"},
	}}
	if rejected.Headroom() {
		t.Error("a rejected shared window reports headroom")
	}
	if got := rejected.ExhaustedUntil(now); !got.Equal(now.Add(2 * time.Hour)) {
		t.Errorf("rejected ExhaustedUntil = %v, want %v", got, now.Add(2*time.Hour))
	}
	nan := &Quota{Windows: []Window{{Name: "5h", Used: math.NaN(), Shared: true}}}
	if nan.Headroom() {
		t.Error("NaN utilization reports headroom")
	}
}
