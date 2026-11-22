package live

import (
	"cmp"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/usage"
)

const recentSize = 80

// Entry must never hold request or response content.
type Entry struct {
	ID        int64     `json:"id"`
	RequestID string    `json:"request_id"`
	TS        time.Time `json:"ts"`
	Key       string    `json:"key"`
	Client    string    `json:"client"` // User-Agent product, e.g. claude-cli/2.1.3
	Route     string    `json:"route"`
	Stream    bool      `json:"stream"`
	Model     string    `json:"model"`
	Upstream  string    `json:"upstream"`
	Account   string    `json:"account"`
	Sticky    string    `json:"sticky"`
	InFlight  bool      `json:"in_flight"`

	// Milliseconds to the first output, set when it arrives; null before.
	TTFTMS *int64 `json:"ttft_ms"`

	// Set when the attempt ends.
	Status     int    `json:"status"`
	Outcome    string `json:"outcome,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	usage.Tokens
	CostMicros *int64 `json:"cost_micros"`
}

// Type is "start", "output" (the attempt's first output) or "end".
type Event struct {
	Type  string `json:"type"`
	Entry Entry  `json:"entry"`
}

type Feed struct {
	now func() time.Time

	mu       sync.Mutex
	seq      int64
	active   map[int64]Entry
	recent   []Entry // oldest first
	subs     map[chan Event]struct{}
	peak     int
	peakDay  time.Time
	peakTime time.Time
}

func New(now func() time.Time) *Feed {
	return &Feed{now: now, active: map[int64]Entry{}, subs: map[chan Event]struct{}{}}
}

func (f *Feed) Start(e Entry) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	e.ID, e.InFlight = f.seq, true
	f.active[e.ID] = e
	f.notePeak()
	f.publish(Event{Type: "start", Entry: e})
	return e.ID
}

// Output records the first output of an attempt in flight, ttft after it
// started. Later calls and attempts no longer in flight change nothing.
func (f *Feed) Output(id int64, ttft time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.active[id]
	if !ok || e.TTFTMS != nil {
		return
	}
	e.TTFTMS = new(ttft.Milliseconds())
	f.active[id] = e
	f.publish(Event{Type: "output", Entry: e})
}

// An entry with ID 0 is a router rejection: it gets an id and goes straight
// to the finished list.
func (f *Feed) End(e Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e.ID == 0 {
		f.seq++
		e.ID = f.seq
	}
	delete(f.active, e.ID)
	e.InFlight = false
	f.recent = append(f.recent, e)
	if len(f.recent) > recentSize {
		f.recent = f.recent[len(f.recent)-recentSize:]
	}
	f.publish(Event{Type: "end", Entry: e})
}

// Snapshot lists both oldest first.
func (f *Feed) Snapshot() (active, recent []Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	active = slices.SortedFunc(maps.Values(f.active), func(a, b Entry) int { return cmp.Compare(a.ID, b.ID) })
	return append([]Entry{}, active...), append([]Entry{}, f.recent...)
}

func (f *Feed) InFlight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.active)
}

// Peak is today's highest in-flight count and when it was reached.
func (f *Feed) Peak() (int, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !sameDay(f.peakDay, f.now()) {
		return len(f.active), time.Time{}
	}
	return f.peak, f.peakTime
}

func (f *Feed) notePeak() {
	now := f.now()
	if !sameDay(f.peakDay, now) {
		f.peak, f.peakDay = 0, now
	}
	if n := len(f.active); n > f.peak {
		f.peak, f.peakTime = n, now
	}
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// A subscriber that falls behind is dropped and its channel closed; it should
// reconnect and take a new snapshot. Call cancel when done.
func (f *Feed) Subscribe() (events <-chan Event, cancel func()) {
	ch := make(chan Event, 256)
	f.mu.Lock()
	f.subs[ch] = struct{}{}
	f.mu.Unlock()
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.subs[ch]; ok {
			delete(f.subs, ch)
			close(ch)
		}
	}
}

// publish must be called with f.mu held.
func (f *Feed) publish(ev Event) {
	for ch := range f.subs {
		select {
		case ch <- ev:
		default:
			delete(f.subs, ch)
			close(ch)
		}
	}
}
