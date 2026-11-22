package claude

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/adeci/raidho/internal/upstream"
)

// identityPrefixes start the system block that marks a Claude Code request.
// The CLI's identity line may go on with ", running within the Claude Agent
// SDK."
var identityPrefixes = []string{
	"x-anthropic-billing-header:",
	"You are Claude Code, Anthropic's official CLI for Claude",
	"You are a Claude agent, built on Anthropic's Claude Agent SDK",
}

// Admit lets only Claude Code reach a claude account. anthropic-beta is not
// checked because Haiku helper calls carry no claude-code beta.
func (c *Claude) Admit(r *upstream.Request) error {
	err := admit(r)
	if err != nil && strings.HasPrefix(r.Header.Get("User-Agent"), "claude-cli/") {
		c.env.Drift("claude_gate_rejected_cli")
	}
	return err
}

func admit(r *upstream.Request) error {
	switch {
	case !strings.HasPrefix(r.Header.Get("User-Agent"), "claude-cli/"):
		return errors.New("claude accounts serve Claude Code only: User-Agent is not claude-cli/")
	case !strings.HasPrefix(r.Header.Get("X-App"), "cli"):
		return errors.New("claude accounts serve Claude Code only: x-app is not cli")
	case r.Route == upstream.RouteCountTokens:
		return nil
	case !hasIdentity(r.Body):
		return errors.New("claude accounts serve Claude Code only: system has no Claude Code billing block or identity line")
	}
	return nil
}

// hasIdentity accepts system as a string or a list of text blocks.
func hasIdentity(body []byte) bool {
	var req struct {
		System json.RawMessage `json:"system"`
	}
	if json.Unmarshal(body, &req) != nil {
		return false
	}
	var text string
	if json.Unmarshal(req.System, &text) == nil {
		return identified(text)
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(req.System, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		if identified(b.Text) {
			return true
		}
	}
	return false
}

func identified(text string) bool {
	for _, p := range identityPrefixes {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}
