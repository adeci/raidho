package ledger

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/usage"
)

type Totals struct {
	Requests       int64 `json:"requests"` // distinct request ids
	Attempts       int64 `json:"attempts"`
	Sessions       int64 `json:"sessions"`
	Input          int64 `json:"input"`
	CacheRead      int64 `json:"cache_read"`
	CacheWrite     int64 `json:"cache_write"`
	CacheWriteLong int64 `json:"cache_write_long"`
	Output         int64 `json:"output"`
	Reasoning      int64 `json:"reasoning"`
	CostMicros     int64 `json:"cost_micros"`
	// Unpriced counts rows with tokens but no known price. CostMicros leaves
	// them out.
	Unpriced         int64 `json:"unpriced"`
	Failed           int64 `json:"failed"`
	ScrubbedRequests int64 `json:"scrubbed_requests,omitempty"`
}

func (t *Totals) dest() []any {
	return []any{
		&t.Requests, &t.Attempts, &t.Sessions, &t.Input, &t.CacheRead, &t.CacheWrite,
		&t.CacheWriteLong, &t.Output, &t.Reasoning, &t.CostMicros, &t.Unpriced, &t.Failed, &t.ScrubbedRequests,
	}
}

// SQL fragments over attempts aliased a.
const (
	trafficCond = `(a.outcome != 'probe' AND COALESCE(a.error_code, '') != 'client_fallback')`
	failedCond  = `(a.outcome IN ('failed', 'truncated', 'upstream_error', 'rejected') AND COALESCE(a.error_code, '') != 'client_fallback')`
	// unpricedCond must match the attempts_unpriced partial index.
	unpricedCond = `a.cost_micros IS NULL AND (a.input IS NOT NULL OR a.output IS NOT NULL)`
	// tokensSum sums the disjoint token classes; output already includes reasoning.
	tokensSum  = `COALESCE(SUM(a.input), 0) + COALESCE(SUM(a.cache_read), 0) + COALESCE(SUM(a.cache_write), 0) + COALESCE(SUM(a.cache_write_long), 0) + COALESCE(SUM(a.output), 0)`
	totalsCols = `COUNT(DISTINCT a.request_id), COUNT(*), COUNT(DISTINCT NULLIF(a.session, '')),
		COALESCE(SUM(a.input), 0), COALESCE(SUM(a.cache_read), 0), COALESCE(SUM(a.cache_write), 0),
		COALESCE(SUM(a.cache_write_long), 0), COALESCE(SUM(a.output), 0), COALESCE(SUM(a.reasoning), 0),
		COALESCE(SUM(a.cost_micros), 0), COALESCE(SUM(` + unpricedCond + `), 0), COALESCE(SUM(` + failedCond + `), 0),
		COUNT(DISTINCT CASE WHEN a.scrub_hits > 0 THEN a.request_id END)`
	eventCols = `
		COALESCE(SUM(a.status IN (503, 529) OR a.error_code LIKE '%overload%' OR a.error_code LIKE '%capacity%' OR a.error_code = 'slow_down'), 0),
		COALESCE(SUM(a.outcome != 'rejected' AND (a.status = 429 OR a.error_code LIKE '%usage_limit%' OR a.error_code LIKE '%quota%')), 0),
		COALESCE(SUM(a.error_code IN ('refusal', 'content_filter', 'client_not_allowed') OR a.error_code LIKE '%policy%' OR a.error_code LIKE '%safety%'), 0),
		COALESCE(SUM(a.outcome = 'rejected' AND a.error_code = 'pool_saturated'), 0)`
	keyJoin     = ` LEFT JOIN keys k ON k.id = a.key_id`
	accountJoin = ` LEFT JOIN accounts ac ON ac.id = a.account_id`
	// Reused revoked key names and deleted account aliases (or aliases that
	// match a static upstream name) carry their row id so Usage groups and
	// Filter lookups stay unambiguous.
	keyNameExpr = `CASE
		WHEN k.id IS NULL THEN NULL
		WHEN k.revoked_at IS NOT NULL AND EXISTS (SELECT 1 FROM keys k2 WHERE k2.name = k.name AND k2.id != k.id)
			THEN k.name || ' (#' || k.id || ')'
		ELSE k.name
	END`
	accountNameExpr = `CASE
		WHEN ac.id IS NULL THEN NULL
		WHEN (ac.deleted_at IS NOT NULL AND EXISTS (SELECT 1 FROM accounts ac2 WHERE ac2.alias = ac.alias AND ac2.id != ac.id))
			OR EXISTS (SELECT 1 FROM static_upstreams su WHERE su.name = ac.alias)
			THEN ac.alias || ' (#' || ac.id || ')'
		ELSE ac.alias
	END`
)

// Events counts the outcome strip's classes.
type Events struct {
	Overloaded int64 `json:"overloaded"`
	Quota      int64 `json:"quota"`
	Policy     int64 `json:"policy"`
	Saturated  int64 `json:"saturated"`
}

func (e *Events) dest() []any { return []any{&e.Overloaded, &e.Quota, &e.Policy, &e.Saturated} }

// Filter selects ledger rows; zero fields match everything.
type Filter struct {
	Since, Until time.Time
	Key          string // key name (or disambiguated revoked label)
	Model        string // as clients name it
	// Account is an OAuth account's alias (or disambiguated deleted label) or a
	// static upstream's name.
	Account   string
	RequestID string
	Scrubbed  bool
}

func (f Filter) where() (string, []any) {
	conds := []string{"a.ts >= ?"}
	args := []any{f.Since.UnixMilli()}
	if !f.Until.IsZero() {
		conds, args = append(conds, "a.ts < ?"), append(args, f.Until.UnixMilli())
	}
	if f.Key != "" {
		conds = append(conds, `a.key_id IN (SELECT k.id FROM keys k WHERE (`+keyNameExpr+`) = ?)`)
		args = append(args, f.Key)
	}
	if f.Model != "" {
		conds, args = append(conds, "a.model = ?"), append(args, f.Model)
	}
	if f.Account != "" {
		conds = append(conds, `(a.account_id IN (SELECT ac.id FROM accounts ac WHERE (`+accountNameExpr+`) = ?) OR (a.account_id IS NULL AND a.upstream = ?))`)
		args = append(args, f.Account, f.Account)
	}
	if f.RequestID != "" {
		conds, args = append(conds, "a.request_id = ?"), append(args, f.RequestID)
	}
	if f.Scrubbed {
		conds = append(conds, "a.scrub_hits > 0")
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// StartOfDay and StartOfMonth use t's zone, so "today" and "this month" follow
// the server.
func StartOfDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

func StartOfMonth(t time.Time) time.Time {
	y, m, _ := t.Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, t.Location())
}

func (l *Ledger) totals(ctx context.Context, f Filter) (Totals, error) {
	where, args := f.where()
	var t Totals
	if err := l.db.QueryRowContext(ctx, `SELECT `+totalsCols+` FROM attempts a`+where+` AND `+trafficCond, args...).Scan(t.dest()...); err != nil {
		return Totals{}, fmt.Errorf("totals: %w", err)
	}
	return t, nil
}

type Headline struct {
	Now         time.Time `json:"now"`
	Today       Totals    `json:"today"`
	TodayEvents Events    `json:"-"`
	Month       Totals    `json:"month"`
	Seq         int64     `json:"totals_seq"`
}

func (l *Ledger) Headline(ctx context.Context) (Headline, error) {
	l.headMu.Lock()
	defer l.headMu.Unlock()

	now := l.now()
	day := StartOfDay(now)
	rev := l.rev.Load()
	var maxID int64
	if err := l.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM attempts`).Scan(&maxID); err != nil {
		return Headline{}, fmt.Errorf("headline max id: %w", err)
	}
	if l.head.valid && l.head.rev == rev && l.head.maxID == maxID && l.head.day.Equal(day) {
		return Headline{
			Now:         now,
			Today:       l.head.today,
			TodayEvents: l.head.todayEvents,
			Month:       l.head.month,
			Seq:         l.head.seq,
		}, nil
	}

	var today Totals
	var events Events
	where, args := Filter{Since: day, Until: day.AddDate(0, 0, 1)}.where()
	if err := l.db.QueryRowContext(ctx, `SELECT `+totalsCols+`, `+eventCols+` FROM attempts a`+where+` AND `+trafficCond, args...).
		Scan(append(today.dest(), events.dest()...)...); err != nil {
		return Headline{}, fmt.Errorf("today: %w", err)
	}
	monthStart := StartOfMonth(now)
	month, err := l.totals(ctx, Filter{Since: monthStart, Until: monthStart.AddDate(0, 1, 0)})
	if err != nil {
		return Headline{}, err
	}

	l.head = headlineCache{
		valid:       true,
		rev:         rev,
		maxID:       maxID,
		day:         day,
		seq:         l.head.seq + 1,
		today:       today,
		todayEvents: events,
		month:       month,
	}
	return Headline{
		Now:         now,
		Today:       today,
		TodayEvents: events,
		Month:       month,
		Seq:         l.head.seq,
	}, nil
}

type Overview struct {
	Now         time.Time `json:"-"`
	Today       Totals    `json:"today"`
	TodayEvents Events    `json:"today_events"`
	Month       Totals    `json:"month"`
	Last60s     Totals    `json:"last_60s"`
	// Activity covers the requested timeframe (default 1h) in uniform buckets,
	// oldest first. Quarters cover the last 12 hours in 15-minute buckets,
	// oldest first.
	Activity  Activity  `json:"activity"`
	Quarters  []Quarter `json:"quarters"`
	TotalsSeq int64     `json:"totals_seq,omitempty"`
}

// Activity is a time-bucketed activity series for the overview chart.
type Activity struct {
	Span     string   `json:"span"`
	BucketMS int64    `json:"bucket_ms"`
	Buckets  []Minute `json:"buckets"`
}

// ValidActivitySpan reports whether span is a supported OverviewSpan timeframe.
func ValidActivitySpan(span string) bool {
	switch span {
	case "1h", "6h", "24h", "7d", "30d":
		return true
	}
	return false
}

// Minute.Attempts, TokensByUpstream and CostByUpstream are by upstream. Router
// rejections count only in Rejected, Failed and Events.
type Minute struct {
	T                time.Time        `json:"t"`
	Attempts         map[string]int64 `json:"attempts"`
	TokensByUpstream map[string]int64 `json:"tokens_by_upstream,omitempty"`
	CostByUpstream   map[string]int64 `json:"cost_by_upstream,omitempty"`
	Rejected         int64            `json:"rejected"`
	Failed           int64            `json:"failed"`
	Events           Events           `json:"events"`
}

type Quarter struct {
	T        time.Time        `json:"t"`
	Attempts map[string]int64 `json:"attempts"`
}

func (l *Ledger) Overview(ctx context.Context) (Overview, error) {
	return l.OverviewSpan(ctx, "1h")
}

func (l *Ledger) OverviewSpan(ctx context.Context, span string) (Overview, error) {
	if span == "" {
		span = "1h"
	}
	if !ValidActivitySpan(span) {
		return Overview{}, fmt.Errorf("activity span %q: want 1h, 6h, 24h, 7d or 30d", span)
	}
	h, err := l.Headline(ctx)
	if err != nil {
		return Overview{}, err
	}
	now := h.Now
	o := Overview{
		Now:         now,
		Today:       h.Today,
		TodayEvents: h.TodayEvents,
		Month:       h.Month,
		TotalsSeq:   h.Seq,
	}
	if o.Last60s, err = l.totals(ctx, Filter{Since: now.Add(-time.Minute)}); err != nil {
		return o, err
	}
	if o.Activity, err = l.activity(ctx, now, span); err != nil {
		return o, err
	}
	if o.Quarters, err = l.quarters(ctx, now); err != nil {
		return o, err
	}
	return o, nil
}

type bucketWindow struct {
	start    time.Time
	end      time.Time
	bucketMS int64
	times    []time.Time
	dayIndex map[string]int // non-nil only for local-day spans ("30d")
}

func newBucketWindow(now time.Time, span string) (bucketWindow, error) {
	fixed := func(bucket time.Duration, count int) bucketWindow {
		end := now.Truncate(bucket).Add(bucket)
		start := end.Add(-time.Duration(count) * bucket)
		times := make([]time.Time, count)
		for i := range times {
			times[i] = start.Add(time.Duration(i) * bucket)
		}
		return bucketWindow{start: start, end: end, bucketMS: bucket.Milliseconds(), times: times}
	}
	switch span {
	case "1h":
		return fixed(3*time.Minute, 20), nil
	case "6h":
		return fixed(10*time.Minute, 36), nil
	case "24h":
		return fixed(30*time.Minute, 48), nil
	case "7d":
		return fixed(3*time.Hour, 56), nil
	case "30d":
		today := StartOfDay(now)
		start := today.AddDate(0, 0, -29)
		end := today.AddDate(0, 0, 1)
		times := make([]time.Time, 30)
		index := make(map[string]int, 30)
		for i := range times {
			d := start.AddDate(0, 0, i)
			times[i] = d
			index[d.Format(time.DateOnly)] = i
		}
		return bucketWindow{
			start: start, end: end, bucketMS: (24 * time.Hour).Milliseconds(),
			times: times, dayIndex: index,
		}, nil
	default:
		return bucketWindow{}, fmt.Errorf("activity span %q: want 1h, 6h, 24h, 7d or 30d", span)
	}
}

func (l *Ledger) activity(ctx context.Context, now time.Time, span string) (Activity, error) {
	w, err := newBucketWindow(now, span)
	if err != nil {
		return Activity{}, err
	}
	var buckets []Minute
	if w.dayIndex != nil {
		buckets, err = l.dayBuckets(ctx, w)
	} else {
		buckets, err = l.fixedBuckets(ctx, w)
	}
	if err != nil {
		return Activity{}, err
	}
	return Activity{Span: span, BucketMS: w.bucketMS, Buckets: buckets}, nil
}

func (l *Ledger) fixedBuckets(ctx context.Context, w bucketWindow) ([]Minute, error) {
	out := make([]Minute, len(w.times))
	for i, t := range w.times {
		out[i] = Minute{T: t, Attempts: map[string]int64{}}
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT (a.ts - ?) / ?, a.upstream, COUNT(*), COALESCE(SUM(`+failedCond+`), 0), `+tokensSum+`, COALESCE(SUM(a.cost_micros), 0), `+eventCols+`
		FROM attempts a WHERE a.ts >= ? AND a.ts < ? AND `+trafficCond+` GROUP BY 1, 2`,
		w.start.UnixMilli(), w.bucketMS, w.start.UnixMilli(), w.end.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("activity buckets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i, n, failed, tok, cost int64
		var name string
		var ev Events
		if err := rows.Scan(append([]any{&i, &name, &n, &failed, &tok, &cost}, ev.dest()...)...); err != nil {
			return nil, fmt.Errorf("activity buckets: %w", err)
		}
		if i < 0 || i >= int64(len(out)) {
			continue
		}
		addBucketRow(&out[i], name, n, failed, tok, cost, ev)
	}
	return out, rows.Err()
}

func (l *Ledger) dayBuckets(ctx context.Context, w bucketWindow) ([]Minute, error) {
	out := make([]Minute, len(w.times))
	for i, t := range w.times {
		out[i] = Minute{T: t, Attempts: map[string]int64{}}
	}
	expr, ok, err := l.dayExpr(ctx, Filter{Since: w.start, Until: w.end})
	if err != nil {
		return nil, err
	}
	if !ok {
		return out, nil
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT `+expr+`, a.upstream, COUNT(*), COALESCE(SUM(`+failedCond+`), 0), `+tokensSum+`, COALESCE(SUM(a.cost_micros), 0), `+eventCols+`
		FROM attempts a WHERE a.ts >= ? AND a.ts < ? AND `+trafficCond+` GROUP BY 1, 2`,
		w.start.UnixMilli(), w.end.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("activity daily buckets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day, name string
		var n, failed, tok, cost int64
		var ev Events
		if err := rows.Scan(append([]any{&day, &name, &n, &failed, &tok, &cost}, ev.dest()...)...); err != nil {
			return nil, fmt.Errorf("activity daily buckets: %w", err)
		}
		i, ok := w.dayIndex[day]
		if !ok {
			continue
		}
		addBucketRow(&out[i], name, n, failed, tok, cost, ev)
	}
	return out, rows.Err()
}

func addBucketRow(m *Minute, upstream string, n, failed, tok, cost int64, ev Events) {
	if upstream == "" {
		m.Rejected += n
	} else {
		m.Attempts[upstream] += n
		if tok > 0 {
			if m.TokensByUpstream == nil {
				m.TokensByUpstream = map[string]int64{}
			}
			m.TokensByUpstream[upstream] += tok
		}
		if cost > 0 {
			if m.CostByUpstream == nil {
				m.CostByUpstream = map[string]int64{}
			}
			m.CostByUpstream[upstream] += cost
		}
	}
	m.Failed += failed
	m.Events.Overloaded += ev.Overloaded
	m.Events.Quota += ev.Quota
	m.Events.Policy += ev.Policy
	m.Events.Saturated += ev.Saturated
}

func (l *Ledger) quarters(ctx context.Context, now time.Time) ([]Quarter, error) {
	const quarter = 15 * time.Minute
	end := now.Truncate(quarter).Add(quarter)
	start := end.Add(-12 * time.Hour)
	out := make([]Quarter, 48)
	for i := range out {
		out[i] = Quarter{T: start.Add(time.Duration(i) * quarter), Attempts: map[string]int64{}}
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT (a.ts - ?) / 900000, a.upstream, COUNT(*)
		FROM attempts a WHERE a.ts >= ? AND a.ts < ? AND a.upstream != '' GROUP BY 1, 2`,
		start.UnixMilli(), start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("traffic per quarter hour: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i, n int64
		var name string
		if err := rows.Scan(&i, &name, &n); err != nil {
			return nil, fmt.Errorf("traffic per quarter hour: %w", err)
		}
		if i >= 0 && i < 48 {
			out[i].Attempts[name] += n
		}
	}
	return out, rows.Err()
}

type Group struct {
	Label string `json:"label"`
	Totals
}

// Usage groups the filtered rows by "key", "model", "account" or "day".
// Groups come busiest first, days in order.
func (l *Ledger) Usage(ctx context.Context, f Filter, by string) ([]Group, Totals, error) {
	groups, err := l.usageGroups(ctx, f, by)
	if err != nil {
		return nil, Totals{}, err
	}
	if len(groups) == 0 {
		return groups, Totals{}, nil
	}
	total, err := l.totals(ctx, f)
	return groups, total, err
}

// ModelTotals returns per-model totals since t without the grand-total scan.
func (l *Ledger) ModelTotals(ctx context.Context, since time.Time) ([]Group, error) {
	return l.usageGroups(ctx, Filter{Since: since}, "model")
}

func (l *Ledger) usageGroups(ctx context.Context, f Filter, by string) ([]Group, error) {
	where, args := f.where()
	var label, join, order string
	switch by {
	case "key":
		label, join, order = `COALESCE(`+keyNameExpr+`, '(none)')`, keyJoin, `a.key_id`
	case "model":
		label, order = `COALESCE(NULLIF(a.model, ''), '(none)')`, `a.model`
	case "account":
		label, join, order = `COALESCE(`+accountNameExpr+`, NULLIF(a.upstream, ''), '(router)')`, accountJoin, `a.upstream, a.account_id`
	case "day":
		expr, ok, err := l.dayExpr(ctx, f)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		label, order = expr, `1`
	default:
		return nil, fmt.Errorf("group by %q: want key, model, account or day", by)
	}
	sort := `ORDER BY 11 DESC, 3 DESC` // cost, then attempts
	if by == "day" {
		sort = `ORDER BY 1`
	}
	rows, err := l.db.QueryContext(ctx, `SELECT `+label+`, `+totalsCols+` FROM attempts a`+join+where+` AND `+trafficCond+` GROUP BY `+order+` `+sort, args...)
	if err != nil {
		return nil, fmt.Errorf("usage by %s: %w", by, err)
	}
	defer rows.Close()
	var groups []Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(append([]any{&g.Label}, g.dest()...)...); err != nil {
			return nil, fmt.Errorf("usage by %s: %w", by, err)
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

// dayExpr maps a.ts (Unix ms) to YYYY-MM-DD in l.now()'s timezone across any
// DST transitions in the filtered range.
func (l *Ledger) dayExpr(ctx context.Context, f Filter) (expr string, ok bool, err error) {
	loc := l.now().Location()
	var minMS, maxMS int64
	if !f.Since.IsZero() && !f.Until.IsZero() && f.Until.Sub(f.Since) <= 5*365*24*time.Hour {
		if !f.Until.After(f.Since) {
			return "", false, nil
		}
		minMS, maxMS = f.Since.UnixMilli(), f.Until.UnixMilli()-1
	} else {
		where, args := f.where()
		var lo, hi sql.NullInt64
		if err := l.db.QueryRowContext(ctx, `SELECT MIN(a.ts), MAX(a.ts) FROM attempts a`+where+` AND `+trafficCond, args...).Scan(&lo, &hi); err != nil {
			return "", false, fmt.Errorf("usage by day range: %w", err)
		}
		if !lo.Valid {
			return "", false, nil
		}
		minMS, maxMS = lo.Int64, hi.Int64
	}
	type span struct {
		untilMS int64
		offset  int
	}
	var spans []span
	t := time.UnixMilli(minMS).In(loc)
	for {
		_, offset := t.Zone()
		_, end := t.ZoneBounds()
		if end.IsZero() || !end.After(t) || end.UnixMilli() > maxMS {
			spans = append(spans, span{offset: offset})
			break
		}
		spans = append(spans, span{untilMS: end.UnixMilli(), offset: offset})
		t = end.In(loc)
	}
	if len(spans) == 1 {
		return fmt.Sprintf(`date(a.ts / 1000 + (%d), 'unixepoch')`, spans[0].offset), true, nil
	}
	var b strings.Builder
	b.WriteString("CASE")
	for _, sp := range spans[:len(spans)-1] {
		fmt.Fprintf(&b, ` WHEN a.ts < %d THEN date(a.ts / 1000 + (%d), 'unixepoch')`, sp.untilMS, sp.offset)
	}
	fmt.Fprintf(&b, ` ELSE date(a.ts / 1000 + (%d), 'unixepoch') END`, spans[len(spans)-1].offset)
	return b.String(), true, nil
}

// ValidUsageSeriesSpan reports whether span is a supported UsageSeries timeframe.
func ValidUsageSeriesSpan(span string) bool {
	switch span {
	case "24h", "7d", "30d":
		return true
	}
	return false
}

type UsageSeries struct {
	Now      time.Time         `json:"now"`
	TZ       string            `json:"tz,omitempty"`
	TZAbbr   string            `json:"tz_abbr,omitempty"`
	Span     string            `json:"span"`
	By       string            `json:"by"`
	BucketMS int64             `json:"bucket_ms"`
	Buckets  []int64           `json:"buckets"`
	Items    []UsageSeriesItem `json:"items"`
	Flame    []FlameGroup      `json:"flame"`
}

type UsageSeriesItem struct {
	Key        string  `json:"key"`
	Upstream   string  `json:"upstream,omitempty"`
	Color      string  `json:"color,omitempty"`
	RevokedAt  int64   `json:"revoked_at,omitempty"`
	LastUsedAt int64   `json:"last_used_at,omitempty"`
	Requests   int64   `json:"requests"`
	Attempts   int64   `json:"attempts"`
	Input      int64   `json:"input"`
	CacheRead  int64   `json:"cache_read"`
	CacheWrite int64   `json:"cache_write"`
	Output     int64   `json:"output"`
	Tokens     int64   `json:"tokens"`
	CostMicros int64   `json:"cost_micros"`
	Unpriced   int64   `json:"unpriced,omitempty"`
	SeriesReq  []int64 `json:"series_req"`
	SeriesTok  []int64 `json:"series_tok"`
	SeriesCost []int64 `json:"series_cost"`
}

type FlameGroup struct {
	Label      string      `json:"label"`
	Upstream   string      `json:"upstream,omitempty"`
	Color      string      `json:"color,omitempty"`
	RevokedAt  int64       `json:"revoked_at,omitempty"`
	Requests   int64       `json:"requests"`
	Tokens     int64       `json:"tokens"`
	CostMicros int64       `json:"cost_micros"`
	Unpriced   int64       `json:"unpriced,omitempty"`
	Children   []FlameLeaf `json:"children"`
}

type FlameLeaf struct {
	Label      string `json:"label"`
	Upstream   string `json:"upstream,omitempty"`
	Requests   int64  `json:"requests"`
	Tokens     int64  `json:"tokens"`
	CostMicros int64  `json:"cost_micros"`
	Unpriced   int64  `json:"unpriced,omitempty"`
}

const usageSeriesFilter = `a.ts >= ? AND a.ts < ? AND a.upstream != '' AND a.model != ''`

// UsageSeries returns bucketed usage time series and a two-tier flame breakdown
// over span ("24h", "7d", or "30d", default "7d") grouped by "key" or "model"
// (default "key"). Router rejections (empty upstream or model) are excluded so
// items, series and flame leaves stay consistent across groupings.
func (l *Ledger) UsageSeries(ctx context.Context, span, by string) (UsageSeries, error) {
	span = cmp.Or(span, "7d")
	if !ValidUsageSeriesSpan(span) {
		return UsageSeries{}, fmt.Errorf("usage series span %q: want 24h, 7d or 30d", span)
	}
	by = cmp.Or(by, "key")
	if by != "key" && by != "model" {
		return UsageSeries{}, fmt.Errorf("usage series by %q: want key or model", by)
	}
	now := l.now()
	w, err := newBucketWindow(now, span)
	if err != nil {
		return UsageSeries{}, err
	}
	buckets := make([]int64, len(w.times))
	for i, t := range w.times {
		buckets[i] = t.UnixMilli()
	}
	out := UsageSeries{
		Now:      now,
		Span:     span,
		By:       by,
		BucketMS: w.bucketMS,
		Buckets:  buckets,
		Items:    []UsageSeriesItem{},
		Flame:    []FlameGroup{},
	}
	switch by {
	case "key":
		err = l.usageSeriesByKey(ctx, w, &out)
	case "model":
		err = l.usageSeriesByModel(ctx, w, &out)
	}
	if err != nil {
		return UsageSeries{}, err
	}
	sortUsageSeries(&out)
	return out, nil
}

func (l *Ledger) seriesBucketExpr(ctx context.Context, w bucketWindow) (expr string, args []any, ok bool, err error) {
	if w.dayIndex != nil {
		dayCol, ok, err := l.dayExpr(ctx, Filter{Since: w.start, Until: w.end})
		if err != nil || !ok {
			return "", nil, ok, err
		}
		return dayCol, []any{w.start.UnixMilli(), w.end.UnixMilli()}, true, nil
	}
	return `(a.ts - ?) / ?`, []any{w.start.UnixMilli(), w.bucketMS, w.start.UnixMilli(), w.end.UnixMilli()}, true, nil
}

func (l *Ledger) usageSeriesByKey(ctx context.Context, w bucketWindow, out *UsageSeries) error {
	startMS, endMS := w.start.UnixMilli(), w.end.UnixMilli()
	n := len(w.times)

	// The unary + keeps the planner on the ts index rather than scanning keys.
	rows, err := l.db.QueryContext(ctx, `
		SELECT a.key_id, COALESCE(`+keyNameExpr+`, '(none)'), COALESCE(k.revoked_at, 0),
			COALESCE(k.color, ''), COALESCE(MAX(a.ts), 0),
			COUNT(DISTINCT a.request_id), COUNT(*),
			COALESCE(SUM(a.input), 0), COALESCE(SUM(a.cache_read), 0),
			COALESCE(SUM(a.cache_write), 0) + COALESCE(SUM(a.cache_write_long), 0),
			COALESCE(SUM(a.output), 0), COALESCE(SUM(a.cost_micros), 0),
			COALESCE(SUM(`+unpricedCond+`), 0)
		FROM attempts a`+keyJoin+`
		WHERE `+usageSeriesFilter+`
		GROUP BY +a.key_id`, startMS, endMS)
	if err != nil {
		return fmt.Errorf("usage series by key: %w", err)
	}
	byID := map[sql.NullInt64]int{}
	for rows.Next() {
		var keyID sql.NullInt64
		var item UsageSeriesItem
		if err := rows.Scan(
			&keyID, &item.Key, &item.RevokedAt,
			&item.Color, &item.LastUsedAt,
			&item.Requests, &item.Attempts,
			&item.Input, &item.CacheRead, &item.CacheWrite,
			&item.Output, &item.CostMicros, &item.Unpriced,
		); err != nil {
			rows.Close()
			return fmt.Errorf("usage series by key: %w", err)
		}
		item.Tokens = item.Input + item.CacheRead + item.CacheWrite + item.Output
		item.SeriesReq = make([]int64, n)
		item.SeriesTok = make([]int64, n)
		item.SeriesCost = make([]int64, n)
		byID[keyID] = len(out.Items)
		out.Items = append(out.Items, item)
		out.Flame = append(out.Flame, FlameGroup{
			Label:      item.Key,
			Color:      item.Color,
			RevokedAt:  item.RevokedAt,
			Requests:   item.Requests,
			Tokens:     item.Tokens,
			CostMicros: item.CostMicros,
			Unpriced:   item.Unpriced,
			Children:   []FlameLeaf{},
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("usage series by key: %w", err)
	}
	rows.Close()
	if len(out.Items) == 0 {
		return nil
	}

	bucketCol, args, ok, err := l.seriesBucketExpr(ctx, w)
	if err != nil {
		return err
	}
	if ok {
		srows, err := l.db.QueryContext(ctx, `
			SELECT `+bucketCol+`, a.key_id,
				COUNT(DISTINCT a.request_id), `+tokensSum+`, COALESCE(SUM(a.cost_micros), 0)
			FROM attempts a
			WHERE `+usageSeriesFilter+`
			GROUP BY 1, +a.key_id`, args...)
		if err != nil {
			return fmt.Errorf("usage series buckets by key: %w", err)
		}
		for srows.Next() {
			var keyID sql.NullInt64
			var req, tok, cost int64
			var b int
			var valid bool
			if w.dayIndex != nil {
				var day string
				if err := srows.Scan(&day, &keyID, &req, &tok, &cost); err != nil {
					srows.Close()
					return fmt.Errorf("usage series buckets by key: %w", err)
				}
				b, valid = w.dayIndex[day]
			} else {
				var i int64
				if err := srows.Scan(&i, &keyID, &req, &tok, &cost); err != nil {
					srows.Close()
					return fmt.Errorf("usage series buckets by key: %w", err)
				}
				b, valid = int(i), i >= 0 && i < int64(n)
			}
			if !valid {
				continue
			}
			if idx, found := byID[keyID]; found {
				out.Items[idx].SeriesReq[b] += req
				out.Items[idx].SeriesTok[b] += tok
				out.Items[idx].SeriesCost[b] += cost
			}
		}
		if err := srows.Err(); err != nil {
			srows.Close()
			return fmt.Errorf("usage series buckets by key: %w", err)
		}
		srows.Close()
	}

	frows, err := l.db.QueryContext(ctx, `
		SELECT a.key_id, a.model, MAX(a.upstream),
			COUNT(DISTINCT a.request_id), `+tokensSum+`, COALESCE(SUM(a.cost_micros), 0),
			COALESCE(SUM(`+unpricedCond+`), 0)
		FROM attempts a
		WHERE `+usageSeriesFilter+`
		GROUP BY +a.key_id, a.model`, startMS, endMS)
	if err != nil {
		return fmt.Errorf("usage series flame by key: %w", err)
	}
	defer frows.Close()
	for frows.Next() {
		var keyID sql.NullInt64
		var leaf FlameLeaf
		if err := frows.Scan(&keyID, &leaf.Label, &leaf.Upstream, &leaf.Requests, &leaf.Tokens, &leaf.CostMicros, &leaf.Unpriced); err != nil {
			return fmt.Errorf("usage series flame by key: %w", err)
		}
		if idx, found := byID[keyID]; found {
			out.Flame[idx].Children = append(out.Flame[idx].Children, leaf)
		}
	}
	return frows.Err()
}

func (l *Ledger) usageSeriesByModel(ctx context.Context, w bucketWindow, out *UsageSeries) error {
	startMS, endMS := w.start.UnixMilli(), w.end.UnixMilli()
	n := len(w.times)

	rows, err := l.db.QueryContext(ctx, `
		SELECT a.model, MAX(a.upstream), COALESCE(MAX(a.ts), 0),
			COUNT(DISTINCT a.request_id), COUNT(*),
			COALESCE(SUM(a.input), 0), COALESCE(SUM(a.cache_read), 0),
			COALESCE(SUM(a.cache_write), 0) + COALESCE(SUM(a.cache_write_long), 0),
			COALESCE(SUM(a.output), 0), COALESCE(SUM(a.cost_micros), 0),
			COALESCE(SUM(`+unpricedCond+`), 0)
		FROM attempts a
		WHERE `+usageSeriesFilter+`
		GROUP BY a.model`, startMS, endMS)
	if err != nil {
		return fmt.Errorf("usage series by model: %w", err)
	}
	byModel := map[string]int{}
	for rows.Next() {
		var item UsageSeriesItem
		if err := rows.Scan(
			&item.Key, &item.Upstream, &item.LastUsedAt,
			&item.Requests, &item.Attempts,
			&item.Input, &item.CacheRead, &item.CacheWrite,
			&item.Output, &item.CostMicros, &item.Unpriced,
		); err != nil {
			rows.Close()
			return fmt.Errorf("usage series by model: %w", err)
		}
		item.Tokens = item.Input + item.CacheRead + item.CacheWrite + item.Output
		item.SeriesReq = make([]int64, n)
		item.SeriesTok = make([]int64, n)
		item.SeriesCost = make([]int64, n)
		byModel[item.Key] = len(out.Items)
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("usage series by model: %w", err)
	}
	rows.Close()
	if len(out.Items) == 0 {
		return nil
	}

	bucketCol, args, ok, err := l.seriesBucketExpr(ctx, w)
	if err != nil {
		return err
	}
	if ok {
		srows, err := l.db.QueryContext(ctx, `
			SELECT `+bucketCol+`, a.model,
				COUNT(DISTINCT a.request_id), `+tokensSum+`, COALESCE(SUM(a.cost_micros), 0)
			FROM attempts a
			WHERE `+usageSeriesFilter+`
			GROUP BY 1, a.model`, args...)
		if err != nil {
			return fmt.Errorf("usage series buckets by model: %w", err)
		}
		for srows.Next() {
			var model string
			var req, tok, cost int64
			var b int
			var valid bool
			if w.dayIndex != nil {
				var day string
				if err := srows.Scan(&day, &model, &req, &tok, &cost); err != nil {
					srows.Close()
					return fmt.Errorf("usage series buckets by model: %w", err)
				}
				b, valid = w.dayIndex[day]
			} else {
				var i int64
				if err := srows.Scan(&i, &model, &req, &tok, &cost); err != nil {
					srows.Close()
					return fmt.Errorf("usage series buckets by model: %w", err)
				}
				b, valid = int(i), i >= 0 && i < int64(n)
			}
			if !valid {
				continue
			}
			if idx, found := byModel[model]; found {
				out.Items[idx].SeriesReq[b] += req
				out.Items[idx].SeriesTok[b] += tok
				out.Items[idx].SeriesCost[b] += cost
			}
		}
		if err := srows.Err(); err != nil {
			srows.Close()
			return fmt.Errorf("usage series buckets by model: %w", err)
		}
		srows.Close()
	}

	grows, err := l.db.QueryContext(ctx, `
		SELECT a.upstream,
			COUNT(DISTINCT a.request_id), `+tokensSum+`, COALESCE(SUM(a.cost_micros), 0),
			COALESCE(SUM(`+unpricedCond+`), 0)
		FROM attempts a
		WHERE `+usageSeriesFilter+`
		GROUP BY a.upstream`, startMS, endMS)
	if err != nil {
		return fmt.Errorf("usage series flame groups: %w", err)
	}
	byUp := map[string]int{}
	for grows.Next() {
		var g FlameGroup
		if err := grows.Scan(&g.Label, &g.Requests, &g.Tokens, &g.CostMicros, &g.Unpriced); err != nil {
			grows.Close()
			return fmt.Errorf("usage series flame groups: %w", err)
		}
		g.Upstream = g.Label
		g.Children = []FlameLeaf{}
		byUp[g.Label] = len(out.Flame)
		out.Flame = append(out.Flame, g)
	}
	if err := grows.Err(); err != nil {
		grows.Close()
		return fmt.Errorf("usage series flame groups: %w", err)
	}
	grows.Close()

	lrows, err := l.db.QueryContext(ctx, `
		SELECT a.upstream, a.model,
			COUNT(DISTINCT a.request_id), `+tokensSum+`, COALESCE(SUM(a.cost_micros), 0),
			COALESCE(SUM(`+unpricedCond+`), 0)
		FROM attempts a
		WHERE `+usageSeriesFilter+`
		GROUP BY a.upstream, a.model`, startMS, endMS)
	if err != nil {
		return fmt.Errorf("usage series flame leaves: %w", err)
	}
	defer lrows.Close()
	for lrows.Next() {
		var leaf FlameLeaf
		if err := lrows.Scan(&leaf.Upstream, &leaf.Label, &leaf.Requests, &leaf.Tokens, &leaf.CostMicros, &leaf.Unpriced); err != nil {
			return fmt.Errorf("usage series flame leaves: %w", err)
		}
		if idx, found := byUp[leaf.Upstream]; found {
			out.Flame[idx].Children = append(out.Flame[idx].Children, leaf)
		}
	}
	return lrows.Err()
}

func compareUsageRank(aCost, aTok, aReq int64, aLabel string, bCost, bTok, bReq int64, bLabel string) int {
	return cmp.Or(
		cmp.Compare(bCost, aCost),
		cmp.Compare(bTok, aTok),
		cmp.Compare(bReq, aReq),
		cmp.Compare(aLabel, bLabel),
	)
}

func sortUsageSeries(out *UsageSeries) {
	slices.SortFunc(out.Items, func(a, b UsageSeriesItem) int {
		return compareUsageRank(a.CostMicros, a.Tokens, a.Requests, a.Key, b.CostMicros, b.Tokens, b.Requests, b.Key)
	})
	for i := range out.Flame {
		slices.SortFunc(out.Flame[i].Children, func(a, b FlameLeaf) int {
			return compareUsageRank(a.CostMicros, a.Tokens, a.Requests, a.Label, b.CostMicros, b.Tokens, b.Requests, b.Label)
		})
	}
	slices.SortFunc(out.Flame, func(a, b FlameGroup) int {
		return compareUsageRank(a.CostMicros, a.Tokens, a.Requests, a.Label, b.CostMicros, b.Tokens, b.Requests, b.Label)
	})
}

type Heatmap struct {
	Now       time.Time    `json:"now"`
	TZ        string       `json:"tz,omitempty"`
	TZAbbr    string       `json:"tz_abbr,omitempty"`
	Days      int          `json:"days"`
	MaxCost   int64        `json:"max_cost"`
	MaxTokens int64        `json:"max_tokens"`
	Cells     []HeatmapDay `json:"cells"`
}

type HeatmapDay struct {
	Day        string `json:"day"` // "YYYY-MM-DD" in local TZ
	Requests   int64  `json:"requests"`
	Tokens     int64  `json:"tokens"`
	CostMicros int64  `json:"cost_micros"`
	Unpriced   int64  `json:"unpriced,omitempty"`
}

// Heatmap returns per-local-day totals over the last days (default 365,
// clamped to 7..730), filtered by Key, Model and Account. Router rejections
// (empty upstream) are excluded; only days with at least one matching attempt
// are returned, oldest first.
func (l *Ledger) Heatmap(ctx context.Context, days int, f Filter) (Heatmap, error) {
	if days <= 0 {
		days = 365
	}
	days = max(7, min(days, 730))
	now := l.now()
	today := StartOfDay(now)
	f.Since = today.AddDate(0, 0, -(days - 1))
	f.Until = today.AddDate(0, 0, 1)

	out := Heatmap{Now: now, Days: days, Cells: []HeatmapDay{}}
	expr, ok, err := l.dayExpr(ctx, f)
	if err != nil {
		return Heatmap{}, err
	}
	if !ok {
		return out, nil
	}
	where, args := f.where()
	rows, err := l.db.QueryContext(ctx, `
		SELECT `+expr+`, COUNT(DISTINCT a.request_id), `+tokensSum+`,
			COALESCE(SUM(a.cost_micros), 0), COALESCE(SUM(`+unpricedCond+`), 0)
		FROM attempts a`+where+` AND a.upstream != ''
		GROUP BY 1
		ORDER BY 1 ASC`, args...)
	if err != nil {
		return Heatmap{}, fmt.Errorf("usage heatmap: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d HeatmapDay
		if err := rows.Scan(&d.Day, &d.Requests, &d.Tokens, &d.CostMicros, &d.Unpriced); err != nil {
			return Heatmap{}, fmt.Errorf("usage heatmap: %w", err)
		}
		if d.CostMicros > out.MaxCost {
			out.MaxCost = d.CostMicros
		}
		if d.Tokens > out.MaxTokens {
			out.MaxTokens = d.Tokens
		}
		out.Cells = append(out.Cells, d)
	}
	if err := rows.Err(); err != nil {
		return Heatmap{}, fmt.Errorf("usage heatmap: %w", err)
	}
	return out, nil
}

type Attempt struct {
	ID        int64     `json:"id"`
	RequestID string    `json:"request_id"`
	TS        time.Time `json:"ts"`
	Key       string    `json:"key"`
	Session   string    `json:"session"`
	Route     string    `json:"route"`
	Upstream  string    `json:"upstream"`
	Account   string    `json:"account"`
	AccountID *int64    `json:"account_id"`
	Model     string    `json:"model"`
	Status    int       `json:"status"`
	Outcome   string    `json:"outcome"`
	ErrorCode string    `json:"error_code"`
	Tier      string    `json:"tier"`
	Duration  int64     `json:"duration_ms"`
	TTFT      *int64    `json:"ttft_ms"`
	Sticky    string    `json:"sticky"`
	usage.Tokens
	CostMicros *int64         `json:"cost_micros"`
	ScrubHits  int            `json:"scrub_hits,omitempty"`
	ScrubRules map[string]int `json:"-"`
}

// Attempts pages newest first. before is the id to continue below, or 0 for
// the first page.
func (l *Ledger) Attempts(ctx context.Context, f Filter, before int64, limit int) ([]Attempt, error) {
	where, args := f.where()
	if before > 0 {
		where, args = where+" AND a.id < ?", append(args, before)
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT a.id, a.request_id, a.ts, COALESCE(`+keyNameExpr+`, ''), a.session, a.route, a.upstream,
			COALESCE(`+accountNameExpr+`, a.upstream), a.account_id, a.model, a.status, a.outcome,
			COALESCE(a.error_code, ''), COALESCE(a.tier, ''), a.duration_ms, a.ttft_ms, COALESCE(a.sticky, ''),
			a.input, a.cache_read, a.cache_write, a.cache_write_long, a.output, a.reasoning, a.cost_micros,
			a.scrub_hits, a.scrub_rules
		FROM attempts a`+keyJoin+accountJoin+where+` ORDER BY a.id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list attempts: %w", err)
	}
	defer rows.Close()
	loc := l.now().Location()
	out := []Attempt{}
	for rows.Next() {
		var a Attempt
		var ts int64
		var scrubRules sql.NullString
		if err := rows.Scan(&a.ID, &a.RequestID, &ts, &a.Key, &a.Session, &a.Route, &a.Upstream,
			&a.Account, &a.AccountID, &a.Model, &a.Status, &a.Outcome, &a.ErrorCode, &a.Tier, &a.Duration,
			&a.TTFT, &a.Sticky, &a.Input, &a.CacheRead, &a.CacheWrite, &a.CacheWriteLong, &a.Output,
			&a.Reasoning, &a.CostMicros, &a.ScrubHits, &scrubRules); err != nil {
			return nil, fmt.Errorf("list attempts: %w", err)
		}
		a.TS = time.UnixMilli(ts).In(loc)
		if scrubRules.Valid && scrubRules.String != "" {
			var m map[string]int
			if err := json.Unmarshal([]byte(scrubRules.String), &m); err == nil && len(m) > 0 {
				a.ScrubRules = m
			}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

type MemberTotals struct {
	Upstream  string
	AccountID int64 // 0 for a static upstream
	Totals
}

func (l *Ledger) MemberTotals(ctx context.Context, since time.Time) ([]MemberTotals, error) {
	rows, err := l.db.QueryContext(ctx, `
		SELECT a.upstream, COALESCE(a.account_id, 0), `+totalsCols+`
		FROM attempts a WHERE a.ts >= ? AND a.upstream != '' GROUP BY a.upstream, a.account_id`,
		since.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("totals per account: %w", err)
	}
	defer rows.Close()
	var out []MemberTotals
	for rows.Next() {
		var m MemberTotals
		if err := rows.Scan(append([]any{&m.Upstream, &m.AccountID}, m.dest()...)...); err != nil {
			return nil, fmt.Errorf("totals per account: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (l *Ledger) KeyTotals(ctx context.Context, since time.Time) (map[int64]Totals, error) {
	// The unary + keeps the planner on the ts index for the range instead
	// of scanning a key's whole history through the key index.
	rows, err := l.db.QueryContext(ctx, `
		SELECT a.key_id, `+totalsCols+` FROM attempts a
		WHERE a.ts >= ? AND a.key_id IS NOT NULL AND `+trafficCond+` GROUP BY +a.key_id`, since.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("totals per key: %w", err)
	}
	defer rows.Close()
	out := map[int64]Totals{}
	for rows.Next() {
		var id int64
		var t Totals
		if err := rows.Scan(append([]any{&id}, t.dest()...)...); err != nil {
			return nil, fmt.Errorf("totals per key: %w", err)
		}
		out[id] = t
	}
	return out, rows.Err()
}

func (l *Ledger) KeysLastUsed(ctx context.Context) (map[int64]time.Time, error) {
	// One index lookup per key, not a scan of the ledger.
	rows, err := l.db.QueryContext(ctx,
		`SELECT k.id, (SELECT MAX(a.ts) FROM attempts a WHERE a.key_id = k.id AND `+trafficCond+`) FROM keys k`)
	if err != nil {
		return nil, fmt.Errorf("keys last used: %w", err)
	}
	defer rows.Close()
	loc := l.now().Location()
	out := map[int64]time.Time{}
	for rows.Next() {
		var id int64
		var ts sql.NullInt64
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, fmt.Errorf("keys last used: %w", err)
		}
		if ts.Valid {
			out[id] = time.UnixMilli(ts.Int64).In(loc)
		}
	}
	return out, rows.Err()
}

type RuleStat struct {
	Rule    string `json:"rule"`
	Hits    int64  `json:"hits"`
	Blocked int64  `json:"blocked"`
}

type ScrubStats struct {
	TodayRequests int64      `json:"today_requests"`
	MonthRequests int64      `json:"month_requests"`
	TodayHits     int64      `json:"today_hits"`
	MonthHits     int64      `json:"month_hits"`
	BlockedToday  int64      `json:"blocked_today"`
	BlockedMonth  int64      `json:"blocked_month"`
	ByRule        []RuleStat `json:"by_rule"`
}

// ScrubStats aggregates scrubbed requests using attempts_scrubbed, deduplicated
// per request_id so failover retries never double-count hits or rules.
func (l *Ledger) ScrubStats(ctx context.Context, todayStart, monthStart time.Time) (ScrubStats, error) {
	since := monthStart
	if todayStart.Before(since) {
		since = todayStart
	}
	todayMS, monthMS := todayStart.UnixMilli(), monthStart.UnixMilli()
	// Filter on scrub_hits > 0 AND ts >= ? with no GROUP BY so SQLite scans
	// the attempts_scrubbed partial index rather than attempts_request.
	rows, err := l.db.QueryContext(ctx, `
		SELECT request_id, ts, scrub_hits, COALESCE(error_code, ''), COALESCE(scrub_rules, '')
		FROM attempts
		WHERE scrub_hits > 0 AND ts >= ?`, since.UnixMilli())
	if err != nil {
		return ScrubStats{}, fmt.Errorf("scrub stats: %w", err)
	}
	defer rows.Close()

	type reqAgg struct {
		minTS     int64
		hits      int64
		blocked   bool
		rulesJSON string
	}
	byReq := map[string]*reqAgg{}
	for rows.Next() {
		var reqID, errCode, rulesJSON string
		var ts, hits int64
		if err := rows.Scan(&reqID, &ts, &hits, &errCode, &rulesJSON); err != nil {
			return ScrubStats{}, fmt.Errorf("scrub stats: %w", err)
		}
		agg := byReq[reqID]
		if agg == nil {
			agg = &reqAgg{minTS: ts, hits: hits, rulesJSON: rulesJSON}
			byReq[reqID] = agg
		} else {
			if ts < agg.minTS {
				agg.minTS = ts
			}
			if hits > agg.hits {
				agg.hits = hits
			}
			if agg.rulesJSON == "" && rulesJSON != "" {
				agg.rulesJSON = rulesJSON
			}
		}
		if errCode == "secret_blocked" {
			agg.blocked = true
		}
	}
	if err := rows.Err(); err != nil {
		return ScrubStats{}, fmt.Errorf("scrub stats: %w", err)
	}

	out := ScrubStats{ByRule: []RuleStat{}}
	byRule := map[string]*RuleStat{}
	for _, agg := range byReq {
		if agg.minTS >= todayMS {
			out.TodayRequests++
			out.TodayHits += agg.hits
			if agg.blocked {
				out.BlockedToday++
			}
		}
		if agg.minTS >= monthMS {
			out.MonthRequests++
			out.MonthHits += agg.hits
			if agg.blocked {
				out.BlockedMonth++
			}
			if agg.rulesJSON != "" {
				var counts map[string]int
				if err := json.Unmarshal([]byte(agg.rulesJSON), &counts); err == nil {
					for rule, n := range counts {
						st := byRule[rule]
						if st == nil {
							st = &RuleStat{Rule: rule}
							byRule[rule] = st
						}
						st.Hits += int64(n)
						if agg.blocked {
							st.Blocked += int64(n)
						}
					}
				}
			}
		}
	}
	for _, st := range byRule {
		out.ByRule = append(out.ByRule, *st)
	}
	slices.SortFunc(out.ByRule, func(a, b RuleStat) int {
		return cmp.Or(cmp.Compare(b.Hits, a.Hits), cmp.Compare(b.Blocked, a.Blocked), cmp.Compare(a.Rule, b.Rule))
	})
	return out, nil
}
