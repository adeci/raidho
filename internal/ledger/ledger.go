package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

// Rejected is the outcome when the router refuses a request itself.
// Probe is the outcome when the router answers a gateway health probe locally
// without forwarding upstream.
// ClientFallback is the error_code for an expected local refusal that triggers
// a client's built-in fallback (e.g. Claude Desktop's direct title request).
const (
	Rejected       = "rejected"
	Probe          = "probe"
	ClientFallback = "client_fallback"
)

// Row is one upstream attempt or one router rejection.
type Row struct {
	RequestID  string
	TS         time.Time // when the attempt started
	KeyID      int64
	Session    string
	Route      upstream.Route
	Upstream   string // empty for a rejection before an upstream was known
	AccountID  int64  // 0 for a static upstream or a rejection
	Model      string // as the client named it
	Status     int    // 0 when no response arrived
	Outcome    string
	ErrorCode  string
	Tier       string
	Duration   time.Duration
	TTFT       *int64 // milliseconds to the first output; nil when none was seen
	Sticky     string
	Tokens     usage.Tokens
	CostMicros *int64         // micro-USD; nil until a price is known, then Reprice fills it
	ScrubHits  int            `json:"scrub_hits,omitempty"`
	ScrubRules map[string]int `json:"-"`
}

type headlineCache struct {
	valid       bool
	rev         int64
	maxID       int64
	day         time.Time
	seq         int64
	today       Totals
	todayEvents Events
	month       Totals
}

type Ledger struct {
	db     *sql.DB
	now    func() time.Time
	rev    atomic.Int64
	headMu sync.Mutex
	head   headlineCache
}

func New(db *sql.DB, now func() time.Time) *Ledger {
	return &Ledger{
		db:   db,
		now:  now,
		head: headlineCache{seq: time.Now().UnixMicro()},
	}
}

func (l *Ledger) Invalidate() {
	l.rev.Add(1)
}

func (l *Ledger) Insert(ctx context.Context, r Row) error {
	t := r.Tokens
	var scrubRules any
	if r.ScrubHits > 0 && len(r.ScrubRules) > 0 {
		b, err := json.Marshal(r.ScrubRules)
		if err != nil {
			return fmt.Errorf("marshal scrub_rules: %w", err)
		}
		scrubRules = string(b)
	}
	_, err := l.db.ExecContext(ctx, `
		INSERT INTO attempts (request_id, ts, key_id, session, route, upstream, account_id, model,
			status, outcome, error_code, tier, duration_ms, ttft_ms, sticky,
			input, cache_read, cache_write, cache_write_long, output, reasoning, cost_micros,
			scrub_hits, scrub_rules)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.RequestID, r.TS.UnixMilli(), nullID(r.KeyID), r.Session, string(r.Route), r.Upstream,
		nullID(r.AccountID), r.Model, r.Status, r.Outcome, nullText(r.ErrorCode), nullText(r.Tier),
		r.Duration.Milliseconds(), r.TTFT, nullText(r.Sticky),
		t.Input, t.CacheRead, t.CacheWrite, t.CacheWriteLong, t.Output, t.Reasoning, r.CostMicros,
		r.ScrubHits, scrubRules)
	if err != nil {
		return fmt.Errorf("insert attempt: %w", err)
	}
	l.rev.Add(1)
	return nil
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// CostFunc returns nil while no price is known.
type CostFunc func(upstreamName, model string, route upstream.Route, tier string, t usage.Tokens) *int64

// Reprice prices rows that were written before their model had a price.
func (l *Ledger) Reprice(ctx context.Context, cost CostFunc) (int64, error) {
	pairs, err := l.unpricedModels(ctx)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, p := range pairs {
		n, err := l.repriceModel(ctx, p[0], p[1], cost)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func (l *Ledger) unpricedModels(ctx context.Context) ([][2]string, error) {
	rows, err := l.db.QueryContext(ctx, `SELECT DISTINCT upstream, model FROM attempts a WHERE `+unpricedCond)
	if err != nil {
		return nil, fmt.Errorf("list unpriced models: %w", err)
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var p [2]string
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return nil, fmt.Errorf("list unpriced models: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

var repriceBatch = 5000

func (l *Ledger) repriceModel(ctx context.Context, upstreamName, model string, cost CostFunc) (int64, error) {
	type update struct {
		id   int64
		cost int64
	}
	var total, afterID int64
	for {
		rows, err := l.db.QueryContext(ctx, `
			SELECT id, route, COALESCE(tier, ''), input, cache_read, cache_write, cache_write_long, output, reasoning
			FROM attempts a WHERE upstream = ? AND model = ? AND id > ? AND `+unpricedCond+`
			ORDER BY id LIMIT ?`, upstreamName, model, afterID, repriceBatch)
		if err != nil {
			return total, fmt.Errorf("reprice %s %s: %w", upstreamName, model, err)
		}
		var updates []update
		fetched := 0
		stopped := false
		for rows.Next() {
			var id int64
			var route, tier string
			var t usage.Tokens
			if err := rows.Scan(&id, &route, &tier, &t.Input, &t.CacheRead, &t.CacheWrite, &t.CacheWriteLong, &t.Output, &t.Reasoning); err != nil {
				rows.Close()
				return total, fmt.Errorf("reprice %s %s: %w", upstreamName, model, err)
			}
			fetched++
			afterID = id
			c := cost(upstreamName, model, upstream.Route(route), tier, t)
			if c == nil {
				stopped = true
				break // still no price for this model
			}
			updates = append(updates, update{id, *c})
		}
		rerr := rows.Err()
		rows.Close()
		if rerr != nil {
			return total, fmt.Errorf("reprice %s %s: %w", upstreamName, model, rerr)
		}
		if len(updates) > 0 {
			tx, err := l.db.BeginTx(ctx, nil)
			if err != nil {
				return total, err
			}
			stmt, err := tx.PrepareContext(ctx, `UPDATE attempts SET cost_micros = ? WHERE id = ?`)
			if err != nil {
				tx.Rollback()
				return total, fmt.Errorf("reprice %s %s: %w", upstreamName, model, err)
			}
			for _, u := range updates {
				if _, err := stmt.ExecContext(ctx, u.cost, u.id); err != nil {
					stmt.Close()
					tx.Rollback()
					return total, fmt.Errorf("reprice %s %s: %w", upstreamName, model, err)
				}
			}
			stmt.Close()
			if err := tx.Commit(); err != nil {
				return total, fmt.Errorf("reprice %s %s: %w", upstreamName, model, err)
			}
			l.rev.Add(1)
			total += int64(len(updates))
		}
		if stopped || fetched < repriceBatch {
			return total, nil
		}
	}
}
