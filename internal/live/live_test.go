package live

import (
	"testing"
	"time"
)

func TestFeed(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	f := New(func() time.Time { return now })
	events, cancel := f.Subscribe()
	defer cancel()

	a := f.Start(Entry{RequestID: "r1", Model: "m"})
	b := f.Start(Entry{RequestID: "r2"})
	if f.InFlight() != 2 {
		t.Fatalf("in flight = %d", f.InFlight())
	}
	f.End(Entry{ID: a, RequestID: "r1", Status: 200, Outcome: "completed"})
	f.End(Entry{RequestID: "r3", Status: 429, Outcome: "rejected"}) // a rejection: never in flight

	for i, want := range []string{"start", "start", "end", "end"} {
		ev := <-events
		if ev.Type != want {
			t.Fatalf("event %d = %s, want %s", i, ev.Type, want)
		}
		if ev.Type == "start" && !ev.Entry.InFlight || ev.Type == "end" && ev.Entry.InFlight {
			t.Errorf("event %d in_flight = %v", i, ev.Entry.InFlight)
		}
	}
	active, recent := f.Snapshot()
	if len(active) != 1 || active[0].ID != b {
		t.Errorf("active = %+v", active)
	}
	if len(recent) != 2 || recent[0].ID != a || recent[1].RequestID != "r3" || recent[1].ID == 0 {
		t.Errorf("recent = %+v", recent)
	}
	if peak, at := f.Peak(); peak != 2 || !at.Equal(now) {
		t.Errorf("peak = %d at %v", peak, at)
	}
}

func TestOutput(t *testing.T) {
	f := New(time.Now)
	id := f.Start(Entry{RequestID: "r1"})
	events, cancel := f.Subscribe()
	defer cancel()

	f.Output(id, 1500*time.Millisecond)
	f.Output(id, 2*time.Second) // only the first output counts
	f.Output(id+1, time.Second) // not in flight
	ev := <-events
	if ev.Type != "output" || ev.Entry.ID != id || !ev.Entry.InFlight || ev.Entry.TTFTMS == nil || *ev.Entry.TTFTMS != 1500 {
		t.Fatalf("event = %+v", ev)
	}
	if active, _ := f.Snapshot(); len(active) != 1 || active[0].TTFTMS == nil || *active[0].TTFTMS != 1500 {
		t.Errorf("active = %+v", active)
	}
	f.End(Entry{ID: id, RequestID: "r1"})
	f.Output(id, time.Second) // ended
	if ev := <-events; ev.Type != "end" {
		t.Errorf("event = %+v, want the end", ev)
	}
	select {
	case ev := <-events:
		t.Errorf("unexpected event %+v", ev)
	default:
	}
}

func TestRecentKeepsTheLast80(t *testing.T) {
	f := New(time.Now)
	for range 100 {
		f.End(Entry{RequestID: "r"})
	}
	_, recent := f.Snapshot()
	if len(recent) != recentSize || recent[0].ID != 21 || recent[79].ID != 100 {
		t.Errorf("recent holds %d entries, %d..%d", len(recent), recent[0].ID, recent[len(recent)-1].ID)
	}
}

func TestSlowSubscriberIsDropped(t *testing.T) {
	f := New(time.Now)
	events, cancel := f.Subscribe()
	defer cancel()
	for range 300 {
		f.End(Entry{})
	}
	n := 0
	for range events {
		n++
	}
	if n != 256 {
		t.Errorf("received %d events before the channel closed, want the 256 buffered", n)
	}
}
