package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/adeci/raidho/internal/scrub"
)

var scrubCmds = []*cmd{{
	path:    "scrub",
	summary: "test secret scrubbing rules offline (see subcommands)",
	help:    "Offline tools for inspecting built-in/custom secret scrubbing rules and testing payloads with the same engine the proxy runs.",
	offline: true,
	run: func(*call) error {
		return usageError("specify a subcommand: test or rules")
	},
}, {
	path:    "scrub test",
	args:    []string{"[FILE|-]"},
	flags:   "[--config FILE] [--format auto|text|json]",
	summary: "scan a file or stdin offline with the proxy's scrub engine",
	help: `Scans FILE (or stdin when FILE is omitted or '-') using the exact same
internal/scrub engine as the proxy. Never prints raw secret values.

Exit status:
  0  clean (no findings)
  1  one or more secrets matched
  2  invalid flags, config, input file, or malformed JSON`,
	offline: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.scrubConfig, "config", "", "optional scrub config JSON `FILE`")
		fs.StringVar(&o.format, "format", "auto", "input `FORMAT`: auto, text, or json")
	},
	run: runScrubTest,
}, {
	path:    "scrub rules",
	flags:   "[--config FILE]",
	summary: "list secret scrubbing rules offline",
	help: `Prints every built-in and custom rule known to the scrubber.

Columns:
  ID           stable rule identifier
  CATEGORY     rule category
  ENABLED      yes or no (after applying --config)
  DESCRIPTION  short rule summary`,
	offline: true,
	setup: func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.scrubConfig, "config", "", "optional scrub config JSON `FILE`")
	},
	run: runScrubRules,
}}

func newOfflineScrubber(configPath string) (*scrub.Scrubber, error) {
	var cfg scrub.Config
	if configPath != "" {
		var err error
		cfg, err = scrub.LoadConfig(configPath)
		if err != nil {
			return nil, err
		}
	}
	return scrub.New([32]byte{}, cfg)
}

func runScrubTest(c *call) error {
	format := strings.ToLower(strings.TrimSpace(cmp.Or(c.o.format, "auto")))
	switch format {
	case "auto", "text", "json":
	default:
		return usageError(fmt.Sprintf("format %q: want auto, text, or json", c.o.format))
	}

	sc, err := newOfflineScrubber(c.o.scrubConfig)
	if err != nil {
		return exitCodeError{code: exitUsage, msg: err.Error()}
	}

	var data []byte
	if len(c.args) == 0 || c.args[0] == "-" {
		data, err = io.ReadAll(c.in)
	} else {
		data, err = os.ReadFile(c.args[0])
	}
	if err != nil {
		return exitCodeError{code: exitUsage, msg: err.Error()}
	}

	resolved := format
	if resolved == "auto" {
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
			resolved = "json"
		} else {
			resolved = "text"
		}
	}

	var res scrub.Result
	if resolved == "json" {
		res, err = sc.ScrubJSON(0, scrub.Redact, data)
	} else {
		res, err = sc.ScrubText(0, scrub.Redact, data)
	}
	if err != nil {
		return exitCodeError{code: exitUsage, msg: err.Error()}
	}

	if c.o.json {
		counts := res.RuleCounts
		if counts == nil {
			counts = map[string]int{}
		}
		out := struct {
			Format       string         `json:"format"`
			Hits         int            `json:"hits"`
			Changed      bool           `json:"changed"`
			RuleCounts   map[string]int `json:"rule_counts"`
			Unrewritable []string       `json:"unrewritable,omitempty"`
			Redacted     string         `json:"redacted,omitempty"`
		}{
			Format:       resolved,
			Hits:         res.Hits,
			Changed:      res.Changed,
			RuleCounts:   counts,
			Unrewritable: res.Unrewritable,
		}
		if res.Hits > 0 && len(res.Unrewritable) == 0 {
			out.Redacted = string(res.Body)
		}
		enc := json.NewEncoder(c.out)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(out); err != nil {
			return exitCodeError{code: exitUsage, msg: err.Error()}
		}
		if res.Hits > 0 {
			return exitCodeError{code: exitError}
		}
		return nil
	}

	if res.Hits == 0 {
		fmt.Fprintf(c.out, "clean (0 findings, format %s)\n", resolved)
		return nil
	}

	fmt.Fprintf(c.out, "found %d secret(s) (format %s)\n", res.Hits, resolved)
	type ruleHit struct {
		rule string
		hits int
	}
	rows := make([]ruleHit, 0, len(res.RuleCounts))
	for id, n := range res.RuleCounts {
		rows = append(rows, ruleHit{rule: id, hits: n})
	}
	slices.SortFunc(rows, func(a, b ruleHit) int {
		return cmp.Or(cmp.Compare(b.hits, a.hits), cmp.Compare(a.rule, b.rule))
	})
	t := (&table{}).text("RULE").nums("HITS")
	for _, r := range rows {
		t.add(r.rule, strconv.Itoa(r.hits))
	}
	t.write(c.out)
	if len(res.Unrewritable) > 0 {
		fmt.Fprintf(c.out, "\nunrewritable: %s\n", strings.Join(res.Unrewritable, ", "))
	}
	return exitCodeError{code: exitError}
}

func runScrubRules(c *call) error {
	sc, err := newOfflineScrubber(c.o.scrubConfig)
	if err != nil {
		return exitCodeError{code: exitUsage, msg: err.Error()}
	}
	rules := sc.Rules()
	if c.o.json {
		enc := json.NewEncoder(c.out)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(struct {
			Rules []scrub.RuleInfo `json:"rules"`
		}{Rules: rules}); err != nil {
			return exitCodeError{code: exitUsage, msg: err.Error()}
		}
		return nil
	}
	t := (&table{}).text("ID", "CATEGORY", "ENABLED", "DESCRIPTION")
	for _, r := range rules {
		enabled := "no"
		if r.Enabled {
			enabled = "yes"
		}
		t.add(r.ID, r.Category, enabled, r.Description)
	}
	t.write(c.out)
	return nil
}
