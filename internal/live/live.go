package live

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/usage"
)

const (
	RecentSize     = 80
	maxSubscribers = 32
)

var (
	ErrClosed             = errors.New("live feed closed")
	ErrTooManySubscribers = errors.New("too many live subscribers")
)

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
	CostMicros  *int64 `json:"cost_micros"`
	ScrubHits   int    `json:"scrub_hits,omitempty"`
	ScrubAction string `json:"scrub_action,omitempty"`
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
	closed   bool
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
	now := f.now()
	f.rollPeak(now)
	f.seq++
	e.ID, e.InFlight = f.seq, true
	f.active[e.ID] = e
	if n := len(f.active); n > f.peak {
		f.peak, f.peakTime = n, now
	}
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

// An entry with ID 0 is a local router response (rejection or health probe):
// it gets an id and goes straight to the finished list.
func (f *Feed) End(e Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollPeak(f.now())
	if e.ID == 0 {
		f.seq++
		e.ID = f.seq
	}
	delete(f.active, e.ID)
	e.InFlight = false
	f.recent = append(f.recent, e)
	if len(f.recent) > RecentSize {
		f.recent = f.recent[len(f.recent)-RecentSize:]
	}
	f.publish(Event{Type: "end", Entry: e})
}

// Seed preloads finished entries (oldest first) at startup without publishing.
func (f *Feed) Seed(entries []Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(entries) > RecentSize {
		entries = entries[len(entries)-RecentSize:]
	}
	for _, e := range entries {
		f.seq++
		e.ID = f.seq
		e.InFlight = false
		f.recent = append(f.recent, e)
	}
	if len(f.recent) > RecentSize {
		f.recent = f.recent[len(f.recent)-RecentSize:]
	}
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
	f.rollPeak(f.now())
	return f.peak, f.peakTime
}

func (f *Feed) rollPeak(now time.Time) {
	if sameDay(f.peakDay, now) {
		return
	}
	f.peakDay = now
	if n := len(f.active); n > 0 {
		f.peak, f.peakTime = n, startOfDay(now)
	} else {
		f.peak, f.peakTime = 0, time.Time{}
	}
}

func sameDay(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return false
	}
	ay, am, ad := a.In(b.Location()).Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

func startOfDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// Close closes every active subscriber channel and causes future Subscribe
// calls to return closed immediately so SSE handlers can exit on shutdown.
func (f *Feed) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	f.closed = true
	for ch := range f.subs {
		delete(f.subs, ch)
		close(ch)
	}
}

// A subscriber that falls behind is dropped and its channel closed; it should
// reconnect and take a new snapshot. Call cancel when done.
func (f *Feed) Subscribe() (events <-chan Event, cancel func()) {
	events, cancel, _ = f.TrySubscribe()
	return events, cancel
}

// TrySubscribe behaves like Subscribe but reports ErrClosed after Close or
// ErrTooManySubscribers when the concurrent subscriber limit is reached.
func (f *Feed) TrySubscribe() (events <-chan Event, cancel func(), err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		ch := make(chan Event)
		close(ch)
		return ch, func() {}, ErrClosed
	}
	if len(f.subs) >= maxSubscribers {
		ch := make(chan Event)
		close(ch)
		return ch, func() {}, ErrTooManySubscribers
	}
	ch := make(chan Event, 256)
	f.subs[ch] = struct{}{}
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := f.subs[ch]; ok {
			delete(f.subs, ch)
			close(ch)
		}
	}, nil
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
