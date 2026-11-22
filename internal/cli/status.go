package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/web"
)

var statusCmds = []*cmd{{
	path:    "status",
	summary: "pool summary: today's totals and every account, like the dashboard's overview",
	help: `Prints the dashboard's headline numbers, then one row per pool member
(subscription accounts and static upstreams), then where prices and model
lists come from. "today" and "month" are the server's local day and month.

Summary lines:
  in flight        attempts running now, and today's peak
  requests today   distinct client requests (attempts include failovers)
  tokens today     prompt tokens (input, cache reads and writes) plus output
  cost             API-equivalent cost: what the traffic would cost at API
                   prices; unpriced rows have tokens but no known price and
                   are left out of every $ total
  healthy          members taking traffic / all members

Columns:
  ACCOUNT          the alias of a subscription account, or a static upstream
  KIND             claude, codex, grok (subscription OAuth) or static (base URL)
  PLAN             the subscription plan the upstream reports
  STATE            healthy, cooling (with time left), auth_error (re-login
                   needed) or disabled
  LIVE             attempts in flight on this member now
  SESS             client sessions bound to this member (kept 24 h)
  QUOTA LEFT       each quota window as the upstream names it, with the share
                   left and the time to its reset
  CHECKED          age of the quota reading
  MONTH ATT        upstream attempts this month
  MONTH IN/OUT     this month's prompt / output tokens
  MONTH COST       this month's API-equivalent cost

--json prints {"overview": <GET /api/overview>, "accounts": <GET /api/accounts>}.`,
	run: runStatus,
}}

func runStatus(c *call) error {
	var o web.OverviewResponse
	rawO, err := c.api.call(c.ctx, "GET", "/api/overview", nil, &o)
	if err != nil {
		return err
	}
	var a web.AccountsResponse
	rawA, err := c.api.call(c.ctx, "GET", "/api/accounts", nil, &a)
	if err != nil {
		return err
	}
	if c.o.json {
		out, _ := json.Marshal(map[string]json.RawMessage{"overview": rawO, "accounts": rawA})
		c.printJSON(out)
		return nil
	}
	t, m, l := o.Today, o.Month, o.Last60s
	peak := ""
	if !o.PeakAt.IsZero() {
		peak = " at " + o.PeakAt.Local().Format("15:04")
	}
	fmt.Fprintf(c.out, "raidho at %s%s\n", c.api.base, paren(o.Hostname))
	fmt.Fprintf(c.out, "in flight %d (peak %d%s today) · requests today %s (%s attempts) · tokens today %s, %s of the prompt from cache\n",
		o.InFlight, o.PeakInFlight, peak, count(t.Requests), count(t.Attempts), tokens(prompt(t)+t.Output), cacheShare(t))
	fmt.Fprintf(c.out, "cost today %s%s · month %s%s · healthy %d/%d%s\n",
		money(t.CostMicros, t.Unpriced), unpricedNote(t.Unpriced), money(m.CostMicros, m.Unpriced), unpricedNote(m.Unpriced),
		o.Accounts.Healthy, o.Accounts.Total, troubles(o.Accounts))
	fmt.Fprintf(c.out, "last 60s: %s attempts, %s in / %s out · month: %s attempts, %s in / %s out\n",
		count(l.Attempts), tokens(prompt(l)), tokens(l.Output), count(m.Attempts), tokens(prompt(m)), tokens(m.Output))
	e := o.TodayEvents
	fmt.Fprintf(c.out, "today: %d failed · %d overloaded · %d quota · %d policy · %d saturated\n\n",
		t.Failed, e.Overloaded, e.Quota, e.Policy, e.Saturated)
	accountsTable(a).write(c.out)
	fmt.Fprintln(c.out)
	fmt.Fprintln(c.out, sources(o, a.Now))
	return nil
}

func paren(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

func prompt(t ledger.Totals) int64 { return t.Input + t.CacheRead + t.CacheWrite + t.CacheWriteLong }

func cacheShare(t ledger.Totals) string {
	if prompt(t) == 0 {
		return "0%"
	}
	return pct(float64(t.CacheRead) / float64(prompt(t)))
}

func unpricedNote(n int64) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf(" (+%s unpriced rows)", count(n))
}

func troubles(c web.AccountCounts) string {
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{{c.Cooling, "cooling"}, {c.AuthError, "auth_error"}, {c.Disabled, "disabled"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	return paren(strings.Join(parts, ", "))
}

func sources(o web.OverviewResponse, now time.Time) string {
	p := o.Prices
	parts := []string{"prices: models.dev " + ago(p.FetchedAt, now)}
	if p.Error != "" {
		parts[0] += fmt.Sprintf(", last fetch failed %s: %s", ago(p.ErrorAt, now), p.Error)
	}
	for _, s := range o.Catalog {
		part := fmt.Sprintf("%s %d models", s.Upstream, s.Models)
		if s.Error != "" {
			part += fmt.Sprintf(" (refresh failed %s: %s)", ago(s.ErrorAt, now), s.Error)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " · ")
}
