package keys

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// AllowAll is the rule that allows every model.
// DenyAll is the rule that denies every model.
const (
	AllowAll = "*"
	DenyAll  = "!*"
)

var (
	validUpstreamRule = regexp.MustCompile(`^[a-z0-9*][a-z0-9*._-]*$`)
	validModelRule    = regexp.MustCompile(`^[^\s,]+$`)
)

// ParseAllow normalizes the rules naming the models a key may use. A rule is
// UPSTREAM or UPSTREAM/MODEL (with MODEL the id the upstream lists and * as a
// wildcard), optionally prefixed with ! to deny matching models. Rules are
// evaluated in order (last match wins). * alone, or no rule at all, allows
// every model; !* denies every model. A list starting with a specific ! deny
// rule implicitly begins with *.
func ParseAllow(rules []string) ([]string, error) {
	var parsed []string
	hasDeny := false
	for _, r := range rules {
		r = strings.ToLower(strings.TrimSpace(r))
		if r == "" {
			continue
		}
		deny := strings.HasPrefix(r, "!")
		body := r
		if deny {
			body = r[1:]
			hasDeny = true
		}
		up, model, ok := strings.Cut(body, "/")
		if !ok {
			model = "*"
		}
		if !validUpstreamRule.MatchString(up) || !validModelRule.MatchString(model) {
			return nil, fmt.Errorf("allow rule %q: want [!]UPSTREAM or [!]UPSTREAM/MODEL, with * as a wildcard", r)
		}
		norm := up + "/" + model
		if norm == "*/*" {
			norm = AllowAll
		}
		if deny {
			norm = "!" + norm
		}
		parsed = append(parsed, norm)
	}
	if len(parsed) == 0 {
		return []string{AllowAll}, nil
	}
	if !hasDeny {
		var out []string
		for _, r := range parsed {
			if r == AllowAll {
				return []string{AllowAll}, nil
			}
			if !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
		return out, nil
	}
	// A catch-all (* or !*) overrides every rule before it.
	var out []string
	for _, r := range parsed {
		if r == AllowAll || r == DenyAll {
			out = append(out[:0], r)
			continue
		}
		if redundantSamePolarity(out, r) {
			continue
		}
		out = append(out, r)
	}
	if len(out) > 1 && out[0] == DenyAll {
		out = out[1:]
	}
	if len(out) > 0 && strings.HasPrefix(out[0], "!") && out[0] != DenyAll {
		out = append([]string{AllowAll}, out...)
	}
	return out, nil
}

func redundantSamePolarity(out []string, r string) bool {
	deny := strings.HasPrefix(r, "!")
	for i := len(out) - 1; i >= 0; i-- {
		if strings.HasPrefix(out[i], "!") != deny {
			return false
		}
		if out[i] == r {
			return true
		}
	}
	return false
}

// Allows reports whether the key may use model, an id as upstream lists it.
func (k Key) Allows(upstream, model string) bool {
	upstream = strings.ToLower(upstream)
	model = strings.ToLower(model)
	allowed := false
	for _, r := range k.Allow {
		deny := strings.HasPrefix(r, "!")
		body := r
		if deny {
			body = r[1:]
		}
		if body == AllowAll {
			allowed = !deny
			continue
		}
		up, m, ok := strings.Cut(body, "/")
		if !ok {
			m = "*"
		}
		if wildcard(up, upstream) && wildcard(m, model) {
			allowed = !deny
		}
	}
	return allowed
}

// wildcard reports whether s matches pattern, in which * matches any run of
// characters.
func wildcard(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}
