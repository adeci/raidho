package ledger

import (
	"context"
	"database/sql"
	"fmt"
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
	Unpriced int64 `json:"unpriced"`
	Failed   int64 `json:"failed"`
}

func (t *Totals) dest() []any {
	return []any{
		&t.Requests, &t.Attempts, &t.Sessions, &t.Input, &t.CacheRead, &t.CacheWrite,
		&t.CacheWriteLong, &t.Output, &t.Reasoning, &t.CostMicros, &t.Unpriced, &t.Failed,
	}
}

// SQL fragments over attempts aliased a.
const (
	failedCond = `a.outcome IN ('failed', 'truncated', 'upstream_error', 'rejected')`
	// unpricedCond must match the attempts_unpriced partial index.
	unpricedCond = `a.cost_micros IS NULL AND (a.input IS NOT NULL OR a.output IS NOT NULL)`
	totalsCols   = `COUNT(DISTINCT a.request_id), COUNT(*), COUNT(DISTINCT NULLIF(a.session, '')),
		COALESCE(SUM(a.input), 0), COALESCE(SUM(a.cache_read), 0), COALESCE(SUM(a.cache_write), 0),
		COALESCE(SUM(a.cache_write_long), 0), COALESCE(SUM(a.output), 0), COALESCE(SUM(a.reasoning), 0),
		COALESCE(SUM(a.cost_micros), 0), COALESCE(SUM(` + unpricedCond + `), 0), COALESCE(SUM(` + failedCond + `), 0)`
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
	if err := l.db.QueryRowContext(ctx, `SELECT `+totalsCols+` FROM attempts a`+where, args...).Scan(t.dest()...); err != nil {
		return Totals{}, fmt.Errorf("totals: %w", err)
	}
	return t, nil
}

type Overview struct {
	Today       Totals `json:"today"`
	TodayEvents Events `json:"today_events"`
	Month       Totals `json:"month"`
	Last60s     Totals `json:"last_60s"`
	// Activity covers the requested timeframe (default 1h) in uniform buckets,
	// oldest first. Minutes aliases Activity.Buckets when Span is "1h" and is
	// omitted for other spans. Quarters cover the last 12 hours in 15-minute
	// buckets, oldest first.
	Activity Activity  `json:"activity"`
	Minutes  []Minute  `json:"minutes,omitempty"`
	Quarters []Quarter `json:"quarters"`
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

// Minute.Attempts is by upstream. Router rejections count only in Rejected,
// Failed and Events.
type Minute struct {
	T        time.Time        `json:"t"`
	Attempts map[string]int64 `json:"attempts"`
	Rejected int64            `json:"rejected"`
	Failed   int64            `json:"failed"`
	Events   Events           `json:"events"`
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
	now := l.now()
	day, month := StartOfDay(now), StartOfMonth(now)
	var o Overview
	var err error
	where, args := Filter{Since: day, Until: day.AddDate(0, 0, 1)}.where()
	if err := l.db.QueryRowContext(ctx, `SELECT `+totalsCols+`, `+eventCols+` FROM attempts a`+where, args...).
		Scan(append(o.Today.dest(), o.TodayEvents.dest()...)...); err != nil {
		return o, fmt.Errorf("today: %w", err)
	}
	if o.Month, err = l.totals(ctx, Filter{Since: month, Until: month.AddDate(0, 1, 0)}); err != nil {
		return o, err
	}
	if o.Last60s, err = l.totals(ctx, Filter{Since: now.Add(-time.Minute)}); err != nil {
		return o, err
	}
	if o.Activity, err = l.activity(ctx, now, span); err != nil {
		return o, err
	}
	if span == "1h" {
		o.Minutes = o.Activity.Buckets
	}
	if o.Quarters, err = l.quarters(ctx, now); err != nil {
		return o, err
	}
	return o, nil
}

func (l *Ledger) activity(ctx context.Context, now time.Time, span string) (Activity, error) {
	var (
		buckets  []Minute
		bucketMS int64
		err      error
	)
	switch span {
	case "1h":
		bucketMS = time.Minute.Milliseconds()
		buckets, err = l.fixedBuckets(ctx, now, time.Minute, 60)
	case "6h":
		bucketMS = (10 * time.Minute).Milliseconds()
		buckets, err = l.fixedBuckets(ctx, now, 10*time.Minute, 36)
	case "24h":
		bucketMS = (30 * time.Minute).Milliseconds()
		buckets, err = l.fixedBuckets(ctx, now, 30*time.Minute, 48)
	case "7d":
		bucketMS = (3 * time.Hour).Milliseconds()
		buckets, err = l.fixedBuckets(ctx, now, 3*time.Hour, 56)
	case "30d":
		bucketMS = (24 * time.Hour).Milliseconds()
		buckets, err = l.dayBuckets(ctx, now)
	default:
		return Activity{}, fmt.Errorf("activity span %q: want 1h, 6h, 24h, 7d or 30d", span)
	}
	if err != nil {
		return Activity{}, err
	}
	return Activity{Span: span, BucketMS: bucketMS, Buckets: buckets}, nil
}

func (l *Ledger) fixedBuckets(ctx context.Context, now time.Time, bucket time.Duration, count int) ([]Minute, error) {
	end := now.Truncate(bucket).Add(bucket)
	start := end.Add(-time.Duration(count) * bucket)
	bucketMS := bucket.Milliseconds()
	out := make([]Minute, count)
	for i := range out {
		out[i] = Minute{T: start.Add(time.Duration(i) * bucket), Attempts: map[string]int64{}}
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT (a.ts - ?) / ?, a.upstream, COUNT(*), COALESCE(SUM(`+failedCond+`), 0), `+eventCols+`
		FROM attempts a WHERE a.ts >= ? AND a.ts < ? GROUP BY 1, 2`,
		start.UnixMilli(), bucketMS, start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("activity buckets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i, n, failed int64
		var name string
		var ev Events
		if err := rows.Scan(append([]any{&i, &name, &n, &failed}, ev.dest()...)...); err != nil {
			return nil, fmt.Errorf("activity buckets: %w", err)
		}
		if i < 0 || i >= int64(count) {
			continue
		}
		addBucketRow(&out[i], name, n, failed, ev)
	}
	return out, rows.Err()
}

func (l *Ledger) dayBuckets(ctx context.Context, now time.Time) ([]Minute, error) {
	today := StartOfDay(now)
	start := today.AddDate(0, 0, -29)
	end := today.AddDate(0, 0, 1)
	out := make([]Minute, 30)
	index := make(map[string]int, 30)
	for i := range out {
		d := start.AddDate(0, 0, i)
		out[i] = Minute{T: d, Attempts: map[string]int64{}}
		index[d.Format(time.DateOnly)] = i
	}
	expr, ok, err := l.dayExpr(ctx, Filter{Since: start, Until: end})
	if err != nil {
		return nil, err
	}
	if !ok {
		return out, nil
	}
	rows, err := l.db.QueryContext(ctx, `
		SELECT `+expr+`, a.upstream, COUNT(*), COALESCE(SUM(`+failedCond+`), 0), `+eventCols+`
		FROM attempts a WHERE a.ts >= ? AND a.ts < ? GROUP BY 1, 2`,
		start.UnixMilli(), end.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("activity daily buckets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var day, name string
		var n, failed int64
		var ev Events
		if err := rows.Scan(append([]any{&day, &name, &n, &failed}, ev.dest()...)...); err != nil {
			return nil, fmt.Errorf("activity daily buckets: %w", err)
		}
		i, ok := index[day]
		if !ok {
			continue
		}
		addBucketRow(&out[i], name, n, failed, ev)
	}
	return out, rows.Err()
}

func addBucketRow(m *Minute, upstream string, n, failed int64, ev Events) {
	if upstream == "" {
		m.Rejected += n
	} else {
		m.Attempts[upstream] += n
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
	rows, err := l.db.QueryContext(ctx, `SELECT `+label+`, `+totalsCols+` FROM attempts a`+join+where+` GROUP BY `+order+` `+sort, args...)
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
		if err := l.db.QueryRowContext(ctx, `SELECT MIN(a.ts), MAX(a.ts) FROM attempts a`+where, args...).Scan(&lo, &hi); err != nil {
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
	CostMicros *int64 `json:"cost_micros"`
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
			a.input, a.cache_read, a.cache_write, a.cache_write_long, a.output, a.reasoning, a.cost_micros
		FROM attempts a`+keyJoin+accountJoin+where+` ORDER BY a.id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("list attempts: %w", err)
	}
	defer rows.Close()
	out := []Attempt{}
	for rows.Next() {
		var a Attempt
		var ts int64
		if err := rows.Scan(&a.ID, &a.RequestID, &ts, &a.Key, &a.Session, &a.Route, &a.Upstream,
			&a.Account, &a.AccountID, &a.Model, &a.Status, &a.Outcome, &a.ErrorCode, &a.Tier, &a.Duration,
			&a.TTFT, &a.Sticky, &a.Input, &a.CacheRead, &a.CacheWrite, &a.CacheWriteLong, &a.Output,
			&a.Reasoning, &a.CostMicros); err != nil {
			return nil, fmt.Errorf("list attempts: %w", err)
		}
		a.TS = time.UnixMilli(ts)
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
		WHERE a.ts >= ? AND a.key_id IS NOT NULL GROUP BY +a.key_id`, since.UnixMilli())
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
		`SELECT k.id, (SELECT MAX(a.ts) FROM attempts a WHERE a.key_id = k.id) FROM keys k`)
	if err != nil {
		return nil, fmt.Errorf("keys last used: %w", err)
	}
	defer rows.Close()
	out := map[int64]time.Time{}
	for rows.Next() {
		var id int64
		var ts sql.NullInt64
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, fmt.Errorf("keys last used: %w", err)
		}
		if ts.Valid {
			out[id] = time.UnixMilli(ts.Int64)
		}
	}
	return out, rows.Err()
}
