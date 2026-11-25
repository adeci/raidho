package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// sharedLimit is the account's shared allowance. Other limit families, e.g.
// codex_other, meter single models.
const sharedLimit = "codex"

var slots = [...]string{"primary", "secondary"}

// Quota reads the headers as codex-rs/codex-api/src/rate_limits.rs does.
func (*Codex) Quota(h http.Header, now time.Time) *upstream.Quota {
	var windows []upstream.Window
	for _, limit := range headerLimits(h) {
		prefix := "X-" + strings.ReplaceAll(limit, "_", "-") + "-"
		for _, slot := range slots {
			if w, ok := headerWindow(h, prefix+slot+"-", limit, slot); ok {
				windows = append(windows, w)
			}
		}
	}
	if len(windows) == 0 {
		return nil
	}
	return &upstream.Quota{Windows: windows, ObservedAt: now}
}

func headerLimits(h http.Header) []string {
	var others []string
	for name := range h {
		lower := strings.ToLower(name)
		var family string
		var ok bool
		for _, slot := range slots {
			if family, ok = strings.CutSuffix(lower, "-"+slot+"-used-percent"); ok {
				break
			}
		}
		if !ok {
			continue
		}
		if family, ok = strings.CutPrefix(family, "x-"); ok && limitID(family) != sharedLimit {
			others = append(others, limitID(family))
		}
	}
	slices.Sort(others)
	return append([]string{sharedLimit}, slices.Compact(others)...)
}

func headerWindow(h http.Header, prefix, limit, slot string) (upstream.Window, bool) {
	used, err := strconv.ParseFloat(strings.TrimSpace(h.Get(prefix+"Used-Percent")), 64)
	if err != nil || math.IsNaN(used) || math.IsInf(used, 0) {
		return upstream.Window{}, false
	}
	minutes, _ := strconv.ParseInt(strings.TrimSpace(h.Get(prefix+"Window-Minutes")), 10, 64)
	resetAt, err := strconv.ParseInt(strings.TrimSpace(h.Get(prefix+"Reset-At")), 10, 64)
	hasReset := err == nil && resetAt > 0
	if used == 0 && minutes == 0 && !hasReset {
		return upstream.Window{}, false // the backend's placeholder for "no data"
	}
	w := upstream.Window{Name: windowName(limit, slot, minutes), Used: used / 100, Shared: limit == sharedLimit}
	if hasReset {
		w.ResetsAt = time.Unix(resetAt, 0).UTC()
	}
	return w, true
}

// FetchQuota reads the usage endpoint as
// codex-rs/backend-client/src/client/rate_limit_resets.rs does.
func (c *Codex) FetchQuota(ctx context.Context, acct *upstream.Account) (*upstream.Quota, error) {
	body, err := c.get(ctx, acct, c.apiURL+"/wham/usage")
	if err != nil {
		return nil, fmt.Errorf("codex usage: %w", err)
	}
	var u struct {
		PlanType   string     `json:"plan_type"`
		RateLimit  *usageRate `json:"rate_limit"`
		Additional []struct {
			MeteredFeature string     `json:"metered_feature"`
			RateLimit      *usageRate `json:"rate_limit"`
		} `json:"additional_rate_limits"`
	}
	if err := json.Unmarshal(body, &u); err != nil {
		return nil, fmt.Errorf("codex usage: %w", err)
	}
	now := c.env.Now()
	q := &upstream.Quota{Plan: u.PlanType, ObservedAt: now}
	q.Windows = u.RateLimit.windows(sharedLimit, now)
	for _, a := range u.Additional {
		if limit := limitID(a.MeteredFeature); limit != "" {
			q.Windows = append(q.Windows, a.RateLimit.windows(limit, now)...)
		}
	}
	return q, nil
}

type usageRate struct {
	Allowed      *bool        `json:"allowed"`
	LimitReached bool         `json:"limit_reached"`
	Primary      *usageWindow `json:"primary_window"`
	Secondary    *usageWindow `json:"secondary_window"`
}

type usageWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

func (r *usageRate) windows(limit string, now time.Time) []upstream.Window {
	if r == nil {
		return nil
	}
	rejected := (r.Allowed != nil && !*r.Allowed) || r.LimitReached
	var ws []upstream.Window
	for i, w := range []*usageWindow{r.Primary, r.Secondary} {
		if w == nil || math.IsNaN(w.UsedPercent) || math.IsInf(w.UsedPercent, 0) {
			continue
		}
		var minutes int64
		if w.LimitWindowSeconds > 0 {
			minutes = (w.LimitWindowSeconds + 59) / 60
		}
		var resetsAt time.Time
		switch {
		case w.ResetAt > 0:
			resetsAt = time.Unix(w.ResetAt, 0).UTC()
		case w.ResetAfterSeconds > 0:
			resetsAt = now.Add(time.Duration(w.ResetAfterSeconds) * time.Second).UTC()
		}
		ws = append(ws, upstream.Window{
			Name:     windowName(limit, slots[i], minutes),
			Used:     w.UsedPercent / 100,
			ResetsAt: resetsAt,
			Shared:   limit == sharedLimit,
		})
	}
	if rejected {
		if len(ws) == 0 {
			ws = append(ws, upstream.Window{
				Name:   windowName(limit, "primary", 0),
				Used:   1,
				Shared: limit == sharedLimit,
				Status: "rejected",
			})
		} else {
			marked := false
			for i := range ws {
				if ws[i].Used >= 1 {
					ws[i].Status = "rejected"
					marked = true
				}
			}
			if !marked {
				// Mark the tightest window rejected so Headroom() is false
				// without falsely extending ExhaustedUntil to a barely-used
				// longer window.
				best := 0
				for i := 1; i < len(ws); i++ {
					if ws[i].Used > ws[best].Used {
						best = i
					}
				}
				ws[best].Status = "rejected"
			}
		}
	}
	return ws
}

// windowName names a window by its length, as ChatGPT's usage page does, or
// by its slot when the length is unknown.
func windowName(limit, slot string, minutes int64) string {
	name := slot
	switch {
	case minutes <= 0:
	case minutes%(24*60) == 0:
		name = strconv.FormatInt(minutes/(24*60), 10) + "d"
	case minutes%60 == 0:
		name = strconv.FormatInt(minutes/60, 10) + "h"
	default:
		name = strconv.FormatInt(minutes, 10) + "m"
	}
	if limit == sharedLimit {
		return name
	}
	return limit + "_" + name
}
