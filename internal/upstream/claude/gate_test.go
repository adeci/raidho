package claude

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/adeci/raidho/internal/upstream"
)

// loadRequest reads a request as the router hands it to Admit and Prepare.
func loadRequest(t *testing.T, name string) *upstream.Request {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "gate", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Path   string              `json:"path"`
		Header map[string][]string `json:"header"`
		Body   json.RawMessage     `json:"body"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	path, query, _ := strings.Cut(f.Path, "?")
	r := &upstream.Request{Route: upstream.RouteMessages, Path: path, Query: query, Header: http.Header{}, Body: f.Body}
	if strings.HasSuffix(path, "/count_tokens") {
		r.Route = upstream.RouteCountTokens
	}
	for k, vs := range f.Header {
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}
	return r
}

func setHeader(k, v string) func(*upstream.Request) {
	return func(r *upstream.Request) { r.Header.Set(k, v) }
}

func setSystem(system string) func(*upstream.Request) {
	return func(r *upstream.Request) {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(r.Body, &body); err != nil {
			panic(err)
		}
		if system == "" {
			delete(body, "system")
		} else {
			body["system"] = json.RawMessage(system)
		}
		r.Body, _ = json.Marshal(body)
	}
}

// Each testdata/gate file names its source: a recorded Claude Code 2.1.325
// request, trimmed, or one constructed for another client.
func TestAdmit(t *testing.T) {
	tests := []struct {
		name    string
		fixture string
		edit    func(*upstream.Request)
		admit   bool
	}{
		{"interactive main turn", "interactive-main", nil, true},
		{"claude -p main turn, Agent SDK identity", "print-main", nil, true},
		{"subagent", "subagent", nil, true},
		{"compaction", "compaction", nil, true},
		{"session title on Haiku, no claude-code beta", "title-haiku", nil, true},
		{"WebFetch summary on Haiku, no claude-code beta", "webfetch-haiku", nil, true},
		{"count_tokens, headers only", "count-tokens", nil, true},
		{"background request, x-app cli-bg", "interactive-main", setHeader("X-App", "cli-bg"), true},
		{"Agent SDK preset identity as a string system", "print-main", setSystem(`"You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK.\n\nmore"`), true},
		{"billing block alone", "print-main", setSystem(`[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.325.ff3; cc_entrypoint=sdk-cli;"},{"type":"text","text":"Your own prompt."}]`), true},
		{"pi with Claude Code shaping", "pi-shaped", nil, true},

		{"Anthropic SDK", "anthropic-sdk", nil, false},
		{"pi without shaping", "pi-plain", nil, false},
		{"Claude Code headers, no system", "interactive-main", setSystem(""), false},
		{"Claude Code headers, foreign system", "interactive-main", setSystem(`[{"type":"text","text":"You are a helpful assistant."}]`), false},
		{"identity line not at the start of a block", "interactive-main", setSystem(`"Note: You are Claude Code, Anthropic's official CLI for Claude."`), false},
		{"no x-app", "interactive-main", func(r *upstream.Request) { r.Header.Del("X-App") }, false},
		{"x-app of another app", "interactive-main", setHeader("X-App", "web"), false},
		{"count_tokens from another client", "count-tokens", setHeader("User-Agent", "Anthropic/JS 0.128.0"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newFixture("", "")
			r := loadRequest(t, tt.fixture)
			if tt.edit != nil {
				tt.edit(r)
			}
			err := c.Admit(r)
			if (err == nil) != tt.admit {
				t.Fatalf("Admit = %v, want admitted %v", err, tt.admit)
			}
			cli := strings.HasPrefix(r.Header.Get("User-Agent"), "claude-cli/")
			if drifted := slices.Contains(c.drift, "claude_gate_rejected_cli"); drifted != (!tt.admit && cli) {
				t.Errorf("drift %v, want a gate drift signal only for a rejected claude-cli/ agent", c.drift)
			}
		})
	}
}
