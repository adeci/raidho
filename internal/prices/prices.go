package prices

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

type (
	Rates = upstream.Rates
	Tier  = upstream.Tier
)

// Mode is a service mode such as fast or flex.
type Mode struct {
	Name string `json:"name"`
	// Match lists the service_tier and speed values that select the mode.
	Match []string `json:"match"`
	Rates
}

type Price struct {
	Rates
	// Provider is the lower-case models.dev provider id, used for
	// provider-specific billing rules (such as long-TTL cache writes).
	Provider      string    `json:"-"`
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
	now     func() time.Time

	fetch     sync.Mutex // one fetch at a time
	mu        sync.RWMutex
	table     map[string]Price
	providers []string
	etag      string
	fetchedAt time.Time
	err       string
	errAt     time.Time
}

func New(ctx context.Context, st *store.Store, client *http.Client, url string, reg *metrics.Registry, now func() time.Time) (*Prices, error) {
	p := &Prices{store: st, client: client, url: url, metrics: reg, now: now, table: map[string]Price{}}
	t, ok, err := st.PriceTable(ctx)
	if err != nil || !ok {
		return p, err
	}
	if err := json.Unmarshal(t.Prices, &p.table); err != nil {
		return nil, fmt.Errorf("stored prices: %w", err)
	}
	for k, v := range p.table {
		if prov, _, ok := strings.Cut(k, "/"); ok {
			v.Provider = prov
			p.table[k] = v
		}
	}
	if err := json.Unmarshal(t.Wanted, &p.providers); err != nil {
		return nil, fmt.Errorf("stored prices: %w", err)
	}
	p.etag, p.fetchedAt = t.ETag, t.FetchedAt
	return p, nil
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

// stripDateSuffix removes a trailing -YYYYMMDD or -YYYY-MM-DD snapshot suffix
// so dated snapshots like claude-sonnet-4-5-20250929 or gpt-4.1-2025-04-14
// fall back to their base model entry when models.dev lacks the dated ID.
func stripDateSuffix(id string) (string, bool) {
	if n := len(id); n > 11 && id[n-11] == '-' {
		if _, err := time.Parse("2006-01-02", id[n-10:]); err == nil {
			return id[:n-11], true
		}
	}
	if n := len(id); n > 9 && id[n-9] == '-' {
		if _, err := time.Parse("20060102", id[n-8:]); err == nil {
			return id[:n-9], true
		}
	}
	return "", false
}

func (p *Prices) Lookup(provider, model string) (Price, bool) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	if prov == "" || prov == upstream.PriceFree {
		return Price{}, false
	}
	id := Normalize(model)
	p.mu.RLock()
	defer p.mu.RUnlock()
	if price, ok := p.table[prov+"/"+id]; ok {
		if price.Provider == "" {
			price.Provider = prov
		}
		return price, true
	}
	if base, ok := stripDateSuffix(id); ok {
		if price, ok := p.table[prov+"/"+base]; ok {
			if price.Provider == "" {
				price.Provider = prov
			}
			return price, true
		}
	}
	return Price{}, false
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

// HasProvider reports whether provider was included in the last successful
// price fetch.
func (p *Prices) HasProvider(provider string) bool {
	prov := strings.ToLower(strings.TrimSpace(provider))
	if prov == "" || prov == upstream.PriceFree {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Contains(p.providers, prov)
}

// Refresh fetches models.dev and keeps every model belonging to one of the
// configured providers. It skips the ETag when the provider set changed, and
// skips the download altogether when no providers are configured. A failed
// fetch keeps the last table.
func (p *Prices) Refresh(ctx context.Context, providers []string) error {
	p.fetch.Lock()
	defer p.fetch.Unlock()
	norm := make([]string, 0, len(providers))
	for _, prov := range providers {
		prov = strings.ToLower(strings.TrimSpace(prov))
		if prov != "" && prov != upstream.PriceFree {
			norm = append(norm, prov)
		}
	}
	norm = slices.Compact(slices.Sorted(slices.Values(norm)))

	if len(norm) == 0 {
		now := p.now()
		empty := map[string]Price{}
		if err := p.save(ctx, empty, norm, "", now); err != nil {
			return err
		}
		p.mu.Lock()
		p.table, p.providers, p.etag, p.fetchedAt, p.err, p.errAt = empty, norm, "", now, "", time.Time{}
		p.mu.Unlock()
		return nil
	}

	p.mu.RLock()
	etag := ""
	if slices.Equal(norm, p.providers) {
		etag = p.etag
	}
	p.mu.RUnlock()

	table, newTag, err := p.download(ctx, etag, norm)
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
	if err := p.save(ctx, table, norm, newTag, now); err != nil {
		return err
	}
	p.mu.Lock()
	p.table, p.providers, p.etag, p.fetchedAt, p.err, p.errAt = table, norm, newTag, now, "", time.Time{}
	p.mu.Unlock()
	return nil
}

// download returns a nil table on 304 Not Modified.
func (p *Prices) download(ctx context.Context, etag string, providers []string) (map[string]Price, string, error) {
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
	table, err := parse(body, providers)
	if err != nil {
		return nil, "", err
	}
	return table, resp.Header.Get("ETag"), nil
}

func (p *Prices) save(ctx context.Context, table map[string]Price, providers []string, etag string, now time.Time) error {
	rawTable, err := json.Marshal(table)
	if err != nil {
		return err
	}
	rawProviders, err := json.Marshal(providers)
	if err != nil {
		return err
	}
	return p.store.SavePriceTable(ctx, store.PriceTable{ETag: etag, FetchedAt: now, Wanted: rawProviders, Prices: rawTable})
}
