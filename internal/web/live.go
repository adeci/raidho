package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/adeci/raidho/internal/live"
)

// The first event of /api/live; "start", "output" and "end" events carrying a
// live.Entry follow, and an entry keeps its id from start to end.
type LiveSnapshot struct {
	Now      time.Time    `json:"now"`
	InFlight []live.Entry `json:"in_flight"`
	Recent   []live.Entry `json:"recent"`
}

type LivePing struct {
	Now time.Time `json:"now"`
}

const keepalive = 15 * time.Second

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
	if !send(w, rc, "snapshot", LiveSnapshot{Now: s.Now(), InFlight: active, Recent: recent}) {
		return
	}
	interval := s.liveKeepalive
	if interval <= 0 {
		interval = keepalive
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-events:
			if !ok || !send(w, rc, ev.Type, ev.Entry) {
				return
			}
		case <-tick.C:
			if !send(w, rc, "ping", LivePing{Now: s.Now()}) {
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
