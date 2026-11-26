package claude

import (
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
	ws := windows(h)
	q := &upstream.Quota{Windows: []upstream.Window{}, ObservedAt: now, Notes: map[string]string{}}
	seen := map[string]int{}
	for _, rawName := range slices.Sorted(maps.Keys(ws)) {
		w := ws[rawName]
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
		name := canonicalWindowName(rawName)
		win := upstream.Window{Name: name, Used: used, ResetsAt: w.reset, Shared: sharedWindow(name), Status: w.status}
		if idx, exists := seen[name]; exists {
			q.Windows[idx] = win
		} else {
			seen[name] = len(q.Windows)
			q.Windows = append(q.Windows, win)
		}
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

// windowNames maps the shared window names of representative-claim and the
// usage endpoint to the header names, so a window reads the same whichever
// source reported it.
var windowNames = map[string]string{"five_hour": "5h", "seven_day": "7d"}

// canonicalWindowName normalizes Claude window names across both passive
// response headers and /api/oauth/usage so header merges update poll windows
// in place instead of creating duplicates.
func canonicalWindowName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if mapped, ok := windowNames[name]; ok {
		return mapped
	}
	if rest, ok := strings.CutPrefix(name, "seven_day_"); ok && rest != "" {
		name = "7d_" + rest
	} else if rest, ok := strings.CutPrefix(name, "five_hour_"); ok && rest != "" {
		name = "5h_" + rest
	}
	if name == "7d_oi" {
		return "7d_fable"
	}
	return name
}

func slug(s string) string {
	var b strings.Builder
	sep := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			if sep && b.Len() > 0 {
				b.WriteByte('_')
			}
			b.WriteByte(c)
			sep = false
		} else {
			sep = true
		}
	}
	return b.String()
}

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
			add(canonicalWindowName(key), *w.Utilization, parseResetTime(w.ResetsAt))
		}
	}
	var listed struct {
		Limits []struct {
			Kind     string   `json:"kind"`
			Group    string   `json:"group"`
			Percent  *float64 `json:"percent"`
			ResetsAt *string  `json:"resets_at"`
			Scope    *struct {
				Model *struct {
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
			kind := strings.ToLower(strings.TrimSpace(l.Kind))
			group := strings.ToLower(strings.TrimSpace(l.Group))
			if l.Scope == nil {
				switch {
				case kind == "session" || group == "session":
					add("5h", *l.Percent, reset)
				case kind == "weekly_all" || group == "weekly":
					add("7d", *l.Percent, reset)
				}
				continue
			}
			modelSlug := ""
			if l.Scope.Model != nil {
				modelSlug = slug(l.Scope.Model.DisplayName)
			}
			if modelSlug == "" {
				continue
			}
			switch {
			case kind == "weekly_scoped" || group == "weekly":
				add(canonicalWindowName("7d_"+modelSlug), *l.Percent, reset)
			case kind == "session_scoped" || group == "session":
				add(canonicalWindowName("5h_"+modelSlug), *l.Percent, reset)
			default:
				if kindSlug := slug(kind); kindSlug != "" {
					add(kindSlug+"_"+modelSlug, *l.Percent, reset)
				} else {
					add(modelSlug, *l.Percent, reset)
				}
			}
		}
	}
	sortWindows(q.Windows)
	return q, nil
}
