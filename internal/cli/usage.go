package cli

import (
	"cmp"
	"flag"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/usage"
	"github.com/adeci/raidho/internal/web"
)

const sinceHelp = "window: a duration (`D`) like 90m, 24h or 7d, 'today', 'month' or an RFC 3339 time"

func filterFlags(fs *flag.FlagSet, o *opts) {
	fs.StringVar(&o.from, "from", "", "start of window as an RFC 3339 `TIME` (overrides --since)")
	fs.StringVar(&o.to, "to", "", "end of window as an RFC 3339 `TIME` (default now)")
	fs.StringVar(&o.key, "key", "", "only requests made with the client key called `K`")
	fs.StringVar(&o.model, "model", "", "only model `M`, as clients call it (static upstreams: <upstream>/<id>)")
	fs.StringVar(&o.account, "account", "", "only account alias or static upstream `A`")
}

func filterQuery(o *opts) url.Values {
	q := url.Values{}
	for k, v := range map[string]string{
		"since": o.since, "from": o.from, "to": o.to,
		"key": o.key, "model": o.model, "account": o.account,
		"request": o.request, "by": o.by,
	} {
		if v != "" {
			q.Set(k, v)
		}
	}
	return q
}

var usageCmds = []*cmd{{
	path:    "usage",
	flags:   "[--since 24h] [--from T] [--to T] [--by key|model|account|day] [--key K] [--model M] [--account A]",
	summary: "tokens and API-equivalent cost, grouped by key, model, account or day",
	help: `Sums the ledger, one row per group, busiest first (days in order), and a
total. The ledger has one row per upstream attempt and per router
rejection; requests count distinct client requests.

Columns:
  KEY|MODEL|ACCOUNT|DAY  the group; (none) for rows without one, (router)
                for rejections no account served
  REQUESTS      distinct client requests
  ATTEMPTS      upstream attempts, failovers and rejections included
  SESSIONS      distinct client sessions
  INPUT         input tokens billed at the base rate (cache excluded)
  CACHE READ    prompt tokens read from cache
  CACHE WRITE   prompt tokens written to cache (short and long TTL)
  OUTPUT        output tokens, reasoning included
  FAILED        attempts that failed, were truncated, errored upstream or
                were rejected by the router
  COST          API-equivalent cost: the traffic at API prices (subscription
                traffic too); "+N unpriced" counts rows with tokens but no
                known price, which the cost leaves out`,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.since, "since", "", sinceHelp+" (default 24h)")
		fs.StringVar(&o.by, "by", "", "group by `G`: key, model, account or day (default key)")
		filterFlags(fs, o)
	},
	run: func(c *call) error {
		var u web.UsageResponse
		raw, err := c.api.call(c.ctx, "GET", "/api/usage?"+filterQuery(c.o).Encode(), nil, &u)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		fmt.Fprintf(c.out, "usage by %s, %s to %s\n\n", u.By, stamp(u.Since), stamp(u.Until))
		t := (&table{}).text(strings.ToUpper(u.By)).nums("REQUESTS", "ATTEMPTS", "SESSIONS", "INPUT", "CACHE READ", "CACHE WRITE", "OUTPUT", "FAILED", "COST")
		row := func(label string, g ledger.Totals) {
			t.add(label, count(g.Requests), count(g.Attempts), count(g.Sessions), tokens(g.Input), tokens(g.CacheRead),
				tokens(g.CacheWrite+g.CacheWriteLong), tokens(g.Output), count(g.Failed), costText(g.CostMicros, g.Unpriced))
		}
		for _, g := range u.Groups {
			row(g.Label, g.Totals)
		}
		row("total", u.Total)
		t.write(c.out)
		return nil
	},
}, {
	path:    "requests",
	flags:   "[--since 1h] [--from T] [--to T] [--key K] [--model M] [--account A] [--request ID] [--scrubbed] [--limit 50] [--before ID]",
	summary: "upstream attempts, newest first",
	help: `Lists ledger rows newest first: one per upstream attempt (a request that
failed over has several, sharing its REQUEST id) and one per router
rejection. Request and response content is never stored.

Columns:
  TIME      when the attempt started (local time)
  REQUEST   first 8 characters of the request id
  KEY       client key name
  MODEL     model as the client called it
  ACCOUNT   upstream › account alias that served the attempt; router for
            rejections and health probes no account served
  STICKY    how the account was chosen: bound (the session's account),
            key (the key's last account on this upstream) or new
  STATUS    HTTP status and outcome (completed, failed, incomplete,
            truncated, client_closed, upstream_error, rejected, probe), with
            the error code when there is one
  TTFT      time to the first output token
  DURATION  time until the attempt ended
  INPUT     input tokens at the base rate
  CACHE R   prompt tokens read from cache
  CACHE W   prompt tokens written to cache
  OUTPUT    output tokens, reasoning included
  COST      API-equivalent cost
A "-" token count was not reported by the upstream; a "-" cost has no known
price yet (the row is repriced when one appears).

When more rows match than --limit, the last line gives the --before value
for the next page.`,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.since, "since", "", sinceHelp+" (default 1h)")
		filterFlags(fs, o)
		fs.StringVar(&o.request, "request", "", "only attempts of request `ID` (within --since / --from..--to)")
		fs.BoolVar(&o.scrubbed, "scrubbed", false, "only attempts where the secret scrubber matched")
		fs.IntVar(&o.limit, "limit", 50, "print at most `N` rows (1-1000)")
		fs.Int64Var(&o.before, "before", 0, "continue below attempt `ID` (from the previous page)")
	},
	run: func(c *call) error {
		q := filterQuery(c.o)
		q.Set("limit", strconv.Itoa(c.o.limit))
		if c.o.scrubbed {
			q.Set("scrubbed", "1")
		}
		if c.o.before > 0 {
			q.Set("before", strconv.FormatInt(c.o.before, 10))
		}
		var r web.RequestsResponse
		raw, err := c.api.call(c.ctx, "GET", "/api/requests?"+q.Encode(), nil, &r)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		t := (&table{}).text("TIME", "REQUEST", "KEY", "MODEL", "ACCOUNT", "STICKY", "STATUS").
			nums("TTFT", "DURATION", "INPUT", "CACHE R", "CACHE W", "OUTPUT", "COST")
		for _, a := range r.Attempts {
			ttft := "-"
			if a.TTFT != nil {
				ttft = millis(*a.TTFT)
			}
			t.add(a.TS.Local().Format("01-02 15:04:05"), short(a.RequestID), cmp.Or(a.Key, "-"), cmp.Or(a.Model, "-"), servedBy(a.Upstream, a.Account),
				cmp.Or(a.Sticky, "-"), statusText(a.Status, a.Outcome, a.ErrorCode), ttft, millis(a.Duration), optTokens(a.Input), optTokens(a.CacheRead),
				optTokens(sumTokens(a.CacheWrite, a.CacheWriteLong)), optTokens(a.Output), usd(a.CostMicros))
		}
		t.write(c.out)
		if r.NextBefore > 0 {
			fmt.Fprintf(c.out, "\nmore: --before %d\n", r.NextBefore)
		}
		return nil
	},
}}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func sumTokens(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	return new(usage.Val(a) + usage.Val(b))
}
