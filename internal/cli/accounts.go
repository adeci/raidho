package cli

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/web"
)

const accountColumns = `
Columns:
  ID            the account id that the account commands take (static
                upstreams have none: manage them with 'raidho upstreams')
  ACCOUNT       alias of the account, or the static upstream's name
  LABEL         the account's e-mail (shown when using /api/admin/accounts)
  KIND          claude, codex or grok (subscription OAuth), static (base URL)
  PLAN          subscription plan as the upstream reports it
  STATE         healthy, cooling (time left), auth_error (run 'accounts
                relogin ID') or disabled ('accounts enable ID')
  LIVE          attempts in flight now
  SESS          client sessions bound to the account (kept 24 h)
  QUOTA LEFT    every quota window as the upstream names it (5h, 7d, ...):
                the share left and, in parentheses, the time to its reset
  CHECKED       age of the quota reading
  MONTH ATT     upstream attempts this month
  MONTH IN/OUT  this month's prompt / output tokens
  MONTH COST    this month's API-equivalent cost (unpriced rows excluded)`

var accountCmds = []*cmd{{
	path:    "accounts",
	flags:   "[--admin]",
	summary: "pool accounts and static upstreams with state and quota",
	help: `Lists every pool member: the claude, codex and grok subscription
accounts and the static upstreams. When RAIDHO_ADMIN_TOKEN is set (or
--admin is passed), queries /api/admin/accounts and includes the LABEL
column with each account's e-mail.` + accountColumns,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.BoolVar(&o.admin, "admin", false, "query /api/admin/accounts to include account e-mails (requires RAIDHO_ADMIN_TOKEN)")
	},
	run: runAccounts,
}, {
	path:    "accounts add",
	args:    []string{"KIND"},
	flags:   "[--alias NAME]",
	summary: "enroll a claude, codex or grok subscription account",
	help: `Starts a login for a new account of KIND, claude, codex or grok.

claude: prints an authorize URL. Open it, log in with the subscription
account, approve, and paste the code#state the page shows; the command
reads it from stdin.

codex, grok: prints a verification URL and a one-time code. Open the URL,
log in (grok: the SuperGrok or X Premium+ account), enter the code; the
command waits until the login is approved.

The new account takes traffic right away. --alias names it on the dashboard
(default <kind>-<n>).`,
	admin: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.alias, "alias", "", "dashboard `NAME` of the new account (default <kind>-<n>)")
	},
	run: func(c *call) error {
		var l web.LoginResponse
		if _, err := c.api.call(c.ctx, "POST", "/api/admin/logins", web.StartLoginRequest{Kind: c.args[0], Alias: c.o.alias}, &l); err != nil {
			return err
		}
		return c.login(l)
	},
}, {
	path:    "accounts alias",
	args:    []string{"ID", "NAME"},
	summary: "rename an account on the dashboard",
	help:    "Sets the alias the dashboard, the ledger and the live feed show for the account. ID is the account id or its current alias.",
	admin:   true,
	run: func(c *call) error {
		return c.accountAction("alias", web.AliasRequest{Alias: c.args[1]}, "renamed to "+c.args[1])
	},
}, {
	path:    "accounts enable",
	args:    []string{"ID"},
	summary: "put a disabled or auth_error account back in rotation",
	help:    "Clears disabled and auth_error. A cooling deadline stays. ID is the account id or alias.",
	admin:   true,
	run:     func(c *call) error { return c.accountAction("enable", nil, "enabled") },
}, {
	path:    "accounts disable",
	args:    []string{"ID"},
	summary: "stop routing new requests to an account",
	help:    "The account keeps its login and finishes the requests it is serving. ID is the account id or alias.",
	admin:   true,
	run:     func(c *call) error { return c.accountAction("disable", nil, "disabled") },
}, {
	path:    "accounts relogin",
	args:    []string{"ID"},
	summary: "log an account in again (after auth_error or a restore)",
	help:    "Runs the same login as 'accounts add' for an existing account and replaces its credentials. It clears auth_error; disabled and any cooldown stay. ID is the account id or alias.",
	admin:   true,
	run: func(c *call) error {
		id, err := c.accountID(c.args[0])
		if err != nil {
			return err
		}
		var l web.LoginResponse
		if _, err := c.api.call(c.ctx, "POST", fmt.Sprintf("/api/admin/accounts/%d/relogin", id), struct{}{}, &l); err != nil {
			return err
		}
		return c.login(l)
	},
}, {
	path:    "accounts remove",
	args:    []string{"ID"},
	summary: "delete an account's credentials (its history stays)",
	help:    "Removes the account from the pool and wipes its credentials. Ledger rows keep naming it. ID is the account id or alias.",
	admin:   true,
	run: func(c *call) error {
		id, err := c.accountID(c.args[0])
		if err != nil {
			return err
		}
		raw, err := c.api.call(c.ctx, "DELETE", fmt.Sprintf("/api/admin/accounts/%d", id), nil, nil)
		return c.done(raw, err, "removed account "+c.args[0])
	},
}, {
	path:    "accounts refresh",
	args:    []string{"[ID]"},
	summary: "read quota from the upstream usage endpoint now (one account or all)",
	help:    "Without ID, refreshes all enabled OAuth accounts sequentially (with a 30 s per-account cooldown). With ID (account id or alias), refreshes that account and prints its fresh quota windows." + accountColumns,
	admin:   true,
	run: func(c *call) error {
		if len(c.args) == 0 {
			var res web.RefreshQuotasResponse
			raw, err := c.api.callLong(c.ctx, "POST", "/api/admin/accounts/refresh-quota", struct{}{}, &res)
			if err != nil {
				return err
			}
			if c.o.json {
				c.printJSON(raw)
			} else {
				printRefreshQuotas(c.out, res)
			}
			if len(res.Errors) > 0 {
				var parts []string
				for _, alias := range slices.Sorted(maps.Keys(res.Errors)) {
					parts = append(parts, fmt.Sprintf("%s: %s", alias, res.Errors[alias]))
				}
				return errors.New(strings.Join(parts, "; "))
			}
			return nil
		}
		id, err := c.accountID(c.args[0])
		if err != nil {
			return err
		}
		var res web.AccountResponse
		raw, err := c.api.call(c.ctx, "POST", fmt.Sprintf("/api/admin/accounts/%d/refresh-quota", id), struct{}{}, &res)
		if err != nil || c.o.json {
			c.maybeJSON(raw, err)
			return err
		}
		adminAccountsTable(web.AdminAccountsResponse{Now: c.serverNow(res.Now), Accounts: []web.AdminAccount{res.Account}}).write(c.out)
		if res.Skipped {
			if res.RetryAfterS > 0 {
				fmt.Fprintf(c.errw, "skipped refresh (fresh, wait %ds)\n", res.RetryAfterS)
			} else {
				fmt.Fprintln(c.errw, "skipped refresh (fresh)")
			}
		}
		return nil
	},
}}

func printRefreshQuotas(w io.Writer, res web.RefreshQuotasResponse) {
	if len(res.Refreshed) == 0 && len(res.Skipped) == 0 && len(res.Errors) == 0 {
		fmt.Fprintln(w, "no enabled OAuth accounts to refresh")
		return
	}
	if len(res.Refreshed) > 0 {
		fmt.Fprintf(w, "refreshed %d: %s\n", len(res.Refreshed), strings.Join(res.Refreshed, ", "))
	}
	if len(res.Skipped) > 0 {
		if res.RetryAfterS > 0 {
			fmt.Fprintf(w, "skipped %d (fresh, wait %ds): %s\n", len(res.Skipped), res.RetryAfterS, strings.Join(res.Skipped, ", "))
		} else {
			fmt.Fprintf(w, "skipped %d: %s\n", len(res.Skipped), strings.Join(res.Skipped, ", "))
		}
	}
	if len(res.Errors) > 0 {
		fmt.Fprintf(w, "failed %d: %s\n", len(res.Errors), strings.Join(slices.Sorted(maps.Keys(res.Errors)), ", "))
	}
}

func runAccounts(c *call) error {
	tok := ""
	if c.getenv != nil {
		tok = c.getenv("RAIDHO_ADMIN_TOKEN")
	}
	if c.o.admin && tok == "" {
		return usageError("set RAIDHO_ADMIN_TOKEN to the admin token")
	}
	if tok != "" {
		var a web.AdminAccountsResponse
		raw, err := newClient(c.api.base, tok).call(c.ctx, "GET", "/api/admin/accounts", nil, &a)
		if err == nil {
			if c.o.json {
				c.printJSON(raw)
				return nil
			}
			adminAccountsTable(a).write(c.out)
			return nil
		}
		ae, isAPI := errors.AsType[*apiError](err)
		if c.o.admin || !isAPI || (ae.status != http.StatusUnauthorized && ae.status != http.StatusForbidden) {
			return err
		}
	}
	var a web.AccountsResponse
	raw, err := c.api.call(c.ctx, "GET", "/api/accounts", nil, &a)
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	accountsTable(a).write(c.out)
	return nil
}

func (c *call) maybeJSON(raw []byte, err error) {
	if err == nil && c.o.json {
		c.printJSON(raw)
	}
}

func (c *call) done(raw []byte, err error, msg string) error {
	if err != nil {
		return err
	}
	if c.o.json {
		if len(raw) == 0 {
			raw = []byte(`{}`)
		}
		c.printJSON(raw)
		return nil
	}
	fmt.Fprintln(c.out, msg)
	return nil
}

func (c *call) accountAction(action string, body any, msg string) error {
	id, err := c.accountID(c.args[0])
	if err != nil {
		return err
	}
	if body == nil {
		body = struct{}{}
	}
	raw, err := c.api.call(c.ctx, "POST", fmt.Sprintf("/api/admin/accounts/%d/%s", id, action), body, nil)
	return c.done(raw, err, fmt.Sprintf("account %s: %s", c.args[0], msg))
}

// accountID takes an account id or alias.
func (c *call) accountID(arg string) (int64, error) {
	if id, err := strconv.ParseInt(arg, 10, 64); err == nil && id > 0 {
		return id, nil
	}
	var a web.AccountsResponse
	if _, err := c.api.call(c.ctx, "GET", "/api/accounts", nil, &a); err != nil {
		return 0, err
	}
	for _, acct := range a.Accounts {
		if acct.Alias == arg && acct.Key.Account > 0 {
			return acct.Key.Account, nil
		}
	}
	return 0, fmt.Errorf("no account with id or alias %q (static upstreams are managed with 'raidho upstreams')", arg)
}

// login finishes a login the server started: claude pastes back a code,
// codex and grok approve a device code.
func (c *call) login(l web.LoginResponse) error {
	var res web.AccountResponse
	var raw []byte
	var err error
	path := "/api/admin/logins/" + l.LoginID
	if l.UserCode != "" {
		fmt.Fprintf(c.errw, "Open %s\nand enter the code %s\nWaiting for the approval (expires %s)...\n", l.URL, l.UserCode, l.ExpiresAt.Local().Format("15:04"))
		raw, err = c.waitDevice(path, l.ExpiresAt, &res)
	} else {
		fmt.Fprintf(c.errw, "Open %s\nlog in, approve, and paste the code#state the page shows: ", l.URL)
		code, rerr := c.in.ReadString('\n')
		if code = strings.TrimSpace(code); code == "" {
			if rerr == nil || errors.Is(rerr, io.EOF) {
				rerr = errors.New("no code#state on stdin")
			}
			return rerr
		}
		raw, err = c.api.call(c.ctx, "POST", path, web.FinishLoginRequest{Code: code}, &res)
	}
	if err != nil || c.o.json {
		c.maybeJSON(raw, err)
		return err
	}
	a := res.Account
	fmt.Fprintf(c.out, "enrolled %s %s (id %d, %s, plan %s)\n", a.Kind, a.Alias, a.Key.Account, cmp.Or(a.Label, "no label"), cmp.Or(a.Plan, "unknown"))
	return nil
}

var retryDelay = 2 * time.Second

// Proxies may cut a long login request short. Such cuts, seen as no answer,
// 409 still finishing or 504, are retried until the login expires.
func (c *call) waitDevice(path string, expires time.Time, out any) ([]byte, error) {
	for {
		raw, err := c.api.callLong(c.ctx, "POST", path, web.FinishLoginRequest{}, out)
		ae, isAPI := errors.AsType[*apiError](err)
		retry := err != nil && c.ctx.Err() == nil && c.now().Before(expires) &&
			(!isAPI || slices.Contains([]int{http.StatusConflict, http.StatusGatewayTimeout}, ae.status))
		if !retry {
			return raw, err
		}
		select {
		case <-c.ctx.Done():
			return nil, c.ctx.Err()
		case <-time.After(retryDelay):
		}
	}
}

func accountsTable(a web.AccountsResponse) *table {
	return buildAccountsTable(a.Now, a.Accounts, nil)
}

func adminAccountsTable(a web.AdminAccountsResponse) *table {
	accts := make([]web.Account, len(a.Accounts))
	labels := make([]string, len(a.Accounts))
	for i, v := range a.Accounts {
		accts[i], labels[i] = v.Account, v.Label
	}
	return buildAccountsTable(a.Now, accts, labels)
}

func buildAccountsTable(now time.Time, accounts []web.Account, labels []string) *table {
	t := (&table{}).nums("ID").text("ACCOUNT")
	if labels != nil {
		t.text("LABEL")
	}
	t.text("KIND", "PLAN", "STATE").nums("LIVE", "SESS").text("QUOTA LEFT", "CHECKED").
		nums("MONTH ATT", "MONTH IN/OUT", "MONTH COST")
	for i, v := range accounts {
		id := "-"
		if v.Key.Account > 0 {
			id = strconv.FormatInt(v.Key.Account, 10)
		}
		state := string(v.State)
		if v.CoolingUntil.After(now) {
			state += " " + span(v.CoolingUntil.Sub(now))
		}
		for _, mc := range v.ModelCooldowns {
			state += fmt.Sprintf(", %s cooling %s", mc.Model, span(mc.Until.Sub(now)))
		}
		checked := "-"
		if v.Quota != nil {
			checked = ago(v.Quota.ObservedAt, now)
		}
		row := []string{id, v.Alias}
		if labels != nil {
			row = append(row, cmp.Or(labels[i], "-"))
		}
		row = append(row, string(v.Kind), cmp.Or(v.Plan, "-"), state, strconv.Itoa(v.InFlight), strconv.Itoa(v.Sessions),
			quotaText(v.Quota, now), checked, count(v.Month.Attempts),
			tokens(prompt(v.Month))+"/"+tokens(v.Month.Output), costText(v.Month.CostMicros, v.Month.Unpriced))
		t.add(row...)
	}
	return t
}

// quotaText lists the windows as "5h 62% (2h 05m), 7d 35% (2d 13h)".
// Windows whose reset time has passed read as reset (100%); rejected windows
// read as 0% (rejected).
func quotaText(q *upstream.Quota, now time.Time) string {
	if q == nil || len(q.Windows) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(q.Windows))
	for _, w := range q.Windows {
		if !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) {
			parts = append(parts, w.Name+" 100% (reset)")
			continue
		}
		used := w.Used
		rejected := strings.EqualFold(w.Status, "rejected")
		if rejected {
			used = 1
		}
		p := w.Name + " " + pct(max(0, 1-used))
		switch {
		case rejected && !w.ResetsAt.IsZero():
			p += " (rejected, " + span(w.ResetsAt.Sub(now)) + ")"
		case rejected:
			p += " (rejected)"
		case !w.ResetsAt.IsZero():
			p += " (" + span(w.ResetsAt.Sub(now)) + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

func costText(micros, unpriced int64) string {
	s := money(micros, unpriced)
	if unpriced > 0 {
		s += fmt.Sprintf(" +%d unpriced", unpriced)
	}
	return s
}

// money shows "-" rather than $0 when every row with tokens lacks a price.
func money(micros, unpriced int64) string {
	if micros == 0 && unpriced > 0 {
		return "-"
	}
	return dollars(float64(micros) / 1e6)
}
