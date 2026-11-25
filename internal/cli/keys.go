package cli

import (
	"flag"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/web"
)

const allowHelp = `RULES is a comma-separated list of UPSTREAM or UPSTREAM/MODEL, with MODEL
the id the upstream lists and * as a wildcard: claude allows every claude
model, claude/claude-opus-* only Opus, unlid/glm-* unlid's GLM models, and *
every model. The key's /v1/models lists only what it allows, and any other
model gets 404 model_not_found.`

func allowText(allow []string) string {
	if len(allow) == 1 && allow[0] == keys.AllowAll {
		return "all"
	}
	return strings.Join(allow, ",")
}

var keyCmds = []*cmd{{
	path:    "keys",
	summary: "client keys with caps and use (never the keys themselves)",
	help: `Lists every client key, revoked ones included. The router stores only each
key's SHA-256, so a key cannot be shown again; create a new one instead.

Columns:
  NAME        the key's name: a machine, project or agent
  STATE       active or revoked (with the time)
  MODELS      the models it may use: all, or its rules (see keys allow)
  LIVE        requests in flight on this key now
  CAP         in-flight cap: more concurrent requests are refused with 429
  CREATED     when the key was created
  LAST USED   when the key last sent a request
  REQ TODAY   distinct requests today
  COST TODAY  today's API-equivalent cost
  REQ MONTH   distinct requests this month
  COST MONTH  this month's API-equivalent cost`,
	run: func(c *call) error {
		var k web.KeysResponse
		raw, err := c.api.call(c.ctx, "GET", "/api/keys", nil, &k)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		t := (&table{}).text("NAME", "STATE", "MODELS").nums("LIVE", "CAP").text("CREATED", "LAST USED").nums("REQ TODAY", "COST TODAY", "REQ MONTH", "COST MONTH")
		for _, key := range k.Keys {
			state := "active"
			if !key.RevokedAt.IsZero() {
				state = "revoked " + stamp(key.RevokedAt)
			}
			t.add(key.Name, state, allowText(key.Allow), strconv.Itoa(key.InFlight), strconv.Itoa(key.Cap), stamp(key.CreatedAt), ago(key.LastUsedAt, k.Now),
				count(key.Today.Requests), costText(key.Today.CostMicros, key.Today.Unpriced),
				count(key.Month.Requests), costText(key.Month.CostMicros, key.Month.Unpriced))
		}
		t.write(c.out)
		return nil
	},
}, {
	path:    "keys create",
	args:    []string{"NAME"},
	flags:   "[--cap N] [--allow RULES]",
	summary: "create a client key and print it once",
	help: `Creates a client key called NAME and prints it on stdout, alone, so that
KEY=$(raidho keys create ci) works; the explanation goes to stderr.
The key is shown this once: the router stores only its SHA-256. Clients
send it as "Authorization: Bearer <key>" or "x-api-key: <key>".

` + allowHelp,
	admin: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.IntVar(&o.cap, "cap", 0, "in-flight cap: at most `N` concurrent requests (default 16)")
		fs.StringVar(&o.allow, "allow", "", "the models it may use: comma-separated `RULES` (default all)")
	},
	run: func(c *call) error {
		var res web.CreateKeyResponse
		req := web.CreateKeyRequest{Name: c.args[0], Cap: c.o.cap, Allow: strings.Split(c.o.allow, ",")}
		raw, err := c.api.call(c.ctx, "POST", "/api/admin/keys", req, &res)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		fmt.Fprintf(c.errw, "created key %s (in-flight cap %d, models %s); store it now, it cannot be shown again:\n",
			res.Key.Name, res.Key.Cap, allowText(res.Key.Allow))
		fmt.Fprintln(c.out, res.Secret)
		return nil
	},
}, {
	path:    "keys revoke",
	args:    []string{"NAME"},
	summary: "revoke a client key",
	help:    "Revokes the active key called NAME: its clients get 401 from now on. Its history stays in the ledger and the name can be used for a new key.",
	admin:   true,
	run: func(c *call) error {
		raw, err := c.api.call(c.ctx, "POST", "/api/admin/keys/"+url.PathEscape(c.args[0])+"/revoke", struct{}{}, nil)
		return c.done(raw, err, "revoked key "+c.args[0])
	},
}, {
	path:    "keys cap",
	args:    []string{"NAME", "N"},
	summary: "set a key's in-flight cap",
	help:    "Sets how many requests the key called NAME may have in flight at once; more are refused with 429 until one ends.",
	admin:   true,
	run: func(c *call) error {
		n, err := strconv.Atoi(c.args[1])
		if err != nil {
			return usageError(fmt.Sprintf("cap %q: want a number", c.args[1]))
		}
		raw, err := c.api.call(c.ctx, "POST", "/api/admin/keys/"+url.PathEscape(c.args[0])+"/cap", web.CapRequest{Cap: n}, nil)
		return c.done(raw, err, fmt.Sprintf("key %s: in-flight cap %d", c.args[0], n))
	},
}, {
	path:    "keys allow",
	args:    []string{"NAME", "RULES"},
	summary: "set the models a key may use",
	help:    "Replaces the rules of the active key called NAME; its next request follows them.\n\n" + allowHelp,
	admin:   true,
	run: func(c *call) error {
		raw, err := c.api.call(c.ctx, "POST", "/api/admin/keys/"+url.PathEscape(c.args[0])+"/allow", web.AllowRequest{Allow: strings.Split(c.args[1], ",")}, nil)
		return c.done(raw, err, fmt.Sprintf("key %s: models %s", c.args[0], c.args[1]))
	},
}}
