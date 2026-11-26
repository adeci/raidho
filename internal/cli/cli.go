package cli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	exitOK    = 0
	exitError = 1 // the server or the network reported an error
	exitUsage = 2 // bad command line or missing RAIDHO_ADMIN_TOKEN
)

const defaultURL = "http://127.0.0.1:8484"

type opts struct {
	url  string
	json bool
	help bool

	since, from, to, by, key, model, account, request string
	session, outcome, outPath                         string
	limit, last, cap, days                            int
	before                                            int64
	maxGB                                             float64
	alias, allow, scrub, scrubConfig, format          string
	baseURL, auth, formats, price                     string
	admin, readKey, capture, raw, scrubbed            bool
}

type cmd struct {
	path    string   // "noun" or "noun verb"
	args    []string // positional argument names, e.g. NAME
	flags   string   // the usage line's flags
	summary string
	help    string
	admin   bool // sends RAIDHO_ADMIN_TOKEN
	offline bool // runs locally without talking to the server
	setup   func(*flag.FlagSet, *opts)
	run     func(*call) error
}

type call struct {
	ctx    context.Context
	in     *bufio.Reader
	out    io.Writer
	errw   io.Writer
	api    *client
	o      *opts
	args   []string
	set    map[string]bool
	now    func() time.Time
	getenv func(string) string
	// stdin is a terminal, so a command may prompt.
	interactive bool
}

func (c *call) flagSet(name string) bool { return c.set[name] }

func (c *call) serverNow(t time.Time) time.Time {
	if !t.IsZero() {
		return t
	}
	return c.now()
}

func (c *call) printJSON(raw []byte) {
	c.out.Write(raw)
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		io.WriteString(c.out, "\n")
	}
}

// commands are in help order.
var commands = slices.Concat(statusCmds, usageCmds, liveCmds, modelCmds, accountCmds, keyCmds, captureCmds, upstreamCmds, priceCmds, scrubCmds)

// Run runs args, without the program name, and returns the exit code.
func Run(ctx context.Context, args []string) int {
	return run(ctx, args, os.Stdin, os.Stdout, os.Stderr, os.Getenv)
}

func run(ctx context.Context, args []string, in io.Reader, out, errw io.Writer, getenv func(string) string) int {
	o := &opts{}
	gfs := globalFlagSet(o)
	if err := gfs.Parse(args); err != nil {
		fmt.Fprintf(errw, "raidho: %v\nRun 'raidho --help' for usage.\n", err)
		return exitUsage
	}
	rest := gfs.Args()
	if len(rest) == 0 {
		if o.help {
			writeTopHelp(out)
			return exitOK
		}
		writeTopHelp(errw)
		return exitUsage
	}
	if rest[0] == "help" {
		if len(rest) == 1 {
			writeTopHelp(out)
			return exitOK
		}
		c := find(strings.Join(rest[1:], " "))
		if c == nil {
			fmt.Fprintf(errw, "raidho help: unknown command %q\n", strings.Join(rest[1:], " "))
			return exitUsage
		}
		writeHelp(out, c)
		return exitOK
	}
	var c *cmd
	var cmdArgs []string
	if len(rest) >= 2 {
		if two := find(rest[0] + " " + rest[1]); two != nil {
			c, cmdArgs = two, rest[2:]
		}
	}
	if c == nil {
		c, cmdArgs = find(rest[0]), rest[1:]
	}
	if c == nil {
		fmt.Fprintf(errw, "raidho: unknown command %q\nRun 'raidho --help' for the list of commands.\n", rest[0])
		return exitUsage
	}
	fs := flagSet(c, o)
	pos, err := parse(fs, cmdArgs)
	if errors.Is(err, flag.ErrHelp) || o.help {
		writeHelp(out, c)
		return exitOK
	}
	if err == nil {
		minArgs := 0
		for _, a := range c.args {
			if !strings.HasPrefix(a, "[") {
				minArgs++
			}
		}
		if len(pos) < minArgs || len(pos) > len(c.args) {
			switch {
			case len(c.args) == 0:
				err = fmt.Errorf("unexpected argument %q", pos[0])
			case minArgs == len(c.args):
				err = fmt.Errorf("want %d argument(s) (%s), got %d", len(c.args), strings.Join(c.args, " "), len(pos))
			default:
				err = fmt.Errorf("want %d to %d argument(s) (%s), got %d", minArgs, len(c.args), strings.Join(c.args, " "), len(pos))
			}
		}
	}
	if err != nil {
		fmt.Fprintf(errw, "raidho %s: %v\nRun 'raidho %s --help' for usage.\n", c.path, err, c.path)
		return exitUsage
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	base := cmp.Or(o.url, getenv("RAIDHO_URL"), defaultURL)
	token := ""
	if c.admin {
		if token = getenv("RAIDHO_ADMIN_TOKEN"); token == "" {
			fmt.Fprintf(errw, "raidho %s: set RAIDHO_ADMIN_TOKEN to the admin token\n", c.path)
			return exitUsage
		}
	}
	err = c.run(&call{
		ctx: ctx, in: bufio.NewReader(in), out: out, errw: errw,
		api: newClient(base, token), o: o, args: pos, set: set,
		now: time.Now, getenv: getenv, interactive: isTerminal(in),
	})
	if ec, ok := errors.AsType[exitCodeError](err); ok {
		if ec.msg != "" {
			fmt.Fprintf(errw, "raidho %s: %s\n", c.path, ec.msg)
		}
		return ec.code
	}
	switch _, bad := errors.AsType[usageError](err); {
	case err == nil, errors.Is(err, context.Canceled) && ctx.Err() != nil:
		return exitOK
	case bad:
		fmt.Fprintf(errw, "raidho %s: %v\nRun 'raidho %s --help' for usage.\n", c.path, err, c.path)
		return exitUsage
	}
	fmt.Fprintf(errw, "raidho %s: %v\n", c.path, err)
	return exitError
}

// usageError is a bad command line caught while running; it exits 2.
type usageError string

func (e usageError) Error() string { return string(e) }

type exitCodeError struct {
	code int
	msg  string
}

func (e exitCodeError) Error() string { return e.msg }

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func find(path string) *cmd {
	for _, c := range commands {
		if c.path == path {
			return c
		}
	}
	return nil
}

func globalFlagSet(o *opts) *flag.FlagSet {
	fs := flag.NewFlagSet("raidho", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addGlobalFlags(fs, o)
	return fs
}

func addGlobalFlags(fs *flag.FlagSet, o *opts) {
	fs.BoolVar(&o.json, "json", o.json, "print the server's JSON answer instead of a table")
	fs.StringVar(&o.url, "url", o.url, "server `URL` (default $RAIDHO_URL, else "+defaultURL+")")
	fs.BoolVar(&o.help, "help", o.help, "show this help")
	fs.BoolVar(&o.help, "h", o.help, "show this help")
}

func flagSet(c *cmd, o *opts) *flag.FlagSet {
	fs := flag.NewFlagSet(c.path, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if c.setup != nil {
		c.setup(fs, o)
	}
	addGlobalFlags(fs, o)
	return fs
}

type boolFlag interface {
	IsBoolFlag() bool
}

// parse accepts flags interspersed with positional arguments, and stops flag
// parsing strictly at "--".
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		a := args[0]
		if a == "--" {
			return append(pos, args[1:]...), nil
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			args = args[1:]
			continue
		}
		spec := a[1:]
		if strings.HasPrefix(spec, "-") {
			spec = spec[1:]
		}
		name, _, hasEq := strings.Cut(spec, "=")
		f := fs.Lookup(name)
		if f == nil {
			if err := fs.Parse(args[:1]); err != nil {
				return nil, err
			}
			args = args[1:]
			continue
		}
		isBool := false
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			isBool = true
		}
		n := 1
		if !isBool && !hasEq {
			if len(args) < 2 {
				if err := fs.Parse(args[:1]); err != nil {
					return nil, err
				}
				return nil, fmt.Errorf("flag needs an argument: %s", a)
			}
			n = 2
		}
		if err := fs.Parse(args[:n]); err != nil {
			return nil, err
		}
		args = args[n:]
	}
	return pos, nil
}

func writeTopHelp(w io.Writer) {
	fmt.Fprint(w, `raidho pools subscription accounts, API keys and local model servers behind
one endpoint. Clients call it with their own raidho key; it records every
upstream attempt with tokens and API-equivalent cost.

Usage:
  raidho [flags] <command> [arguments] [flags]

Server commands:
  serve              run the router (raidho serve --help)
  hash-password      read a password on stdin, print its argon2id hash

`)
	for _, sec := range []struct {
		heading string
		match   func(*cmd) bool
	}{
		{"Commands that read (no token needed):", func(c *cmd) bool { return !c.admin && !c.offline }},
		{"\nAdmin commands (send RAIDHO_ADMIN_TOKEN):", func(c *cmd) bool { return c.admin }},
		{"\nOffline commands (no server needed):", func(c *cmd) bool { return c.offline }},
	} {
		fmt.Fprintln(w, sec.heading)
		for _, c := range commands {
			if sec.match(c) {
				fmt.Fprintf(w, "  %-36s %s\n", strings.Join(append([]string{c.path}, c.args...), " "), c.summary)
			}
		}
	}
	fmt.Fprint(w, `
Flags every command takes:
  --url URL    server address (default $RAIDHO_URL, else `+defaultURL+`)
  --json       print the server's JSON answer instead of an aligned table
  -h, --help   explain the command and every column it prints

Environment:
  RAIDHO_URL           server address
  RAIDHO_ADMIN_TOKEN   admin token; admin commands send it as a Bearer

Exit status: 0 on success; 1 when the server or the network reports an error
(the server's message is printed on stderr); 2 for a bad command line or a
missing RAIDHO_ADMIN_TOKEN.

Run 'raidho <command> --help' for what a command shows.
`)
}

func writeHelp(w io.Writer, c *cmd) {
	usage := []string{c.path}
	usage = append(usage, c.args...)
	if c.flags != "" {
		usage = append(usage, c.flags)
	}
	if c.offline {
		usage = append(usage, "[--json]")
	} else {
		usage = append(usage, "[--json]", "[--url URL]")
	}
	fmt.Fprintf(w, "raidho %s - %s\n\nUsage:\n  raidho %s\n\n", c.path, c.summary, strings.Join(usage, " "))
	fmt.Fprintln(w, strings.TrimSpace(c.help))
	var subs []*cmd
	for _, s := range commands {
		if strings.HasPrefix(s.path, c.path+" ") {
			subs = append(subs, s)
		}
	}
	if len(subs) > 0 {
		fmt.Fprintln(w, "\nSubcommands:")
		for _, s := range subs {
			fmt.Fprintf(w, "  %-36s %s\n", strings.Join(append([]string{s.path}, s.args...), " "), s.summary)
		}
	}
	fmt.Fprintln(w, "\nFlags:")
	fs := flagSet(c, &opts{})
	fs.VisitAll(func(f *flag.Flag) {
		if f.Name == "h" {
			return
		}
		name, usage := flag.UnquoteUsage(f)
		left := "--" + f.Name
		if name != "" {
			left += " " + name
		}
		if f.Name == "help" {
			left = "-h, --help"
		}
		fmt.Fprintf(w, "  %-22s %s\n", left, usage)
	})
	if c.admin {
		fmt.Fprintln(w, "\nAdmin command: sends RAIDHO_ADMIN_TOKEN as a Bearer token.")
	}
}
