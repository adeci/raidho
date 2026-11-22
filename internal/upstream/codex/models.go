package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/adeci/raidho/internal/upstream"
)

// Models asks as codex-rs/codex-api/src/endpoint/models.rs does. Models the
// catalog keeps out of the Codex CLI's picker are marked hidden, not dropped:
// the CLI calls some itself, e.g. codex-auto-review. The list has no output
// limit.
func (c *Codex) Models(ctx context.Context, acct *upstream.Account) ([]upstream.Model, error) {
	body, err := c.get(ctx, acct, c.apiURL+"/codex/models?client_version="+upstream.CodexClientVersion)
	if err != nil {
		return nil, fmt.Errorf("codex models: %w", err)
	}
	var r struct {
		Models []struct {
			Slug                 string             `json:"slug"`
			DisplayName          string             `json:"display_name"`
			ContextWindow        int64              `json:"context_window"`
			MaxContextWindow     int64              `json:"max_context_window"`
			MinimalClientVersion version            `json:"minimal_client_version"`
			Visibility           string             `json:"visibility"`
			InputModalities      *[]string          `json:"input_modalities"`
			ReasoningLevels      *[]json.RawMessage `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("codex models: %w", err)
	}
	ours := parseVersion(upstream.CodexClientVersion)
	var models []upstream.Model
	for _, m := range r.Models {
		if m.Slug == "" || slices.Compare(m.MinimalClientVersion, ours) > 0 {
			continue
		}
		model := upstream.Model{
			ID:            m.Slug,
			DisplayName:   cmp.Or(m.DisplayName, m.Slug),
			ContextWindow: cmp.Or(m.ContextWindow, m.MaxContextWindow),
			Hidden:        m.Visibility != "" && m.Visibility != "list",
		}
		if m.ReasoningLevels != nil {
			model.Reasoning = new(len(*m.ReasoningLevels) > 0)
		}
		if m.InputModalities != nil {
			model.Images = new(slices.Contains(*m.InputModalities, "image"))
		}
		models = append(models, model)
	}
	return models, nil
}

// minimal_client_version arrives as "0.153.0" or as [0, 153, 0].
type version []int

func (v *version) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*v = parseVersion(s)
		return nil
	}
	var parts []int
	if err := json.Unmarshal(b, &parts); err != nil {
		return fmt.Errorf("minimal_client_version: %w", err)
	}
	*v = parts
	return nil
}

// parseVersion stops at the first non-numeric part: "0.171.0-alpha.2" is
// 0.171.
func parseVersion(s string) version {
	var v version
	for part := range strings.SplitSeq(s, ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			break
		}
		v = append(v, n)
	}
	return v
}
