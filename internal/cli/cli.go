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

	since, by, key, model, account string
	limit, last, cap               int
	before                         int64
	alias, allow                   string
	baseURL, auth, formats, price  string
}

type cmd struct {
	path    string   // "noun" or "noun verb"
	args    []string // positional argument names, e.g. NAME
	flags   string   // the usage line's flags
	summary string
	help    string
	admin   bool // sends RAIDHO_ADMIN_TOKEN
	setup   func(*flag.FlagSet, *opts)
	run     func(*call) error
}

type call struct {
	ctx  context.Context
	in   *bufio.Reader
	out  io.Writer
	errw io.Writer
	api  *client
	o    *opts
	args []string
	now  func() time.Time
	// stdin is a terminal, so a command may prompt.
	interactive bool
}

func (c *call) printJSON(raw []byte) {
	c.out.Write(raw)
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		io.WriteString(c.out, "\n")
	}
}

// commands are in help order.
var commands = slices.Concat(statusCmds, usageCmds, liveCmds, modelCmds, accountCmds, keyCmds, upstreamCmds, priceCmds)

// Run runs args, without the program name, and returns the exit code.
func Run(ctx context.Context, args []string) int {
	return run(ctx, args, os.Stdin, os.Stdout, os.Stderr, os.Getenv)
}

func run(ctx context.Context, args []string, in io.Reader, out, errw io.Writer, getenv func(string) string) int {
	words := leadingWords(args)
	if len(words) == 0 || words[0] == "help" {
		switch {
		case len(words) > 1:
			c := lookup(words[1:])
			if c == nil {
				fmt.Fprintf(errw, "raidho help: unknown command %q\n", strings.Join(words[1:], " "))
				return exitUsage
			}
			writeHelp(out, c)
		case len(words) == 0 && !slices.ContainsFunc(args, isHelpFlag):
			writeTopHelp(errw)
			return exitUsage
		default:
			writeTopHelp(out)
		}
		return exitOK
	}
	c := lookup(words)
	if c == nil {
		fmt.Fprintf(errw, "raidho: unknown command %q\nRun 'raidho --help' for the list of commands.\n", words[0])
		return exitUsage
	}
	o := &opts{}
	fs := flagSet(c, o)
	pos, err := parse(fs, dropPath(args, c.path))
	if errors.Is(err, flag.ErrHelp) || o.help {
		writeHelp(out, c)
		return exitOK
	}
	if err == nil && len(pos) != len(c.args) {
		err = fmt.Errorf("want %d argument(s) (%s), got %d", len(c.args), strings.Join(c.args, " "), len(pos))
		if len(c.args) == 0 {
			err = fmt.Errorf("unexpected argument %q", pos[0])
		}
	}
	if err != nil {
		fmt.Fprintf(errw, "raidho %s: %v\nRun 'raidho %s --help' for usage.\n", c.path, err, c.path)
		return exitUsage
	}
	base := cmp.Or(o.url, getenv("RAIDHO_URL"), defaultURL)
	token := ""
	if c.admin {
		if token = getenv("RAIDHO_ADMIN_TOKEN"); token == "" {
			fmt.Fprintf(errw, "raidho %s: set RAIDHO_ADMIN_TOKEN to the admin token\n", c.path)
			return exitUsage
		}
	}
	err = c.run(&call{ctx: ctx, in: bufio.NewReader(in), out: out, errw: errw, api: newClient(base, token), o: o, args: pos, now: time.Now, interactive: isTerminal(in)})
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

func isHelpFlag(a string) bool { return a == "-h" || a == "--help" || a == "-help" }

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// leadingWords returns up to three non-flag arguments, skipping the value of
// a global --url: "help", a noun and a verb at most.
func leadingWords(args []string) []string {
	var words []string
	for i := 0; i < len(args) && len(words) < 3; i++ {
		a := args[i]
		switch {
		case a == "--url" || a == "-url":
			i++
		case strings.HasPrefix(a, "-"):
			if len(words) > 0 {
				return words
			}
		default:
			words = append(words, a)
		}
	}
	return words
}

func lookup(words []string) *cmd {
	if len(words) > 1 {
		if c := find(words[0] + " " + words[1]); c != nil {
			return c
		}
	}
	return find(words[0])
}

func find(path string) *cmd {
	for _, c := range commands {
		if c.path == path {
			return c
		}
	}
	return nil
}

func dropPath(args []string, path string) []string {
	rest := slices.Clone(args)
	for w := range strings.FieldsSeq(path) {
		for i, a := range rest {
			if a == w {
				rest = slices.Delete(rest, i, i+1)
				break
			}
		}
	}
	return rest
}

func flagSet(c *cmd, o *opts) *flag.FlagSet {
	fs := flag.NewFlagSet(c.path, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if c.setup != nil {
		c.setup(fs, o)
	}
	fs.BoolVar(&o.json, "json", false, "print the server's JSON answer instead of a table")
	if fs.Lookup("url") == nil { // upstreams add takes --url for the upstream
		fs.StringVar(&o.url, "url", "", "server `URL` (default $RAIDHO_URL, else "+defaultURL+")")
	}
	fs.BoolVar(&o.help, "help", false, "show this help")
	fs.BoolVar(&o.help, "h", false, "show this help")
	return fs
}

// parse also accepts flags after positional arguments; package flag stops at
// the first one.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos, args = append(pos, args[0]), args[1:]
	}
}

func writeTopHelp(w io.Writer) {
	fmt.Fprint(w, `raidho pools subscription accounts, API keys and local model servers behind
one endpoint. Clients call it with their own raidho key; it records every
upstream attempt with tokens and API-equivalent cost.

Usage:
  raidho <command> [arguments] [flags]

Server commands:
  serve              run the router (raidho serve --help)
  hash-password      read a password on stdin, print its argon2id hash

`)
	for _, admin := range []bool{false, true} {
		if admin {
			fmt.Fprintln(w, "\nAdmin commands (send RAIDHO_ADMIN_TOKEN):")
		} else {
			fmt.Fprintln(w, "Commands that read (no token needed):")
		}
		for _, c := range commands {
			if c.admin == admin {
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
	usage = append(usage, "[--json]")
	if !strings.Contains(c.flags, "--url") {
		usage = append(usage, "[--url URL]")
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
