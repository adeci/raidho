package cli

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/catalog"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/web"
)

var modelCmds = []*cmd{{
	path:    "models",
	summary: "models clients can call, with prices and today's use",
	help: `Lists the merged catalog: every model the upstreams list, under the id
clients call it by, with its price and today's use. Each upstream's models
are listed newest first.

Columns:
  MODEL       the id clients send: unprefixed for claude, codex and grok,
              <upstream>/<id> for static upstreams; "(hidden)" marks a model
              its upstream keeps out of its own picker, which is routed but
              not listed to clients
  UPSTREAM    the upstream that serves it
  RELEASED    release date from the upstream, else models.dev ("-" when unknown)
  CONTEXT     context window in tokens ("-" when unknown)
  MAX OUT     maximum output tokens
  IN/M        USD per million input tokens at the base rate
  OUT/M       USD per million output tokens
  CACHE R/M   USD per million tokens read from cache
  CACHE W/M   USD per million tokens written to cache (short TTL)
  REQ TODAY   distinct requests today
  COST TODAY  today's API-equivalent cost
Prices come from models.dev for the upstream's price provider, else from the
upstream's own list. They show "free" when the model costs nothing and "-"
when no source prices it; such rows count as unpriced.`,
	run: func(c *call) error {
		var m web.ModelsResponse
		raw, err := c.api.call(c.ctx, "GET", "/api/models", nil, &m)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		t := (&table{}).text("MODEL", "UPSTREAM", "RELEASED").nums("CONTEXT", "MAX OUT", "IN/M", "OUT/M", "CACHE R/M", "CACHE W/M", "REQ TODAY", "COST TODAY")
		for _, e := range m.Models {
			rates := []string{"-", "-", "-", "-"}
			if p := e.Price; p != nil {
				rates = []string{"free", "free", "free", "free"}
				if *p != (prices.Rates{}) {
					rates = []string{perM(&p.Input), perM(&p.Output), perM(&p.CacheRead), perM(&p.CacheWrite)}
				}
			}
			id := e.ID
			if e.Hidden {
				id += " (hidden)"
			}
			released := "-"
			if e.Created > 0 {
				released = time.Unix(e.Created, 0).UTC().Format(time.DateOnly)
			}
			t.add(append(append([]string{id, e.Upstream, released, optTokens(e.ContextWindow), optTokens(e.MaxOutputTokens)}, rates...),
				count(e.Today.Requests), costText(e.Today.CostMicros, e.Today.Unpriced))...)
		}
		t.write(c.out)
		return nil
	},
}, {
	path:    "models refresh",
	summary: "fetch every upstream's model list now",
	help: `Asks every upstream for its model list now, as the router does at boot, hourly
and when a client names an unknown model. A failed list keeps the last one.
Prints one row per upstream: how many models it lists, when its list was
last fetched and the last error. Exits 1 when a list could not be fetched.`,
	admin: true,
	run: func(c *call) error {
		var res web.RefreshModelsResponse
		raw, err := c.api.callLong(c.ctx, "POST", "/api/admin/models/refresh", struct{}{}, &res)
		if err != nil {
			return err
		}
		if c.o.json {
			c.printJSON(raw)
		} else {
			catalogTable(res.Catalog, c.serverNow(res.Now)).write(c.out)
		}
		if res.Error != "" {
			return errors.New(res.Error)
		}
		return nil
	},
}}

func catalogTable(list []catalog.Status, now time.Time) *table {
	t := (&table{}).text("UPSTREAM").nums("MODELS").text("LISTED", "LAST ERROR")
	for _, s := range list {
		last := "-"
		if s.Error != "" {
			last = ago(s.ErrorAt, now) + ": " + s.Error
		}
		t.add(s.Upstream, strconv.Itoa(s.Models), ago(s.RefreshedAt, now), last)
	}
	return t
}

var priceCmds = []*cmd{{
	path:    "prices",
	summary: "the models.dev price table the router uses",
	help: `Shows when prices were last fetched from models.dev (every 6 h, cut down to
the configured price providers) and the table itself, one row per price key
(<models.dev provider>/<model>).

Columns:
  PRICE KEY   provider/model as looked up: claude uses anthropic/<id>, codex
              openai/<id>, grok xai/<id>, static upstreams
              <price provider>/<id>
  IN/M        USD per million input tokens at the base rate
  OUT/M       USD per million output tokens
  CACHE R/M   USD per million tokens read from cache
  CACHE W/M   USD per million tokens written to cache (long-TTL writes cost
              2x input for Anthropic 1 h, 2.5x for OpenAI 12 h)
  TIERS       context tiers: above N prompt tokens the whole request is
              priced at that tier's rates
  MODES       priced service modes (service_tier / speed), e.g. fast, flex`,
	run: func(c *call) error {
		var p web.PricesResponse
		raw, err := c.api.call(c.ctx, "GET", "/api/prices", nil, &p)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		fmt.Fprintln(c.out, priceStatus(p.Status, c.serverNow(p.Now)))
		fmt.Fprintln(c.out)
		t := (&table{}).text("PRICE KEY").nums("IN/M", "OUT/M", "CACHE R/M", "CACHE W/M").text("TIERS", "MODES")
		for _, key := range slices.Sorted(maps.Keys(p.Prices)) {
			pr := p.Prices[key]
			var tiers, modes []string
			for _, tier := range pr.Tiers {
				tiers = append(tiers, fmt.Sprintf(">%s: %s/%s", tokens(tier.Size), perM(&tier.Input), perM(&tier.Output)))
			}
			for _, m := range pr.Modes {
				modes = append(modes, fmt.Sprintf("%s: %s/%s", m.Name, perM(&m.Input), perM(&m.Output)))
			}
			t.add(key, perM(&pr.Input), perM(&pr.Output), perM(&pr.CacheRead), perM(&pr.CacheWrite),
				cmp.Or(strings.Join(tiers, ", "), "-"), cmp.Or(strings.Join(modes, ", "), "-"))
		}
		t.write(c.out)
		return nil
	},
}, {
	path:    "prices refresh",
	summary: "fetch prices from models.dev now and reprice waiting rows",
	help: `Fetches the models.dev table now (with If-None-Match), then prices the ledger
rows that were written before their model had a price. Prints the table's
state and how many rows were repriced. Exits 1 when the fetch failed; the
last table stays in use.`,
	admin: true,
	run: func(c *call) error {
		var res web.RefreshPricesResponse
		raw, err := c.api.callLong(c.ctx, "POST", "/api/admin/prices/refresh", struct{}{}, &res)
		if err != nil {
			return err
		}
		if c.o.json {
			c.printJSON(raw)
		} else {
			fmt.Fprintf(c.out, "%s\nrepriced %s ledger rows\n", priceStatus(res.Status, c.serverNow(res.Now)), count(res.Repriced))
		}
		if res.Error != "" {
			return errors.New(res.Error)
		}
		return nil
	},
}}

func priceStatus(s prices.Status, now time.Time) string {
	line := fmt.Sprintf("prices: %d models from models.dev, fetched %s", s.Models, ago(s.FetchedAt, now))
	if s.Error != "" {
		line += fmt.Sprintf("; the last fetch failed %s: %s", ago(s.ErrorAt, now), s.Error)
	}
	return line
}
