package live

import (
	"errors"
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
	if len(recent) != RecentSize || recent[0].ID != 21 || recent[79].ID != 100 {
		t.Errorf("recent holds %d entries, %d..%d", len(recent), recent[0].ID, recent[len(recent)-1].ID)
	}
}

func TestSeed(t *testing.T) {
	f := New(time.Now)
	events, cancel := f.Subscribe()
	defer cancel()

	seed := make([]Entry, RecentSize+5)
	for i := range seed {
		seed[i] = Entry{RequestID: "s", InFlight: true, Status: 200, Outcome: "completed"}
	}
	seed[5].RequestID = "first-kept"
	seed[len(seed)-1].RequestID = "last-kept"
	f.Seed(seed)

	select {
	case ev := <-events:
		t.Fatalf("Seed published unexpected event %+v", ev)
	default:
	}

	active, recent := f.Snapshot()
	if len(active) != 0 || len(recent) != RecentSize {
		t.Fatalf("active=%d recent=%d, want 0/%d", len(active), len(recent), RecentSize)
	}
	if recent[0].RequestID != "first-kept" || recent[0].ID != 1 || recent[0].InFlight {
		t.Errorf("recent[0] = %+v", recent[0])
	}
	if recent[RecentSize-1].RequestID != "last-kept" || recent[RecentSize-1].ID != RecentSize {
		t.Errorf("recent[last] = %+v", recent[RecentSize-1])
	}
	if peak, _ := f.Peak(); peak != 0 {
		t.Errorf("peak = %d, want 0", peak)
	}

	id := f.Start(Entry{RequestID: "live-1"})
	if id != RecentSize+1 {
		t.Errorf("first live Start ID = %d, want %d", id, RecentSize+1)
	}
	f.End(Entry{ID: id, RequestID: "live-1", Status: 200, Outcome: "completed"})
	_, recent = f.Snapshot()
	if len(recent) != RecentSize || recent[RecentSize-1].RequestID != "live-1" || recent[RecentSize-1].ID != RecentSize+1 {
		t.Errorf("post-live recent tail = %+v", recent[len(recent)-1])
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

func TestPeakAcrossMidnight(t *testing.T) {
	now := time.Date(2026, 11, 22, 23, 59, 0, 0, time.UTC)
	f := New(func() time.Time { return now })
	a := f.Start(Entry{RequestID: "r1"})
	b := f.Start(Entry{RequestID: "r2"})
	f.End(Entry{ID: a, RequestID: "r1"})

	// Cross midnight while r2 is still in flight.
	now = time.Date(2026, 11, 23, 0, 1, 0, 0, time.UTC)
	peak, at := f.Peak()
	wantMidnight := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	if peak != 1 || !at.Equal(wantMidnight) {
		t.Fatalf("after midnight with 1 active: peak=%d at=%v; want 1 at %v", peak, at, wantMidnight)
	}

	// Ending r2 does not erase today's peak.
	now = time.Date(2026, 11, 23, 0, 2, 0, 0, time.UTC)
	f.End(Entry{ID: b, RequestID: "r2"})
	peak, at = f.Peak()
	if peak != 1 || !at.Equal(wantMidnight) {
		t.Errorf("after ending carried-over attempt: peak=%d at=%v; want 1 at %v", peak, at, wantMidnight)
	}

	// Cross another midnight with nothing in flight.
	now = time.Date(2026, 11, 24, 0, 1, 0, 0, time.UTC)
	peak, at = f.Peak()
	if peak != 0 || !at.IsZero() {
		t.Errorf("empty new day: peak=%d at=%v; want 0, zero", peak, at)
	}
}

func TestCloseAndSubscriberCap(t *testing.T) {
	f := New(time.Now)
	cancels := make([]func(), 0, maxSubscribers)
	var first <-chan Event
	for i := range maxSubscribers {
		ch, cancel, err := f.TrySubscribe()
		if err != nil {
			t.Fatalf("subscriber %d: %v", i, err)
		}
		if i == 0 {
			first = ch
		}
		cancels = append(cancels, cancel)
	}
	if ch, cancel, err := f.TrySubscribe(); !errors.Is(err, ErrTooManySubscribers) {
		t.Fatalf("over cap: err = %v, want ErrTooManySubscribers", err)
	} else {
		defer cancel()
		if _, ok := <-ch; ok {
			t.Error("over-cap channel should be closed")
		}
	}

	// Free one slot, then subscribe again.
	cancels[maxSubscribers-1]()
	ch, cancel, err := f.TrySubscribe()
	if err != nil {
		t.Fatalf("after freeing slot: %v", err)
	}
	defer cancel()

	f.Close()
	f.Close() // idempotent
	if _, ok := <-first; ok {
		t.Error("active subscriber not closed by Close")
	}
	if _, ok := <-ch; ok {
		t.Error("second subscriber not closed by Close")
	}
	if after, stop := f.Subscribe(); after != nil {
		defer stop()
		if _, ok := <-after; ok {
			t.Error("Subscribe after Close should return closed channel")
		}
	}
	if _, _, err := f.TrySubscribe(); !errors.Is(err, ErrClosed) {
		t.Errorf("TrySubscribe after Close: err = %v, want ErrClosed", err)
	}
	for _, c := range cancels {
		c()
	}
}
