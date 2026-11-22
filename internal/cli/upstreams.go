package cli

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/web"
)

var upstreamCmds = []*cmd{{
	path:    "upstreams",
	summary: "static upstreams: API providers and local model servers",
	help: `Lists the static upstreams: OpenAI- or Anthropic-compatible servers reached at
a base URL, with an API key or none. Clients call their models as
<upstream>/<model id>.

Columns:
  NAME            the upstream's name, the prefix of its model ids
  BASE URL        where requests go (path and query are appended unchanged)
  AUTH            how the key is sent: bearer (Authorization: Bearer),
                  x-api-key, or none (local servers)
  KEY             stored, missing, or - for auth none; never the key itself
  FORMATS         the wire formats it serves: messages, responses, chat
  PRICES          where its prices come from: a models.dev provider, free
                  (its traffic costs nothing) or own list (the prices the
                  upstream lists itself; a model it prices nowhere is unpriced)`,
	run: func(c *call) error {
		var u web.UpstreamsResponse
		raw, err := c.api.call(c.ctx, "GET", "/api/upstreams", nil, &u)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		t := (&table{}).text("NAME", "BASE URL", "AUTH", "KEY", "FORMATS", "PRICES")
		for _, s := range u.Upstreams {
			key := "-"
			switch {
			case s.Auth == "none":
			case s.HasKey:
				key = "stored"
			default:
				key = "missing"
			}
			formats := make([]string, len(s.Formats))
			for i, f := range s.Formats {
				formats[i] = string(f)
			}
			t.add(s.Name, s.BaseURL, s.Auth, key, strings.Join(formats, ","), cmp.Or(s.PriceProvider, "own list"))
		}
		t.write(c.out)
		return nil
	},
}, {
	path:    "upstreams add",
	args:    []string{"NAME"},
	flags:   "--url U [--auth bearer|x-api-key|none] [--formats chat,responses,messages] [--price-provider P]",
	summary: "add an API provider or local server",
	help: `Adds a static upstream called NAME (lower-case letters, digits, '.', '_',
'-') and fetches its model list from <url>/v1/models. Requests go to <url>
plus the client's path (/v1/chat/completions, /v1/responses, /v1/messages),
so --url is the part before /v1. Its models become callable as
NAME/<model id> on the routes of its formats.

The API key is read from stdin when --auth is not none, so it never shows
up in the process list or shell history:
  pass show groq | raidho upstreams add groq --url https://api.groq.com/openai \
    --formats chat --price-provider groq
  raidho upstreams add leviathan --url http://leviathan:8080 --auth none \
    --price-provider free

To change an upstream, use the admin page (or remove and add it again).
Here --url is the upstream's address; the router's comes from
RAIDHO_URL.`,
	admin: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.baseURL, "url", "", "the upstream's base `URL`")
		fs.StringVar(&o.auth, "auth", "bearer", "how the key is sent: `MODE` bearer, x-api-key or none (default bearer)")
		fs.StringVar(&o.formats, "formats", "chat", "comma-separated wire `FORMATS` it serves: chat, responses, messages (default chat)")
		fs.StringVar(&o.price, "price-provider", "", "models.dev provider `P` to price its models by, or free; empty: the prices the upstream lists itself")
	},
	run: runAddUpstream,
}, {
	path:    "upstreams remove",
	args:    []string{"NAME"},
	summary: "remove a static upstream",
	help:    "Removes the static upstream NAME and its models from the catalog. Its history stays in the ledger.",
	admin:   true,
	run: func(c *call) error {
		raw, err := c.api.call(c.ctx, "DELETE", "/api/admin/upstreams/"+url.PathEscape(c.args[0]), nil, nil)
		return c.done(raw, err, "removed upstream "+c.args[0])
	},
}}

func runAddUpstream(c *call) error {
	if c.o.baseURL == "" {
		return usageError("--url is required")
	}
	req := web.UpstreamRequest{Name: c.args[0], BaseURL: c.o.baseURL, Auth: c.o.auth, PriceProvider: c.o.price}
	for f := range strings.SplitSeq(c.o.formats, ",") {
		if f = strings.TrimSpace(f); f != "" {
			req.Formats = append(req.Formats, upstream.Format(f))
		}
	}
	if c.o.auth != "none" {
		if c.interactive {
			fmt.Fprintf(c.errw, "API key for %s (typing shows it; pipe it in to avoid that): ", req.Name)
		}
		line, err := c.in.ReadString('\n')
		if req.APIKey = strings.TrimSpace(line); req.APIKey == "" {
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			return usageError("no API key on stdin (use --auth none for a server without one)")
		}
	}
	var res web.UpstreamResponse
	raw, err := c.api.call(c.ctx, "POST", "/api/admin/upstreams", req, &res)
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	if res.ModelsError != "" {
		fmt.Fprintf(c.out, "added upstream %s, but listing its models failed: %s\n", res.Upstream.Name, res.ModelsError)
		return nil
	}
	fmt.Fprintf(c.out, "added upstream %s: %d models, callable as %s/<model>\n", res.Upstream.Name, res.Models, res.Upstream.Name)
	return nil
}
