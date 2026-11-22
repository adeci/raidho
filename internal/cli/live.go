package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/live"
	"github.com/adeci/raidho/internal/usage"
	"github.com/adeci/raidho/internal/web"
)

var liveCmds = []*cmd{{
	path:    "live",
	flags:   "[--last 10]",
	summary: "tail attempts as they start and end, one line each",
	help: `Follows the server's live feed (GET /api/live). It first prints the attempts
in flight and the last finished ones (--last), then one line whenever an
attempt starts or ends, until interrupted. When the stream drops it
reconnects. Request and response content is never sent.

Fields of a line:
  time      when the attempt started (local time)
  event     start, end, or run (in flight when the feed was opened)
  key       client key name
  client    the client's User-Agent product, e.g. claude-cli/2.1.3
  model     model as the client called it
  account   upstream › account alias; router for rejections
  sticky    bound (the session's account), key (the key's last account) or
            new (least busy)
Ended attempts add the HTTP status and outcome (and error code), prompt
tokens with the share read from cache, output tokens, the API-equivalent
cost ("-" without a known price) and the duration.

--json prints one JSON object per line: {"event":"snapshot|start|output|end",
"data":<the event's data as the server sent it>}; output marks an attempt's
first output token.`,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.IntVar(&o.last, "last", 10, "print the last `N` finished attempts first")
	},
	run: runLive,
}}

var reconnectDelay = time.Second

// runLive fails when the first connection fails, and reconnects a feed that
// drops later.
func runLive(c *call) error {
	delay, connected := reconnectDelay, false
	for {
		err := c.api.stream(c.ctx, "/api/live", func(ev event) error {
			connected, delay = true, reconnectDelay
			return c.liveEvent(ev)
		})
		if _, refused := errors.AsType[*apiError](err); c.ctx.Err() != nil || refused || !connected {
			return err
		}
		fmt.Fprintf(c.errw, "raidho live: %v; reconnecting in %s\n", err, delay)
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, 30*time.Second)
	}
}

func (c *call) liveEvent(ev event) error {
	if c.o.json {
		line, err := json.Marshal(struct {
			Event string          `json:"event"`
			Data  json.RawMessage `json:"data"`
		}{ev.name, ev.data})
		if err != nil {
			return fmt.Errorf("live %s event: %w", ev.name, err)
		}
		c.printJSON(line)
		return nil
	}
	switch ev.name {
	case "snapshot":
		var s web.LiveSnapshot
		if err := json.Unmarshal(ev.data, &s); err != nil {
			return fmt.Errorf("live snapshot: %w", err)
		}
		n := min(max(c.o.last, 0), len(s.Recent))
		entries := append(slices.Clone(s.Recent[len(s.Recent)-n:]), s.InFlight...)
		slices.SortFunc(entries, func(a, b live.Entry) int { return cmp.Compare(a.ID, b.ID) })
		for _, e := range entries {
			name := "end"
			if e.InFlight {
				name = "run"
			}
			writeEntry(c.out, name, e)
		}
	case "start", "end":
		var e live.Entry
		if err := json.Unmarshal(ev.data, &e); err != nil {
			return fmt.Errorf("live %s event: %w", ev.name, err)
		}
		writeEntry(c.out, ev.name, e)
	}
	return nil
}

func writeEntry(w io.Writer, event string, e live.Entry) {
	line := fmt.Sprintf("%s  %-5s  %-16s  %-20s  %-28s  %-24s  %-5s", e.TS.Local().Format("15:04:05"), event,
		clip(cmp.Or(e.Key, "-"), 16), clip(cmp.Or(e.Client, "-"), 20), clip(cmp.Or(e.Model, "-"), 28), clip(servedBy(e.Upstream, e.Account), 24), cmp.Or(e.Sticky, "-"))
	switch {
	case !e.InFlight:
		status := statusText(e.Status, e.Outcome, e.ErrorCode)
		in, cache := e.Prompt(), "-"
		if in > 0 {
			cache = pct(float64(usage.Val(e.CacheRead)) / float64(in))
		}
		line += fmt.Sprintf("  %s  %s in (%s cache)  %s out  %s  %s", status, tokens(in), cache, optTokens(e.Output), usd(e.CostMicros), millis(e.DurationMS))
	case e.Stream:
		line += "  streaming"
	}
	fmt.Fprintln(w, strings.TrimRight(line, " "))
}

// servedBy reads "upstream › account", or "router" for a rejection.
func servedBy(upstream, account string) string {
	s := cmp.Or(upstream, "router")
	if account != "" && account != upstream {
		s += " › " + account
	}
	return s
}

func statusText(status int, outcome, errorCode string) string {
	s := fmt.Sprintf("%d %s", status, outcome)
	if errorCode != "" {
		s += " " + errorCode
	}
	return s
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
