package upstream

import (
	"math"
	"strings"
	"time"
)

type Quota struct {
	Plan       string    `json:"plan,omitempty"`
	Windows    []Window  `json:"windows"`
	ObservedAt time.Time `json:"observed_at"`
	PolledAt   time.Time `json:"polled_at,omitzero"`
	// Notes are other quota facts the upstream states, shown verbatim.
	Notes map[string]string `json:"notes,omitempty"`
}

// Window is named canonically per upstream, e.g. "5h", "7d", "7d_fable" or "primary".
type Window struct {
	Name string `json:"name"`
	// Used is the fraction consumed; 1 or more is exhausted.
	Used     float64   `json:"used"`
	ResetsAt time.Time `json:"resets_at,omitzero"`
	// Shared windows limit the whole account and drive cooling. Other
	// windows are only shown.
	Shared bool `json:"shared"`
	// Status is the upstream's verdict, e.g. allowed or rejected.
	Status string `json:"status,omitempty"`
}

func (w Window) exhausted() bool {
	return w.Used >= 1 || strings.EqualFold(w.Status, "rejected")
}

// ExhaustedUntil is the latest future reset among exhausted shared windows,
// or zero.
func (q *Quota) ExhaustedUntil(now time.Time) time.Time {
	var until time.Time
	for _, w := range q.Windows {
		if w.Shared && w.exhausted() && w.ResetsAt.After(now) && w.ResetsAt.After(until) {
			until = w.ResetsAt
		}
	}
	return until
}

// Headroom reports whether at least one shared window is reported and every
// shared window has room left.
func (q *Quota) Headroom() bool {
	seen := false
	for _, w := range q.Windows {
		if !w.Shared {
			continue
		}
		if math.IsNaN(w.Used) || w.Used < 0 || w.exhausted() {
			return false
		}
		seen = true
	}
	return seen
}
