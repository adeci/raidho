package grok

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// Quota reads nothing: api.x.ai answers carry request and token rate limits
// but no credits, and a snapshot from them would replace the billing one.
func (*Grok) Quota(http.Header, time.Time) *upstream.Quota { return nil }

// FetchQuota reads the Grok CLI's billing endpoint as omp's xai-oauth usage
// provider does: the weekly credits first, then the monthly included quota
// for unified billing or when the credits say nothing.
//
// The 7d credits and the month's included quota are shared windows that drive
// cooling at 100% (matching Claude's wallet-safe policy: an on-demand cap is
// shown for visibility but does not keep burning paid overage after included
// quota is spent). The per-product shares of the credits are notes.
func (g *Grok) FetchQuota(ctx context.Context, acct *upstream.Account) (*upstream.Quota, error) {
	now := g.env.Now()
	weekCfg, err := g.billing(ctx, acct, "?format=credits")
	week := weekCfg.weekly(now)
	unified := weekCfg != nil && weekCfg.Unified
	var monthCfg *billingConfig
	if week == nil || unified {
		var merr error
		monthCfg, merr = g.billing(ctx, acct, "")
		err = errors.Join(err, merr)
	}
	month := monthCfg.monthly()
	// Unified credits without a percentage count only when the default
	// payload confirms there is no monthly quota. A monthly counter over its
	// limit beside them may not be enforced (omp issue 13806).
	uncertain := false
	if week != nil && week.inferred && unified {
		uncertain = month != nil && month.used >= month.limit
		if month != nil || monthCfg == nil || !monthCfg.noMonthlyQuota(now) {
			week = nil
		}
	}
	if week == nil && month == nil {
		if err != nil {
			return nil, fmt.Errorf("grok billing: %w", err)
		}
		return nil, errors.New("grok billing: neither weekly credits nor a monthly quota")
	}

	var onDemand float64
	hasCap := false
	if weekCfg != nil {
		onDemand, hasCap = weekCfg.onDemand()
	}
	if !hasCap && monthCfg != nil {
		onDemand, hasCap = monthCfg.onDemand()
	}
	q := &upstream.Quota{Plan: g.plan(ctx, acct), ObservedAt: now}
	if week != nil {
		q.Windows = append(q.Windows, upstream.Window{Name: "7d", Used: week.used, ResetsAt: week.end, Shared: true})
		q.Notes = week.shares
	}
	if month != nil {
		q.Windows = append(q.Windows, upstream.Window{Name: "month", Used: month.used / month.limit, ResetsAt: month.end, Shared: !uncertain})
	}
	if hasCap {
		q.Windows = append(q.Windows, upstream.Window{Name: "on_demand", Used: onDemand, Shared: false})
	}
	return q, nil
}

func (g *Grok) billing(ctx context.Context, acct *upstream.Account, query string) (*billingConfig, error) {
	body, err := g.get(ctx, g.billingURL+"/v1/billing"+query, bearer(acct.AccessToken))
	if err != nil {
		return nil, err
	}
	var r struct {
		Config *billingConfig `json:"config"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	return r.Config, nil
}

// plan is the tier name the Grok CLI's settings carry, e.g. SuperGrok. It is
// empty when they cannot be read.
func (g *Grok) plan(ctx context.Context, acct *upstream.Account) string {
	body, err := g.get(ctx, g.billingURL+"/v1/settings", bearer(acct.AccessToken))
	if err != nil {
		return ""
	}
	var r struct {
		Tier string `json:"subscription_tier_display"`
	}
	if json.Unmarshal(body, &r) != nil {
		return ""
	}
	return r.Tier
}

type billingConfig struct {
	CurrentPeriod *struct {
		Type  string `json:"type"`
		Start string `json:"start"`
		End   string `json:"end"`
	} `json:"currentPeriod"`
	CreditUsagePercent json.RawMessage `json:"creditUsagePercent"`
	ProductUsage       []struct {
		Product      string          `json:"product"`
		UsagePercent json.RawMessage `json:"usagePercent"`
	} `json:"productUsage"`
	Unified            bool   `json:"isUnifiedBillingUser"`
	BillingPeriodStart string `json:"billingPeriodStart"`
	BillingPeriodEnd   string `json:"billingPeriodEnd"`
	MonthlyLimit       amount `json:"monthlyLimit"`
	Used               amount `json:"used"`
	OnDemandCap        amount `json:"onDemandCap"`
	OnDemandUsed       amount `json:"onDemandUsed"`
}

type weekCredits struct {
	end      time.Time
	used     float64
	inferred bool
	shares   map[string]string // product → its share of the credits
}

// weekly reads the credits of a weekly period as omp does. A period without
// a percentage has had no use yet, which counts only while it runs.
func (b *billingConfig) weekly(now time.Time) *weekCredits {
	if b == nil || b.CurrentPeriod == nil || !strings.Contains(strings.ToUpper(b.CurrentPeriod.Type), "WEEK") {
		return nil
	}
	end, ok := period(b.CurrentPeriod.Start, b.CurrentPeriod.End)
	if !ok {
		return nil
	}
	w := &weekCredits{end: end}
	switch pct, ok := percent(b.CreditUsagePercent); {
	case absent(b.CreditUsagePercent):
		if !end.After(now) {
			return nil
		}
		w.inferred = true
	case ok:
		w.used = pct / 100
	default:
		return nil
	}
	for _, p := range b.ProductUsage {
		pct, ok := 0.0, true
		if !absent(p.UsagePercent) {
			pct, ok = percent(p.UsagePercent)
		}
		if name := strings.TrimSpace(p.Product); name != "" && ok {
			if w.shares == nil {
				w.shares = map[string]string{}
			}
			w.shares[name] = strconv.FormatFloat(pct, 'f', -1, 64) + "% of 7d"
		}
	}
	return w
}

type monthQuota struct {
	end         time.Time
	used, limit float64
}

// monthly reads the included quota of unified billing as omp does. A limit
// of zero is no quota.
func (b *billingConfig) monthly() *monthQuota {
	if b == nil {
		return nil
	}
	end, ok := period(b.BillingPeriodStart, b.BillingPeriodEnd)
	limit, hasLimit := b.MonthlyLimit.value()
	used, hasUsed := b.Used.value()
	if !ok || !hasLimit || limit <= 0 || !hasUsed {
		return nil
	}
	return &monthQuota{end: end, used: used, limit: limit}
}

// noMonthlyQuota reports whether the payload confirms the account has no
// monthly quota, as omp's confirmsNoMonthlyQuota does.
func (b *billingConfig) noMonthlyQuota(now time.Time) bool {
	if limit, ok := b.MonthlyLimit.value(); ok {
		return limit == 0
	}
	w := b.weekly(now)
	return w != nil && w.inferred
}

// onDemand is the used share of a positive on-demand cap. An omitted
// onDemandUsed means zero spent.
func (b *billingConfig) onDemand() (float64, bool) {
	limit, hasLimit := b.OnDemandCap.value()
	if !hasLimit || limit <= 0 {
		return 0, false
	}
	var used float64
	if !absent(b.OnDemandUsed.Val) {
		var ok bool
		used, ok = b.OnDemandUsed.value()
		if !ok {
			return 0, false
		}
	}
	return used / limit, true
}

// period returns the end of a billing period that ends after it starts.
func period(start, end string) (time.Time, bool) {
	s, err := time.Parse(time.RFC3339Nano, start)
	if err != nil {
		return time.Time{}, false
	}
	e, err := time.Parse(time.RFC3339Nano, end)
	if err != nil || !e.After(s) {
		return time.Time{}, false
	}
	return e.UTC(), true
}

// amount is xAI's {"val": n}.
type amount struct {
	Val json.RawMessage `json:"val"`
}

func (a amount) value() (float64, bool) {
	v, ok := number(a.Val)
	return v, ok && v >= 0
}

func percent(raw json.RawMessage) (float64, bool) {
	p, ok := number(raw)
	return p, ok && !math.IsNaN(p) && !math.IsInf(p, 0) && p >= 0
}

func absent(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

// number reads a JSON number or a numeric string, as omp's toNumber does.
func number(raw json.RawMessage) (float64, bool) {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return 0, false
	}
	switch v := v.(type) {
	case float64:
		return v, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	return 0, false
}
