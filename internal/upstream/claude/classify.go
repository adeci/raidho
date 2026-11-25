package claude

import (
	"bytes"
	"net/http"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

const (
	defaultCool = 30 * time.Minute
	// Later resets are billing boundaries for overage, not window resets.
	longestWindow = 7*24*time.Hour + time.Hour
)

// Classify passes through refusals that suggest Anthropic changed its
// enforcement, and counts them as drift.
func (c *Claude) Classify(status int, h http.Header, body []byte, now time.Time) upstream.Outcome {
	switch {
	case status == http.StatusBadRequest && bytes.Contains(body, []byte("Third-party apps")):
		c.env.Drift("claude_third_party_400")
		return upstream.Outcome{Action: upstream.Return}
	case (status == http.StatusUnauthorized || status == http.StatusForbidden) &&
		bytes.Contains(body, []byte("not allowed for this organization")):
		c.env.Drift("claude_org_disabled")
		return upstream.Outcome{Action: upstream.Return}
	case status == http.StatusTooManyRequests:
		return c.classify429(h, body, now)
	}
	return upstream.Classify(status, h, body, now)
}

func (c *Claude) classify429(h http.Header, body []byte, now time.Time) upstream.Outcome {
	ws := windows(h)
	var shared, scoped []string
	for name, w := range ws {
		if w.status != "rejected" {
			continue
		}
		if sharedWindow(name) {
			shared = append(shared, name)
		} else if !strings.HasPrefix(name, "overage") {
			scoped = append(scoped, name)
		}
	}
	switch {
	case len(shared) > 0:
		return upstream.Outcome{Action: upstream.CoolAccount, Until: coolUntil(h, ws, shared, now)}
	case requestScoped(body):
		return upstream.Outcome{Action: upstream.Return}
	case len(scoped) > 0:
		return upstream.Outcome{Action: upstream.CoolModel, Until: coolUntil(h, ws, scoped, now)}
	case strings.EqualFold(strings.TrimSpace(h.Get(unifiedPrefix+"status")), "rejected"):
		claim := strings.ToLower(strings.TrimSpace(h.Get(unifiedPrefix + "representative-claim")))
		if name, ok := windowNames[claim]; ok {
			return upstream.Outcome{Action: upstream.CoolAccount, Until: coolUntil(h, ws, []string{name}, now)}
		}
		if sharedWindow(claim) || claim == "overage" || strings.HasPrefix(claim, "overage_") || claim == "" {
			var names []string
			if claim != "" {
				names = []string{claim}
			}
			return upstream.Outcome{Action: upstream.CoolAccount, Until: coolUntil(h, ws, names, now)}
		}
		names := []string{claim}
		if rest, ok := strings.CutPrefix(claim, "seven_day_"); ok {
			names = append(names, "7d_"+rest)
		}
		return upstream.Outcome{Action: upstream.CoolModel, Until: coolUntil(h, ws, names, now)}
	}
	// Without unified headers Anthropic is refusing the request's shape, not
	// enforcing a quota.
	if !hasUnified(h) {
		c.env.Drift("claude_429_without_unified")
	}
	return upstream.Classify(http.StatusTooManyRequests, h, body, now)
}

// requestScoped spots a 429 that refuses this request rather than a window,
// e.g. fast mode or credits the account lacks.
func requestScoped(body []byte) bool {
	b := bytes.ToLower(body)
	return bytes.Contains(b, []byte("fast request rejected")) || bytes.Contains(b, []byte("credits are required"))
}

func coolUntil(h http.Header, ws map[string]*window, names []string, now time.Time) time.Time {
	plausible := func(t time.Time) bool { return t.After(now) && t.Sub(now) <= longestWindow }
	if t := unixTime(h.Get(unifiedPrefix + "reset")); plausible(t) {
		return t
	}
	var latest time.Time
	for _, name := range names {
		if w := ws[name]; w != nil && plausible(w.reset) && w.reset.After(latest) {
			latest = w.reset
		}
	}
	if !latest.IsZero() {
		return latest
	}
	if t, ok := upstream.RetryAfter(h, now); ok {
		return t
	}
	return now.Add(defaultCool)
}
