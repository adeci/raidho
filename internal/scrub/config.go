package scrub

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
)

type Config struct {
	DisableRules       []string     `json:"disable_rules,omitempty"`
	EnableRules        []string     `json:"enable_rules,omitempty"`
	CustomRules        []CustomRule `json:"custom_rules,omitempty"`
	AllowlistHashes    []string     `json:"allowlist_hashes,omitempty"`
	AllowlistStopwords []string     `json:"allowlist_stopwords,omitempty"`
}

type CustomRule struct {
	ID          string   `json:"id"`
	Pattern     string   `json:"pattern"`
	Keywords    []string `json:"keywords"`
	SecretGroup int      `json:"secret_group,omitempty"`
	MinEntropy  float64  `json:"min_entropy,omitempty"`
	Description string   `json:"description,omitempty"`
}

var validRuleID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read scrub config %s: %w", path, err)
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse scrub config %s: %w", path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Config{}, fmt.Errorf("parse scrub config %s: unexpected trailing data", path)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid scrub config %s: %w", path, err)
	}
	return cfg, nil
}

func (c Config) Validate() error {
	known := make(map[string]struct{}, len(builtInRules)+len(c.CustomRules))
	for _, r := range builtInRules {
		known[r.id] = struct{}{}
	}
	customSeen := make(map[string]struct{}, len(c.CustomRules))
	for i, r := range c.CustomRules {
		if r.ID == "" {
			return fmt.Errorf("custom_rules[%d]: empty id", i)
		}
		if !validRuleID.MatchString(r.ID) {
			return fmt.Errorf("custom_rules[%d]: invalid id %q", i, r.ID)
		}
		if _, dup := customSeen[r.ID]; dup {
			return fmt.Errorf("custom_rules[%d]: duplicate id %q", i, r.ID)
		}
		if _, dup := known[r.ID]; dup {
			return fmt.Errorf("custom_rules[%d]: id %q conflicts with built-in rule", i, r.ID)
		}
		customSeen[r.ID] = struct{}{}
		known[r.ID] = struct{}{}

		if r.Pattern == "" {
			return fmt.Errorf("custom_rules[%d] (%s): empty pattern", i, r.ID)
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			return fmt.Errorf("custom_rules[%d] (%s): compile pattern: %w", i, r.ID, err)
		}
		if r.SecretGroup < 0 || r.SecretGroup > re.NumSubexp() {
			return fmt.Errorf("custom_rules[%d] (%s): secret_group %d out of range [0,%d]", i, r.ID, r.SecretGroup, re.NumSubexp())
		}
		if len(r.Keywords) == 0 {
			return fmt.Errorf("custom_rules[%d] (%s): keywords must not be empty", i, r.ID)
		}
		for j, kw := range r.Keywords {
			if len(kw) < 2 {
				return fmt.Errorf("custom_rules[%d] (%s): keywords[%d] %q must be at least 2 bytes", i, r.ID, j, kw)
			}
		}
		if r.MinEntropy < 0 || r.MinEntropy > 8 {
			return fmt.Errorf("custom_rules[%d] (%s): min_entropy %v out of range [0,8]", i, r.ID, r.MinEntropy)
		}
	}

	for _, id := range c.DisableRules {
		if _, ok := known[id]; !ok {
			return fmt.Errorf("disable_rules: unknown rule %q", id)
		}
	}
	for _, id := range c.EnableRules {
		if _, ok := known[id]; !ok {
			return fmt.Errorf("enable_rules: unknown rule %q", id)
		}
	}

	for i, h := range c.AllowlistHashes {
		if len(h) != 64 {
			return fmt.Errorf("allowlist_hashes[%d]: expected 64 hex chars, got %d", i, len(h))
		}
		if _, err := hex.DecodeString(h); err != nil {
			return fmt.Errorf("allowlist_hashes[%d]: invalid hex: %w", i, err)
		}
	}
	for i, sw := range c.AllowlistStopwords {
		if sw == "" {
			return errors.New("allowlist_stopwords: empty stopword")
		}
		_ = i
	}
	return nil
}
