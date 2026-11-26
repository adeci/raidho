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
	flags:   "--base-url U [--auth bearer|x-api-key|none] [--formats chat,responses,messages] [--price-provider P]",
	summary: "add an API provider or local server",
	help: `Adds a static upstream called NAME (lower-case letters, digits, '.', '_',
'-') and fetches its model list from <base-url>/v1/models. Requests go to
<base-url> plus the client's path (/v1/chat/completions, /v1/responses,
/v1/messages), so --base-url is the part before /v1. Its models become
callable as NAME/<model id> on the routes of its formats.

The API key is read from stdin when --auth is not none, so it never shows
up in the process list or shell history:
  pass show groq | raidho upstreams add groq --base-url https://api.groq.com/openai \
    --formats chat --price-provider groq
  raidho upstreams add leviathan --base-url http://leviathan:8080 --auth none \
    --price-provider free`,
	admin: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.baseURL, "base-url", "", "the upstream's base `URL`")
		fs.StringVar(&o.auth, "auth", "bearer", "how the key is sent: `MODE` bearer, x-api-key or none (default bearer)")
		fs.StringVar(&o.formats, "formats", "chat", "comma-separated wire `FORMATS` it serves: chat, responses, messages (default chat)")
		fs.StringVar(&o.price, "price-provider", "", "models.dev provider `P` to price its models by, or free; empty: the prices the upstream lists itself")
	},
	run: runAddUpstream,
}, {
	path:    "upstreams edit",
	args:    []string{"NAME"},
	flags:   "[--base-url U] [--auth bearer|x-api-key|none] [--formats chat,responses,messages] [--price-provider P] [--read-key]",
	summary: "edit a static upstream (omitted flags keep their current values)",
	help: `Updates the static upstream NAME and refreshes its model list. Any flag
omitted keeps the upstream's current value; pass --price-provider "" to
fall back to the prices the upstream lists itself.

The stored API key is kept unless --read-key is passed (reading the new key
from stdin) or --auth switches from none to bearer/x-api-key:
  pass show groq | raidho upstreams edit groq --read-key
  raidho upstreams edit groq --formats chat,responses`,
	admin: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.baseURL, "base-url", "", "the upstream's base `URL`")
		fs.StringVar(&o.auth, "auth", "", "how the key is sent: `MODE` bearer, x-api-key or none")
		fs.StringVar(&o.formats, "formats", "", "comma-separated wire `FORMATS` it serves: chat, responses, messages")
		fs.StringVar(&o.price, "price-provider", "", "models.dev provider `P` to price its models by, free, or empty for own list")
		fs.BoolVar(&o.readKey, "read-key", false, "read a new API key from stdin")
	},
	run: runEditUpstream,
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

func parseFormats(s string) []upstream.Format {
	var out []upstream.Format
	for f := range strings.SplitSeq(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, upstream.Format(f))
		}
	}
	return out
}

func readAPIKey(c *call, name string) (string, error) {
	if c.interactive {
		fmt.Fprintf(c.errw, "API key for %s (typing shows it; pipe it in to avoid that): ", name)
	}
	line, err := c.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	key := strings.TrimSpace(line)
	if key == "" {
		return "", usageError("no API key on stdin (use --auth none for a server without one)")
	}
	return key, nil
}

func runAddUpstream(c *call) error {
	if c.o.baseURL == "" {
		return usageError("--base-url is required")
	}
	req := web.UpstreamRequest{
		Name:          c.args[0],
		BaseURL:       c.o.baseURL,
		Auth:          c.o.auth,
		Formats:       parseFormats(c.o.formats),
		PriceProvider: c.o.price,
	}
	if c.o.auth != "none" {
		key, err := readAPIKey(c, req.Name)
		if err != nil {
			return err
		}
		req.APIKey = key
	}
	var res web.UpstreamResponse
	raw, err := c.api.callLong(c.ctx, "POST", "/api/admin/upstreams", req, &res)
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

func runEditUpstream(c *call) error {
	if !c.flagSet("base-url") && !c.flagSet("auth") && !c.flagSet("formats") && !c.flagSet("price-provider") && !c.o.readKey {
		return usageError("nothing to change: pass at least one of --base-url, --auth, --formats, --price-provider or --read-key")
	}
	var list web.UpstreamsResponse
	if _, err := c.api.call(c.ctx, "GET", "/api/upstreams", nil, &list); err != nil {
		return err
	}
	var cur *web.Upstream
	for i := range list.Upstreams {
		if list.Upstreams[i].Name == c.args[0] {
			cur = &list.Upstreams[i]
			break
		}
	}
	if cur == nil {
		return fmt.Errorf("no static upstream %q", c.args[0])
	}
	req := web.UpstreamRequest{
		Name:          cur.Name,
		BaseURL:       cur.BaseURL,
		Auth:          cur.Auth,
		Formats:       cur.Formats,
		PriceProvider: cur.PriceProvider,
	}
	if c.flagSet("base-url") {
		req.BaseURL = c.o.baseURL
	}
	if c.flagSet("auth") {
		req.Auth = c.o.auth
	}
	if c.flagSet("formats") {
		req.Formats = parseFormats(c.o.formats)
	}
	if c.flagSet("price-provider") {
		req.PriceProvider = c.o.price
	}
	if c.o.readKey && req.Auth == "none" {
		return usageError("--read-key cannot be used with --auth none")
	}
	if c.o.readKey || (req.Auth != "none" && !cur.HasKey) {
		key, err := readAPIKey(c, req.Name)
		if err != nil {
			return err
		}
		req.APIKey = key
	}
	var res web.UpstreamResponse
	raw, err := c.api.callLong(c.ctx, "PUT", "/api/admin/upstreams/"+url.PathEscape(cur.Name), req, &res)
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	if res.ModelsError != "" {
		fmt.Fprintf(c.out, "updated upstream %s, but listing its models failed: %s\n", res.Upstream.Name, res.ModelsError)
		return nil
	}
	fmt.Fprintf(c.out, "updated upstream %s: %d models, callable as %s/<model>\n", res.Upstream.Name, res.Models, res.Upstream.Name)
	return nil
}
