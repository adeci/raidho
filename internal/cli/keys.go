package cli

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/scrub"
	"github.com/adeci/raidho/internal/web"
)

const allowHelp = `RULES is a comma-separated list of [!]UPSTREAM or [!]UPSTREAM/MODEL, with
MODEL the id the upstream lists and * as a wildcard. Rules are evaluated in
order (last match wins): claude allows every claude model, claude/claude-opus-*
only Opus, !grok denies grok (starting with a specific ! rule implicitly begins
with *), claude,!claude/claude-fable-* allows Claude except Fable, * allows
every model, and !* denies every model. The key's /v1/models lists only what it
allows, and any other model gets 404 model_not_found.`

func allowText(allow []string) string {
	if len(allow) == 1 && allow[0] == keys.AllowAll {
		return "all"
	}
	if len(allow) == 1 && allow[0] == keys.DenyAll {
		return "none"
	}
	return strings.Join(allow, ",")
}

var keyCmds = []*cmd{{
	path:    "keys",
	flags:   "[--admin]",
	summary: "client keys with caps and use (never the keys themselves)",
	help: `Lists every client key, revoked ones included. The router stores only each
key's SHA-256, so a key cannot be shown again; create a new one instead.
When RAIDHO_ADMIN_TOKEN is set (or --admin is passed), queries /api/admin/keys
and includes the CAPTURE and SCRUB columns.

Columns:
  NAME        the key's name: a machine, project or agent
  STATE       active or revoked (with the time)
  MODELS      the models it may use: all, or its rules (see keys allow)
  CAPTURE     on, off, or - for revoked keys (shown when using /api/admin/keys)
  SCRUB       off, redact, block, or - for revoked keys (shown when using /api/admin/keys)
  LIVE        requests in flight on this key now
  CAP         in-flight cap: more concurrent requests are refused with 429
  CREATED     when the key was created
  LAST USED   when the key last sent a request
  REQ TODAY   distinct requests today
  COST TODAY  today's API-equivalent cost
  REQ MONTH   distinct requests this month
  COST MONTH  this month's API-equivalent cost`,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.BoolVar(&o.admin, "admin", false, "query /api/admin/keys to include capture and scrub status (requires RAIDHO_ADMIN_TOKEN)")
	},
	run: runKeys,
}, {
	path:    "keys create",
	args:    []string{"NAME"},
	flags:   "[--cap N] [--allow RULES] [--capture] [--scrub off|redact|block] [--color #RRGGBB]",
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
		fs.BoolVar(&o.capture, "capture", false, "enable admin-only payload capture for this key (default off)")
		fs.StringVar(&o.scrub, "scrub", "", "secret scrubbing `MODE`: off, redact, or block (default off)")
		fs.StringVar(&o.color, "color", "", "dashboard series `COLOR` as #RRGGBB (default auto)")
	},
	run: func(c *call) error {
		scrubMode := ""
		if strings.TrimSpace(c.o.scrub) != "" {
			m, err := scrub.ParseMode(c.o.scrub)
			if err != nil {
				return usageError(err.Error())
			}
			scrubMode = string(m)
		}
		color, err := keys.ParseColor(c.o.color)
		if err != nil {
			return usageError(err.Error())
		}
		var res web.CreateKeyResponse
		req := web.CreateKeyRequest{
			Name:    c.args[0],
			Cap:     c.o.cap,
			Allow:   strings.Split(c.o.allow, ","),
			Capture: c.o.capture,
			Scrub:   scrubMode,
			Color:   color,
		}
		raw, err := c.api.call(c.ctx, "POST", "/api/admin/keys", req, &res)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		extra := ""
		if res.Key.Capture {
			extra += ", capture on"
		}
		if res.Key.Scrub != "" && res.Key.Scrub != string(scrub.Off) {
			extra += ", scrub " + res.Key.Scrub
		}
		fmt.Fprintf(c.errw, "created key %s (in-flight cap %d, models %s%s); store it now, it cannot be shown again:\n",
			res.Key.Name, res.Key.Cap, allowText(res.Key.Allow), extra)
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
}, {
	path:    "keys capture",
	args:    []string{"NAME", "on|off"},
	summary: "turn admin-only payload capture on or off for a key",
	help: `Enables or disables payload capture for the active key called NAME.
Applies immediately to new requests; requests already in flight finish with
the setting they started with.`,
	admin: true,
	run: func(c *call) error {
		var on bool
		switch strings.ToLower(c.args[1]) {
		case "on", "true", "1":
			on = true
		case "off", "false", "0":
			on = false
		default:
			return usageError(fmt.Sprintf("capture %q: want on or off", c.args[1]))
		}
		raw, err := c.api.call(c.ctx, "POST", "/api/admin/keys/"+url.PathEscape(c.args[0])+"/capture", web.CaptureRequest{Capture: on}, nil)
		state := "off"
		if on {
			state = "on"
		}
		return c.done(raw, err, fmt.Sprintf("key %s: capture %s", c.args[0], state))
	},
}, {
	path:    "keys scrub",
	args:    []string{"NAME", "off|redact|block"},
	summary: "set secret scrubbing mode for a key",
	help: `Sets outbound secret scrubbing for the active key called NAME to off, redact,
or block. Applies immediately to new requests; requests already in flight keep
their request-start setting.`,
	admin: true,
	run: func(c *call) error {
		mode, err := scrub.ParseMode(c.args[1])
		if err != nil {
			return usageError(err.Error())
		}
		raw, err := c.api.call(c.ctx, "POST", "/api/admin/keys/"+url.PathEscape(c.args[0])+"/scrub", web.ScrubRequest{Scrub: string(mode)}, nil)
		return c.done(raw, err, fmt.Sprintf("key %s: scrub %s", c.args[0], mode))
	},
}, {
	path:    "keys color",
	args:    []string{"NAME", "COLOR"},
	summary: "set a key's dashboard color (#RRGGBB or auto)",
	help:    "Sets the dashboard dot and graph color for the active key called NAME, or resets to automatic palette with 'auto'.",
	admin:   true,
	run: func(c *call) error {
		color, err := keys.ParseColor(c.args[1])
		if err != nil {
			return usageError(err.Error())
		}
		raw, err := c.api.call(c.ctx, "POST", "/api/admin/keys/"+url.PathEscape(c.args[0])+"/color", web.ColorRequest{Color: color}, nil)
		label := cmp.Or(color, "auto")
		return c.done(raw, err, fmt.Sprintf("key %s: color %s", c.args[0], label))
	},
}}

func runKeys(c *call) error {
	tok := ""
	if c.getenv != nil {
		tok = c.getenv("RAIDHO_ADMIN_TOKEN")
	}
	if c.o.admin && tok == "" {
		return usageError("set RAIDHO_ADMIN_TOKEN to the admin token")
	}
	if tok != "" {
		var k web.AdminKeysResponse
		raw, err := newClient(c.api.base, tok).call(c.ctx, "GET", "/api/admin/keys", nil, &k)
		if err == nil {
			if c.o.json {
				c.printJSON(raw)
				return nil
			}
			adminKeysTable(k).write(c.out)
			return nil
		}
		ae, isAPI := errors.AsType[*apiError](err)
		if c.o.admin || !isAPI || (ae.status != http.StatusUnauthorized && ae.status != http.StatusForbidden) {
			return err
		}
	}
	var k web.KeysResponse
	raw, err := c.api.call(c.ctx, "GET", "/api/keys", nil, &k)
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	keysTable(k).write(c.out)
	return nil
}

func keysTable(k web.KeysResponse) *table {
	return buildKeysTable(k.Now, k.Keys, nil, nil)
}

func adminKeysTable(k web.AdminKeysResponse) *table {
	infos := make([]web.KeyInfo, len(k.Keys))
	caps := make([]bool, len(k.Keys))
	scrubs := make([]string, len(k.Keys))
	for i, v := range k.Keys {
		infos[i], caps[i], scrubs[i] = v.KeyInfo, v.Capture, v.Scrub
	}
	return buildKeysTable(k.Now, infos, caps, scrubs)
}

func buildKeysTable(now time.Time, list []web.KeyInfo, captures []bool, scrubs []string) *table {
	t := (&table{}).text("NAME", "STATE", "MODELS")
	if captures != nil {
		t.text("CAPTURE", "SCRUB")
	}
	t.nums("LIVE", "CAP").text("CREATED", "LAST USED").nums("REQ TODAY", "COST TODAY", "REQ MONTH", "COST MONTH")
	for i, key := range list {
		state := "active"
		if !key.RevokedAt.IsZero() {
			state = "revoked " + stamp(key.RevokedAt)
		}
		row := []string{key.Name, state, allowText(key.Allow)}
		if captures != nil {
			capText := "off"
			scrubText := cmp.Or(scrubs[i], string(scrub.Off))
			if !key.RevokedAt.IsZero() {
				capText = "-"
				scrubText = "-"
			} else if captures[i] {
				capText = "on"
			}
			row = append(row, capText, scrubText)
		}
		row = append(row,
			strconv.Itoa(key.InFlight), strconv.Itoa(key.Cap), stamp(key.CreatedAt), ago(key.LastUsedAt, now),
			count(key.Today.Requests), costText(key.Today.CostMicros, key.Today.Unpriced),
			count(key.Month.Requests), costText(key.Month.CostMicros, key.Month.Unpriced))
		t.add(row...)
	}
	return t
}
