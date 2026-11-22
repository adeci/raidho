package prices

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
)

const DefaultURL = "https://models.dev/api.json"

type Rates = upstream.Rates

// Tier rates apply to the whole request once the prompt, counting cache reads
// and writes, exceeds Size tokens.
type Tier struct {
	Size int64 `json:"size"`
	Rates
}

// Mode is a service mode such as fast or flex.
type Mode struct {
	Name string `json:"name"`
	// Match lists the service_tier and speed values that select the mode.
	Match []string `json:"match"`
	Rates
}

type Price struct {
	Rates
	Tiers         []Tier    `json:"tiers,omitempty"`
	Modes         []Mode    `json:"modes,omitempty"`
	ContextWindow int64     `json:"context_window,omitempty"`
	MaxOutput     int64     `json:"max_output,omitempty"`
	Released      time.Time `json:"released,omitzero"`
	// Reasoning and Images (image input) are nil when the source says
	// nothing.
	Reasoning *bool `json:"reasoning,omitempty"`
	Images    *bool `json:"images,omitempty"`
}

type Status struct {
	FetchedAt time.Time `json:"fetched_at,omitzero"`
	ETag      string    `json:"etag,omitempty"`
	Models    int       `json:"models"`
	Error     string    `json:"error,omitempty"`
	ErrorAt   time.Time `json:"error_at,omitzero"`
}

type Prices struct {
	store   *store.Store
	client  *http.Client
	url     string
	metrics *metrics.Registry
	log     *slog.Logger
	now     func() time.Time

	fetch     sync.Mutex // one fetch at a time
	mu        sync.RWMutex
	table     map[string]Price
	wanted    []string
	etag      string
	fetchedAt time.Time
	err       string
	errAt     time.Time
}

func New(ctx context.Context, st *store.Store, client *http.Client, url string, m *metrics.Registry, log *slog.Logger, now func() time.Time) (*Prices, error) {
	p := &Prices{store: st, client: client, url: url, metrics: m, log: log, now: now, table: map[string]Price{}}
	t, ok, err := st.PriceTable(ctx)
	if err != nil || !ok {
		return p, err
	}
	if err := json.Unmarshal(t.Prices, &p.table); err != nil {
		return nil, fmt.Errorf("stored prices: %w", err)
	}
	if err := json.Unmarshal(t.Wanted, &p.wanted); err != nil {
		return nil, fmt.Errorf("stored prices: %w", err)
	}
	p.etag, p.fetchedAt = t.ETag, t.FetchedAt
	return p, nil
}

func Key(provider, model string) string {
	return strings.ToLower(provider) + "/" + Normalize(model)
}

// Normalize drops a trailing "[...]" suffix such as Claude Code's "[1m]".
func Normalize(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if strings.HasSuffix(model, "]") {
		if i := strings.LastIndexByte(model, '['); i > 0 {
			model = model[:i]
		}
	}
	return model
}

func (p *Prices) Lookup(provider, model string) (Price, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	price, ok := p.table[Key(provider, model)]
	return price, ok
}

func (p *Prices) Table() map[string]Price {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return maps.Clone(p.table)
}

func (p *Prices) Status() Status {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return Status{FetchedAt: p.fetchedAt, ETag: p.etag, Models: len(p.table), Error: p.err, ErrorAt: p.errAt}
}

// Refresh skips the ETag when wanted changed, because the stored table holds
// only the keys it was cut to. A failed fetch keeps the last table.
func (p *Prices) Refresh(ctx context.Context, wanted []string) error {
	p.fetch.Lock()
	defer p.fetch.Unlock()
	wanted = slices.Compact(slices.Sorted(slices.Values(wanted)))
	p.mu.RLock()
	etag := ""
	if slices.Equal(wanted, p.wanted) {
		etag = p.etag
	}
	p.mu.RUnlock()

	table, newTag, err := p.download(ctx, etag, wanted)
	if err != nil {
		p.mu.Lock()
		p.err, p.errAt = err.Error(), p.now()
		p.mu.Unlock()
		p.metrics.Drift("price_fetch_failed")
		return err
	}
	if table == nil {
		p.mu.RLock()
		table = p.table
		p.mu.RUnlock()
	}
	now := p.now()
	if err := p.save(ctx, table, wanted, newTag, now); err != nil {
		return err
	}
	p.mu.Lock()
	p.table, p.wanted, p.etag, p.fetchedAt, p.err, p.errAt = table, wanted, newTag, now, "", time.Time{}
	p.mu.Unlock()
	return nil
}

// download returns a nil table on 304 Not Modified.
func (p *Prices) download(ctx context.Context, etag string, wanted []string) (map[string]Price, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return nil, "", err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetch prices: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotModified:
		return nil, etag, nil
	case http.StatusOK:
	default:
		return nil, "", fmt.Errorf("fetch prices: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, "", fmt.Errorf("fetch prices: %w", err)
	}
	table, err := parse(body, wanted)
	if err != nil {
		return nil, "", err
	}
	return table, resp.Header.Get("ETag"), nil
}

func (p *Prices) save(ctx context.Context, table map[string]Price, wanted []string, etag string, now time.Time) error {
	rawTable, err := json.Marshal(table)
	if err != nil {
		return err
	}
	rawWanted, err := json.Marshal(wanted)
	if err != nil {
		return err
	}
	return p.store.SavePriceTable(ctx, store.PriceTable{ETag: etag, FetchedAt: now, Wanted: rawWanted, Prices: rawTable})
}
