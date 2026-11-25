package claude

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// Per window, Anthropic's unified rate limiter sends <prefix><window>-status,
// -utilization as a fraction and -reset in unix seconds. 5h and 7d are the
// shared windows. Others, like 7d_oi or overage, scope a model family or paid
// extra usage.
const unifiedPrefix = "anthropic-ratelimit-unified-"

type window struct {
	status   string
	used     float64
	hasUsed  bool
	reset    time.Time
	disabled bool // e.g. overage on a plan without extra usage
}

func sharedWindow(name string) bool { return name == "5h" || name == "7d" }

func windows(h http.Header) map[string]*window {
	ws := map[string]*window{}
	for key, vals := range h {
		if len(key) <= len(unifiedPrefix) || !strings.EqualFold(key[:len(unifiedPrefix)], unifiedPrefix) || len(vals) == 0 {
			continue
		}
		rest, v := strings.ToLower(key[len(unifiedPrefix):]), strings.TrimSpace(vals[0])
		for _, field := range []string{"-status", "-utilization", "-reset", "-disabled-reason"} {
			name, ok := strings.CutSuffix(rest, field)
			if !ok || name == "" {
				continue
			}
			w := ws[name]
			if w == nil {
				w = &window{}
				ws[name] = w
			}
			switch field {
			case "-status":
				w.status = strings.ToLower(v)
			case "-utilization":
				used, err := strconv.ParseFloat(v, 64)
				if err == nil && !math.IsNaN(used) && !math.IsInf(used, 0) {
					w.used, w.hasUsed = used, true
				}
			case "-reset":
				w.reset = unixTime(v)
			case "-disabled-reason":
				w.disabled = true
			}
		}
	}
	return ws
}

func hasUnified(h http.Header) bool {
	for key := range h {
		if len(key) > len(unifiedPrefix) && strings.EqualFold(key[:len(unifiedPrefix)], unifiedPrefix) {
			return true
		}
	}
	return false
}

func unixTime(v string) time.Time {
	secs, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || secs <= 0 {
		return time.Time{}
	}
	return time.Unix(secs, 0).UTC()
}

// quotaNotes are unified-limit facts that belong to no single window.
var quotaNotes = [][2]string{
	{"status", "status"},
	{"representative-claim", "representative_claim"},
	{"overage-status", "overage_status"},
	{"overage-disabled-reason", "overage_disabled_reason"},
	{"fallback", "fallback"},
	{"fallback-percentage", "fallback_percentage"},
}

// Quota counts a rejected window without a utilization as used up. A
// disabled window is no quota and shows only in the notes.
func (*Claude) Quota(h http.Header, now time.Time) *upstream.Quota {
	if !hasUnified(h) {
		return nil
	}
	q := &upstream.Quota{Windows: []upstream.Window{}, ObservedAt: now, Notes: map[string]string{}}
	for name, w := range windows(h) {
		if w.disabled {
			continue
		}
		used, ok := w.used, w.hasUsed
		if !ok && w.status == "rejected" {
			used, ok = 1, true
		}
		if !ok {
			continue
		}
		q.Windows = append(q.Windows, upstream.Window{Name: name, Used: used, ResetsAt: w.reset, Shared: sharedWindow(name), Status: w.status})
	}
	sortWindows(q.Windows)
	for _, n := range quotaNotes {
		if v := strings.TrimSpace(h.Get(unifiedPrefix + n[0])); v != "" {
			q.Notes[n[1]] = v
		}
	}
	return q
}

func sortWindows(ws []upstream.Window) {
	slices.SortFunc(ws, func(a, b upstream.Window) int {
		if a.Shared != b.Shared {
			if a.Shared {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
}

// windowNames maps the window names of representative-claim and the usage
// endpoint to the header names, so a window reads the same whichever source
// reported it.
var windowNames = map[string]string{"five_hour": "5h", "seven_day": "7d"}

func (c *Claude) FetchQuota(ctx context.Context, acct *upstream.Account) (*upstream.Quota, error) {
	body, err := c.get(ctx, c.apiURL+"/api/oauth/usage", acct.AccessToken, http.Header{
		"Content-Type":   {"application/json"},
		"Anthropic-Beta": {oauthBeta},
	})
	if err != nil {
		return nil, fmt.Errorf("claude usage: %w", err)
	}
	q, err := parseUsage(body, c.env.Now())
	if err != nil {
		return nil, fmt.Errorf("claude usage: %w", err)
	}
	return q, nil
}

func parseResetTime(s *string) time.Time {
	if s == nil {
		return time.Time{}
	}
	v := strings.TrimSpace(*s)
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func parseUsage(body []byte, now time.Time) (*upstream.Quota, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, err
	}
	q := &upstream.Quota{Windows: []upstream.Window{}, ObservedAt: now}
	seen := map[string]bool{}
	add := func(name string, percent float64, reset time.Time) {
		if seen[name] || math.IsNaN(percent) || math.IsInf(percent, 0) {
			return
		}
		seen[name] = true
		q.Windows = append(q.Windows, upstream.Window{Name: name, Used: percent / 100, ResetsAt: reset, Shared: sharedWindow(name)})
	}
	for _, key := range slices.Sorted(maps.Keys(top)) {
		var w struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    *string  `json:"resets_at"`
		}
		if json.Unmarshal(top[key], &w) == nil && w.Utilization != nil {
			add(cmp.Or(windowNames[key], key), *w.Utilization, parseResetTime(w.ResetsAt))
		}
	}
	var listed struct {
		Limits []struct {
			Kind     string   `json:"kind"`
			Group    string   `json:"group"`
			Percent  *float64 `json:"percent"`
			ResetsAt *string  `json:"resets_at"`
			Scope    *struct {
				Model struct {
					DisplayName string `json:"display_name"`
				} `json:"model"`
			} `json:"scope"`
		} `json:"limits"`
	}
	if json.Unmarshal(body, &listed) == nil {
		for _, l := range listed.Limits {
			if l.Percent == nil {
				continue
			}
			reset := parseResetTime(l.ResetsAt)
			if l.Scope == nil {
				switch {
				case l.Kind == "session" || l.Group == "session":
					add("5h", *l.Percent, reset)
				case l.Kind == "weekly_all" || l.Group == "weekly":
					add("7d", *l.Percent, reset)
				}
				continue
			}
			if l.Group == "weekly" && l.Scope.Model.DisplayName != "" {
				add("seven_day_"+strings.ToLower(l.Scope.Model.DisplayName), *l.Percent, reset)
			}
		}
	}
	sortWindows(q.Windows)
	return q, nil
}
