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

const keepalive = 15 * time.Second

func (s *Server) liveEvents(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // nginx must not buffer the stream
	rc := http.NewResponseController(w)

	// Subscribe first so nothing falls between the snapshot and the events;
	// an entry may then arrive twice, which its id makes harmless.
	events, cancel := s.Live.Subscribe()
	defer cancel()
	active, recent := s.Live.Snapshot()
	if !send(w, rc, "snapshot", LiveSnapshot{Now: s.Now(), InFlight: active, Recent: recent}) {
		return
	}
	tick := time.NewTicker(keepalive)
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
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil || rc.Flush() != nil {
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
