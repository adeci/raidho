package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/live"
)

// The first event of /api/live; "start", "output", "end" and "totals" follow.
type LiveSnapshot struct {
	Now       time.Time      `json:"now"`
	TZ        string         `json:"tz,omitempty"`
	TZAbbr    string         `json:"tz_abbr,omitempty"`
	InFlight  []live.Entry   `json:"in_flight"`
	Recent    []live.Entry   `json:"recent"`
	Today     *ledger.Totals `json:"today,omitempty"`
	Month     *ledger.Totals `json:"month,omitempty"`
	TotalsSeq int64          `json:"totals_seq,omitempty"`
}

type LiveTotals struct {
	Now       time.Time     `json:"now"`
	TZ        string        `json:"tz,omitempty"`
	TZAbbr    string        `json:"tz_abbr,omitempty"`
	Today     ledger.Totals `json:"today"`
	Month     ledger.Totals `json:"month"`
	TotalsSeq int64         `json:"totals_seq"`
}

type LivePing struct {
	Now    time.Time `json:"now"`
	TZ     string    `json:"tz,omitempty"`
	TZAbbr string    `json:"tz_abbr,omitempty"`
}

const (
	keepalive           = 15 * time.Second
	totalsBurstLimit    = 16
	totalsBurstInterval = 100 * time.Millisecond
)

func (s *Server) liveEvents(w http.ResponseWriter, r *http.Request) {
	// Subscribe before writing SSE headers so capacity or shutdown errors can
	// answer cleanly with 503 JSON, and before Snapshot so nothing is missed.
	events, cancel, err := s.Live.TrySubscribe()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	defer cancel()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // nginx must not buffer the stream
	rc := http.NewResponseController(w)

	active, recent := s.Live.Snapshot()
	now := s.Now()
	tz, tzAbbr := s.tzFields(now)
	snap := LiveSnapshot{Now: now, TZ: tz, TZAbbr: tzAbbr, InFlight: active, Recent: recent}
	var lastTotalsSeq int64
	if s.Ledger != nil {
		if hl, err := s.Ledger.Headline(r.Context()); err == nil {
			snap.Today = &hl.Today
			snap.Month = &hl.Month
			snap.TotalsSeq = hl.Seq
			lastTotalsSeq = hl.Seq
		}
	}
	if !send(w, rc, "snapshot", snap) {
		return
	}
	interval := s.liveKeepalive
	if interval <= 0 {
		interval = keepalive
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var (
		dirtyTotals bool
		dirtyCount  int
		dirtySince  time.Time
	)
	flushTotals := func() bool {
		if s.Ledger == nil {
			dirtyTotals = false
			dirtyCount = 0
			dirtySince = time.Time{}
			return true
		}
		hl, err := s.Ledger.Headline(r.Context())
		if err != nil {
			return r.Context().Err() == nil
		}
		dirtyTotals = false
		dirtyCount = 0
		dirtySince = time.Time{}
		if hl.Seq == lastTotalsSeq {
			return true
		}
		lastTotalsSeq = hl.Seq
		tz, tzAbbr := s.tzFields(hl.Now)
		return send(w, rc, "totals", LiveTotals{
			Now:       hl.Now,
			TZ:        tz,
			TZAbbr:    tzAbbr,
			Today:     hl.Today,
			Month:     hl.Month,
			TotalsSeq: hl.Seq,
		})
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-events:
			if !ok || !send(w, rc, ev.Type, ev.Entry) {
				return
			}
			if ev.Type == "end" {
				if !dirtyTotals {
					dirtySince = time.Now()
				}
				dirtyTotals = true
				dirtyCount++
			}
			if dirtyTotals && (len(events) == 0 || dirtyCount >= totalsBurstLimit || time.Since(dirtySince) >= totalsBurstInterval) {
				if !flushTotals() {
					return
				}
			}
		case <-tick.C:
			if dirtyTotals && !flushTotals() {
				return
			}
			now := s.Now()
			tz, tzAbbr := s.tzFields(now)
			if !send(w, rc, "ping", LivePing{Now: now, TZ: tz, TZAbbr: tzAbbr}) {
				return
			}
		}
	}
}

func send(w http.ResponseWriter, rc *http.ResponseController, event string, v any) bool {
	data, err := json.Marshal(v)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
		return false
	}
	return rc.Flush() == nil
}
