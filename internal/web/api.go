package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/catalog"
	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/upstream/static"
)

// The viewer API needs no login, so accounts appear by alias, never by e-mail.

type OverviewResponse struct {
	Now          time.Time `json:"now"`
	TZ           string    `json:"tz,omitempty"`
	TZAbbr       string    `json:"tz_abbr,omitempty"`
	Hostname     string    `json:"hostname"`
	InFlight     int       `json:"in_flight"`
	PeakInFlight int       `json:"peak_in_flight"` // today
	PeakAt       time.Time `json:"peak_at,omitzero"`
	ledger.Overview
	Accounts AccountCounts    `json:"accounts"`
	Prices   prices.Status    `json:"prices"`
	Catalog  []catalog.Status `json:"catalog"`
}

type AccountCounts struct {
	Total     int `json:"total"`
	Healthy   int `json:"healthy"`
	Cooling   int `json:"cooling"`
	AuthError int `json:"auth_error"`
	Disabled  int `json:"disabled"`
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	span := cmp.Or(r.URL.Query().Get("span"), "1h")
	if !ledger.ValidActivitySpan(span) {
		writeError(w, http.StatusBadRequest, "span: want 1h, 6h, 24h, 7d or 30d")
		return
	}
	o, err := s.Ledger.OverviewSpan(r.Context(), span)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	var counts AccountCounts
	for _, v := range s.Pool.Views() {
		counts.Total++
		switch v.State {
		case pool.Healthy:
			counts.Healthy++
		case pool.Cooling:
			counts.Cooling++
		case pool.AuthError:
			counts.AuthError++
		case pool.Disabled:
			counts.Disabled++
		}
	}
	peak, peakAt := s.Live.Peak()
	now := o.Now
	if now.IsZero() {
		now = s.Now()
	}
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, OverviewResponse{
		Now: now, TZ: tz, TZAbbr: tzAbbr, Hostname: s.Hostname, InFlight: s.Live.InFlight(), PeakInFlight: peak, PeakAt: peakAt,
		Overview: o, Accounts: counts, Prices: s.Prices.Status(), Catalog: s.Catalog.Status(),
	})
}

type Account struct {
	pool.View
	// Static upstreams only: bearer, x-api-key or none.
	Auth  string        `json:"auth,omitempty"`
	Month ledger.Totals `json:"month"`
}

type AccountsResponse struct {
	Now      time.Time `json:"now"`
	TZ       string    `json:"tz,omitempty"`
	TZAbbr   string    `json:"tz_abbr,omitempty"`
	Accounts []Account `json:"accounts"`
	Admin    bool      `json:"admin,omitempty"`
}

func (s *Server) accounts(w http.ResponseWriter, r *http.Request) {
	list, err := s.accountList(r)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	now := s.Now()
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, AccountsResponse{
		Now:      now,
		TZ:       tz,
		TZAbbr:   tzAbbr,
		Accounts: list,
		Admin:    s.adminVia(r) != "",
	})
}

func (s *Server) accountList(r *http.Request) ([]Account, error) {
	totals, err := s.Ledger.MemberTotals(r.Context(), ledger.StartOfMonth(s.Now()))
	if err != nil {
		return nil, err
	}
	month := map[pool.Key]ledger.Totals{}
	for _, t := range totals {
		month[pool.Key{Upstream: t.Upstream, Account: t.AccountID}] = t.Totals
	}
	out := []Account{}
	for _, v := range s.Pool.Views() {
		a := Account{View: v, Month: month[v.Key]}
		u, _ := s.Pool.Upstream(v.Upstream)
		if st, ok := u.(*static.Static); ok {
			a.Auth = st.Config().Auth
		}
		out = append(out, a)
	}
	return out, nil
}

type Model struct {
	catalog.Entry
	Upstream string        `json:"upstream"`
	Kind     upstream.Kind `json:"kind"`
	Today    ledger.Totals `json:"today"`
}

type ModelsResponse struct {
	Now       time.Time        `json:"now"`
	TZ        string           `json:"tz,omitempty"`
	TZAbbr    string           `json:"tz_abbr,omitempty"`
	Models    []Model          `json:"models"`
	Upstreams []catalog.Status `json:"upstreams"`
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	now := s.Now()
	groups, err := s.Ledger.ModelTotals(r.Context(), ledger.StartOfDay(now))
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	today := map[string]ledger.Totals{}
	for _, g := range groups {
		t := today[prices.Normalize(g.Label)]
		addTotals(&t, g.Totals)
		today[prices.Normalize(g.Label)] = t
	}
	out := []Model{}
	for _, e := range s.Catalog.Entries() {
		out = append(out, Model{Entry: e, Upstream: e.Upstream, Kind: e.Kind, Today: today[prices.Normalize(e.ID)]})
	}
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, ModelsResponse{Now: now, TZ: tz, TZAbbr: tzAbbr, Models: out, Upstreams: s.Catalog.Status()})
}

func addTotals(t *ledger.Totals, o ledger.Totals) {
	t.Requests += o.Requests
	t.Attempts += o.Attempts
	t.Sessions += o.Sessions
	t.Input += o.Input
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.CacheWriteLong += o.CacheWriteLong
	t.Output += o.Output
	t.Reasoning += o.Reasoning
	t.CostMicros += o.CostMicros
	t.Unpriced += o.Unpriced
	t.Failed += o.Failed
	t.ScrubbedRequests += o.ScrubbedRequests
}

type UsageResponse struct {
	Now    time.Time      `json:"now"`
	TZ     string         `json:"tz,omitempty"`
	TZAbbr string         `json:"tz_abbr,omitempty"`
	Since  time.Time      `json:"since"`
	Until  time.Time      `json:"until"`
	By     string         `json:"by"`
	Groups []ledger.Group `json:"groups"`
	Total  ledger.Totals  `json:"total"`
}

func (s *Server) usage(w http.ResponseWriter, r *http.Request) {
	f, err := s.filter(r, "24h")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	by := r.URL.Query().Get("by")
	if by == "" {
		by = "key"
	}
	if by != "key" && by != "model" && by != "account" && by != "day" {
		writeError(w, http.StatusBadRequest, "by: want key, model, account or day")
		return
	}
	groups, total, err := s.Ledger.Usage(r.Context(), f, by)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	if groups == nil {
		groups = []ledger.Group{}
	}
	now := s.Now()
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, UsageResponse{Now: now, TZ: tz, TZAbbr: tzAbbr, Since: f.Since, Until: f.Until, By: by, Groups: groups, Total: total})
}

func (s *Server) usageSeries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	span := cmp.Or(q.Get("span"), "7d")
	if !ledger.ValidUsageSeriesSpan(span) {
		writeError(w, http.StatusBadRequest, "span: want 24h, 7d or 30d")
		return
	}
	by := cmp.Or(q.Get("by"), "key")
	if by != "key" && by != "model" {
		writeError(w, http.StatusBadRequest, "by: want key or model")
		return
	}
	res, err := s.Ledger.UsageSeries(r.Context(), span, by)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	now := s.Now()
	res.Now = now
	res.TZ, res.TZAbbr = s.tzFields(now)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) usageHeatmap(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	days := 365
	if v := q.Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "days: want a positive integer")
			return
		}
		days = max(7, min(n, 730))
	}
	f := ledger.Filter{Key: q.Get("key"), Model: q.Get("model"), Account: q.Get("account")}
	res, err := s.Ledger.Heatmap(r.Context(), days, f)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	now := s.Now()
	res.Now = now
	res.TZ, res.TZAbbr = s.tzFields(now)
	writeJSON(w, http.StatusOK, res)
}

type RequestsResponse struct {
	Now      time.Time        `json:"now"`
	TZ       string           `json:"tz,omitempty"`
	TZAbbr   string           `json:"tz_abbr,omitempty"`
	Attempts []ledger.Attempt `json:"attempts"`
	// NextBefore continues the list as ?before=; 0 at the end.
	NextBefore int64 `json:"next_before"`
}

func (s *Server) requests(w http.ResponseWriter, r *http.Request) {
	f, err := s.filter(r, "1h")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	q := r.URL.Query()
	if scrubbed, err := parseBoolQuery(q.Get("scrubbed")); err != nil {
		writeError(w, http.StatusBadRequest, "scrubbed: "+err.Error())
		return
	} else {
		f.Scrubbed = scrubbed
	}
	limit := 50
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 1000 {
			writeError(w, http.StatusBadRequest, "limit: want 1 to 1000")
			return
		}
	}
	var before int64
	if v := q.Get("before"); v != "" {
		if before, err = strconv.ParseInt(v, 10, 64); err != nil {
			writeError(w, http.StatusBadRequest, "before: want an attempt id")
			return
		}
	}
	list, err := s.Ledger.Attempts(r.Context(), f, before, limit+1)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	now := s.Now()
	tz, tzAbbr := s.tzFields(now)
	resp := RequestsResponse{Now: now, TZ: tz, TZAbbr: tzAbbr}
	if len(list) > limit {
		list = list[:limit]
		resp.NextBefore = list[len(list)-1].ID
	}
	resp.Attempts = list
	writeJSON(w, http.StatusOK, resp)
}

// since is a duration (90m, 24h, 7d), "today", "month" or an RFC 3339 time;
// from and to are RFC 3339.
func (s *Server) filter(r *http.Request, defaultSince string) (ledger.Filter, error) {
	q := r.URL.Query()
	now := s.Now()
	f := ledger.Filter{
		Key: q.Get("key"), Model: q.Get("model"), Account: q.Get("account"), RequestID: q.Get("request"),
	}
	var err error
	f.Until = now.Add(time.Second)
	relBase := now
	if v := q.Get("to"); v != "" {
		if f.Until, err = time.Parse(time.RFC3339, v); err != nil {
			return f, errors.New("to: want an RFC 3339 time")
		}
		relBase = f.Until
	}
	switch {
	case q.Get("from") != "":
		if f.Since, err = time.Parse(time.RFC3339, q.Get("from")); err != nil {
			return f, errors.New("from: want an RFC 3339 time")
		}
	default:
		if f.Since, err = parseSince(cmp.Or(q.Get("since"), defaultSince), now, relBase); err != nil {
			return f, err
		}
	}
	if !f.Until.After(f.Since) {
		return f, errors.New("to must be after from/since")
	}
	return f, nil
}

func parseSince(v string, now, relBase time.Time) (time.Time, error) {
	switch v {
	case "today":
		return ledger.StartOfDay(now), nil
	case "month":
		return ledger.StartOfMonth(now), nil
	}
	if days, ok := strings.CutSuffix(v, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n > 0 {
			return relBase.AddDate(0, 0, -n), nil
		}
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return relBase.Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("since %q: want a duration like 1h or 7d, today, month, or an RFC 3339 time", v)
}

type KeyInfo struct {
	keys.Key
	LastUsedAt time.Time     `json:"last_used_at,omitzero"`
	Today      ledger.Totals `json:"today"`
	Month      ledger.Totals `json:"month"`
}

type KeysResponse struct {
	Now    time.Time `json:"now"`
	TZ     string    `json:"tz,omitempty"`
	TZAbbr string    `json:"tz_abbr,omitempty"`
	Keys   []KeyInfo `json:"keys"`
}

func (s *Server) keyList(w http.ResponseWriter, r *http.Request) {
	now := s.Now()
	out, err := s.keysInfo(r.Context(), now)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, KeysResponse{Now: now, TZ: tz, TZAbbr: tzAbbr, Keys: out})
}

func (s *Server) keysInfo(ctx context.Context, now time.Time) ([]KeyInfo, error) {
	list, err := s.Keys.List(ctx)
	if err != nil {
		return nil, err
	}
	lastUsed, err := s.Ledger.KeysLastUsed(ctx)
	if err != nil {
		return nil, err
	}
	today, err := s.Ledger.KeyTotals(ctx, ledger.StartOfDay(now))
	if err != nil {
		return nil, err
	}
	month, err := s.Ledger.KeyTotals(ctx, ledger.StartOfMonth(now))
	if err != nil {
		return nil, err
	}
	out := make([]KeyInfo, 0, len(list))
	for _, k := range list {
		out = append(out, KeyInfo{Key: k, LastUsedAt: lastUsed[k.ID], Today: today[k.ID], Month: month[k.ID]})
	}
	return out, nil
}

// Never carries the API key.
type Upstream struct {
	Name          string            `json:"name"`
	BaseURL       string            `json:"base_url"`
	Auth          string            `json:"auth"`
	HasKey        bool              `json:"has_key"`
	Formats       []upstream.Format `json:"formats"`
	PriceProvider string            `json:"price_provider"`
}

type UpstreamsResponse struct {
	Upstreams []Upstream `json:"upstreams"`
}

func (s *Server) upstreamList(w http.ResponseWriter, r *http.Request) {
	out := []Upstream{}
	for _, u := range s.Pool.Upstreams() {
		if st, ok := u.(*static.Static); ok {
			out = append(out, upstreamInfo(st.Config()))
		}
	}
	writeJSON(w, http.StatusOK, UpstreamsResponse{Upstreams: out})
}

func upstreamInfo(c static.Config) Upstream {
	return Upstream{
		Name: c.Name, BaseURL: c.BaseURL, Auth: c.Auth, HasKey: c.APIKey != "",
		Formats: c.Formats, PriceProvider: c.PriceProvider,
	}
}

type PricesResponse struct {
	Now    time.Time               `json:"now,omitzero"`
	TZ     string                  `json:"tz,omitempty"`
	TZAbbr string                  `json:"tz_abbr,omitempty"`
	Status prices.Status           `json:"status"`
	Prices map[string]prices.Price `json:"prices"`
}

func (s *Server) priceTable(w http.ResponseWriter, r *http.Request) {
	now := s.Now()
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, PricesResponse{Now: now, TZ: tz, TZAbbr: tzAbbr, Status: s.Prices.Status(), Prices: s.Prices.Table()})
}
