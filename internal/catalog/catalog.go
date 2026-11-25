package catalog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
)

const (
	refreshTimeout = time.Minute
	missInterval   = time.Minute
)

// Entry is one model as GET /v1/models lists it.
type Entry struct {
	ID              string            `json:"id"`
	Object          string            `json:"object"`
	DisplayName     string            `json:"display_name"`
	OwnedBy         string            `json:"owned_by"`
	ContextWindow   *int64            `json:"context_window"`
	MaxOutputTokens *int64            `json:"max_output_tokens"`
	Formats         []upstream.Format `json:"formats"`
	// The release time as OpenAI and Anthropic each name it; absent when no
	// source dates the model.
	Created   int64  `json:"created,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	// Price is the base rate in USD per million tokens: null when no source
	// prices the model, all zero when it costs nothing.
	Price *prices.Rates `json:"price"`
	// Reasoning and Input, "text" with or without "image", are absent when
	// no source states them.
	Reasoning *bool    `json:"reasoning,omitempty"`
	Input     []string `json:"input,omitempty"`
	// Hidden models are routed but left out of GET /v1/models.
	Hidden bool `json:"hidden,omitempty"`

	Upstream   string        `json:"-"`
	Kind       upstream.Kind `json:"-"`
	UpstreamID string        `json:"-"` // the id the upstream lists
}

type Status struct {
	Upstream    string    `json:"upstream"`
	Models      int       `json:"models"`
	RefreshedAt time.Time `json:"refreshed_at,omitzero"`
	Error       string    `json:"error,omitempty"`
	ErrorAt     time.Time `json:"error_at,omitzero"`
}

type missState struct {
	last time.Time
	done chan struct{} // non-nil while a refresh for this format is running
}

type Catalog struct {
	pool    *pool.Pool
	prices  *prices.Prices
	store   *store.Store
	metrics *metrics.Registry
	log     *slog.Logger
	now     func() time.Time

	mu     sync.RWMutex
	lists  map[string][]upstream.Model
	status map[string]*Status

	miss      sync.Mutex
	missByFmt map[upstream.Format]*missState
}

func New(ctx context.Context, st *store.Store, p *pool.Pool, pr *prices.Prices, m *metrics.Registry, log *slog.Logger, now func() time.Time) (*Catalog, error) {
	lists, err := st.Models(ctx)
	if err != nil {
		return nil, err
	}
	return &Catalog{
		pool: p, prices: pr, store: st, metrics: m, log: log, now: now,
		lists: lists, status: map[string]*Status{}, missByFmt: map[upstream.Format]*missState{},
	}, nil
}

// Refresh refreshes every upstream when no names are given, concurrently across
// upstreams.
func (c *Catalog) Refresh(ctx context.Context, names ...string) error {
	var targets []upstream.Upstream
	for _, u := range c.pool.Upstreams() {
		if len(names) > 0 && !slices.Contains(names, u.Name()) {
			continue
		}
		targets = append(targets, u)
	}
	if len(targets) == 0 {
		return nil
	}
	if len(targets) == 1 {
		return c.refresh(ctx, targets[0])
	}
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, u := range targets {
		wg.Go(func() {
			errs[i] = c.refresh(ctx, u)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (c *Catalog) refresh(ctx context.Context, u upstream.Upstream) error {
	name := u.Name()
	keys := c.pool.Members(name)
	if _, ok := u.(upstream.OAuth); ok && len(keys) == 0 {
		// Distinguish "0 accounts exist" (clear stale ghost models) from
		// "accounts exist but temporarily disabled/auth_error" (keep cached list).
		hasAny := slices.ContainsFunc(c.pool.Views(), func(v pool.View) bool { return v.Upstream == name })
		if hasAny {
			return nil
		}
		if err := c.store.ReplaceModels(ctx, name, nil); err != nil {
			return fmt.Errorf("clear models of %s: %w", name, err)
		}
		c.mu.Lock()
		delete(c.lists, name)
		if st := c.status[name]; st != nil {
			st.Error, st.ErrorAt = "", time.Time{}
		}
		c.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	models, err := c.fetch(ctx, u, keys)
	if err == nil {
		err = c.store.ReplaceModels(ctx, name, models)
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.status[name]
	if st == nil {
		st = &Status{Upstream: name}
		c.status[name] = st
	}
	if err != nil {
		st.Error, st.ErrorAt = err.Error(), now
		c.metrics.Drift("catalog_fetch_failed")
		c.log.Warn("model list refresh failed", "upstream", name, "err", err)
		return fmt.Errorf("refresh models of %s: %w", name, err)
	}
	c.lists[name] = models
	st.RefreshedAt, st.Error, st.ErrorAt = now, "", time.Time{}
	return nil
}

// fetch unions the lists every active account of an OAuth kind sees.
func (c *Catalog) fetch(ctx context.Context, u upstream.Upstream, keys []pool.Key) ([]upstream.Model, error) {
	if _, ok := u.(upstream.OAuth); !ok {
		return u.Models(ctx, &upstream.Account{Alias: u.Name()})
	}
	union := map[string]upstream.Model{}
	var errs []error
	fetched := false
	for _, k := range keys {
		acct, err := c.pool.Account(ctx, k)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		models, err := u.Models(ctx, &acct)
		if err != nil {
			errs = append(errs, fmt.Errorf("account %s: %w", acct.Alias, err))
			continue
		}
		fetched = true
		for _, m := range models {
			if old, ok := union[m.ID]; ok {
				m.ContextWindow = max(m.ContextWindow, old.ContextWindow)
				m.MaxOutputTokens = max(m.MaxOutputTokens, old.MaxOutputTokens)
				m.DisplayName = cmp.Or(old.DisplayName, m.DisplayName)
				if m.Released.IsZero() {
					m.Released = old.Released
				}
				m.Hidden = m.Hidden && old.Hidden
				m.Reasoning, m.Images, m.Rates = cmp.Or(old.Reasoning, m.Reasoning), cmp.Or(old.Images, m.Images), cmp.Or(old.Rates, m.Rates)
				if len(old.Tiers) > 0 {
					m.Tiers = old.Tiers
				}
			}
			union[m.ID] = m
		}
	}
	if !fetched {
		return nil, errors.Join(errs...)
	}
	return slices.SortedFunc(maps.Values(union), func(a, b upstream.Model) int { return cmp.Compare(a.ID, b.ID) }), nil
}

// RefreshMiss runs after a request names a model no list has. Concurrent
// misses for the same format share one concurrent refresh, at most once a
// minute per format, without blocking other formats or ignoring caller ctx.
func (c *Catalog) RefreshMiss(ctx context.Context, f upstream.Format) {
	c.miss.Lock()
	st := c.missByFmt[f]
	if st == nil {
		st = &missState{}
		c.missByFmt[f] = st
	}
	done := st.done
	if done == nil {
		now := c.now()
		if !st.last.IsZero() && now.Sub(st.last) < missInterval {
			c.miss.Unlock()
			return
		}
		var names []string
		for _, u := range c.pool.Upstreams() {
			if slices.Contains(u.Formats(), f) {
				names = append(names, u.Name())
			}
		}
		if len(names) == 0 {
			c.miss.Unlock()
			return
		}
		st.last = now
		done = make(chan struct{})
		st.done = done
		c.miss.Unlock()

		go func() {
			defer func() {
				c.miss.Lock()
				st.done = nil
				c.miss.Unlock()
				close(done)
			}()
			// Waiting requests share this refresh, so one client leaving must
			// not cancel it, while the bounded timeout caps hung upstreams.
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
			defer cancel()
			_ = c.Refresh(rctx, names...)
		}()
	} else {
		c.miss.Unlock()
	}

	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (c *Catalog) Forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.lists, name)
	delete(c.status, name)
}

// Resolve compares ids as prices.Normalize returns them. At most one upstream
// can match: OAuth kinds' ids have no "/" and each vendor names its own
// models, and static ids carry the upstream's unique "<name>/" prefix.
func (c *Catalog) Resolve(f upstream.Format, id string) (pool.Target, bool) {
	want := prices.Normalize(id)
	ups := c.pool.Upstreams()
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, u := range ups {
		if !slices.Contains(u.Formats(), f) {
			continue
		}
		model := want
		if u.Kind() == upstream.KindStatic {
			rest, ok := strings.CutPrefix(want, u.Name()+"/")
			if !ok {
				continue
			}
			model = rest
		}
		for _, m := range c.lists[u.Name()] {
			if prices.Normalize(m.ID) == model {
				return pool.Target{Upstream: u.Name(), Model: m.ID}, true
			}
		}
	}
	return pool.Target{}, false
}

// price is what a model costs: nothing on a free upstream, else the price
// provider's entry, else the rates the upstream lists itself.
func (c *Catalog) price(u upstream.Upstream, m upstream.Model) (prices.Price, bool) {
	if u.PriceProvider() == upstream.PriceFree {
		return prices.Price{}, true
	}
	if p, ok := c.prices.Lookup(u.PriceProvider(), m.ID); ok {
		return p, true
	}
	if m.Rates != nil {
		return prices.Price{Rates: *m.Rates, Provider: u.PriceProvider(), Tiers: m.Tiers}, true
	}
	return prices.Price{}, false
}

// Price takes the model id as the upstream lists it. A model its list no
// longer has keeps the price provider's price.
func (c *Catalog) Price(upstreamName, model string) (prices.Price, bool) {
	u, ok := c.pool.Upstream(upstreamName)
	if !ok {
		return prices.Price{}, false
	}
	want := prices.Normalize(model)
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, m := range c.lists[upstreamName] {
		if prices.Normalize(m.ID) == want {
			return c.price(u, m)
		}
	}
	return c.price(u, upstream.Model{ID: model})
}

// Entries is the merged catalog, each upstream's models newest first and its
// hidden ones last. What the upstream's list leaves out comes from models.dev.
func (c *Catalog) Entries() []Entry {
	ups := c.pool.Upstreams()
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []Entry
	for _, u := range ups {
		first := len(out)
		for _, m := range c.lists[u.Name()] {
			e := Entry{
				ID: m.ID, Object: "model", DisplayName: cmp.Or(m.DisplayName, m.ID), OwnedBy: u.Name(),
				Formats: u.Formats(), Hidden: m.Hidden, Upstream: u.Name(), Kind: u.Kind(), UpstreamID: m.ID,
			}
			if u.Kind() == upstream.KindStatic {
				e.ID = u.Name() + "/" + m.ID
			}
			listed, _ := c.prices.Lookup(u.PriceProvider(), m.ID)
			window, output, released := cmp.Or(m.ContextWindow, listed.ContextWindow), cmp.Or(m.MaxOutputTokens, listed.MaxOutput), m.Released
			if released.IsZero() {
				released = listed.Released
			}
			if window > 0 {
				e.ContextWindow = &window
			}
			if output > 0 {
				e.MaxOutputTokens = &output
			}
			if !released.IsZero() {
				e.Created, e.CreatedAt = released.Unix(), released.UTC().Format(time.RFC3339)
			}
			if price, ok := c.price(u, m); ok {
				e.Price = &price.Rates
			}
			e.Reasoning = cmp.Or(m.Reasoning, listed.Reasoning)
			if images := cmp.Or(m.Images, listed.Images); images != nil {
				e.Input = []string{"text"}
				if *images {
					e.Input = append(e.Input, "image")
				}
			}
			out = append(out, e)
		}
		slices.SortFunc(out[first:], func(a, b Entry) int {
			if a.Hidden != b.Hidden {
				if a.Hidden {
					return 1
				}
				return -1
			}
			return cmp.Or(cmp.Compare(b.Created, a.Created), cmp.Compare(a.ID, b.ID))
		})
	}
	return out
}

// PriceProviders returns the sorted unique models.dev provider IDs configured
// across registered upstreams (excluding empty and upstream.PriceFree).
func (c *Catalog) PriceProviders() []string {
	ups := c.pool.Upstreams()
	var providers []string
	for _, u := range ups {
		p := strings.ToLower(strings.TrimSpace(u.PriceProvider()))
		if p == "" || p == upstream.PriceFree {
			continue
		}
		providers = append(providers, p)
	}
	return slices.Compact(slices.Sorted(slices.Values(providers)))
}

func (c *Catalog) Status() []Status {
	ups := c.pool.Upstreams()
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Status, 0, len(ups))
	for _, u := range ups {
		st := Status{Upstream: u.Name()}
		if s := c.status[u.Name()]; s != nil {
			st = *s
		}
		st.Models = len(c.lists[u.Name()])
		out = append(out, st)
	}
	return out
}
