package keys

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// AllowAll is the rule that allows every model.
const AllowAll = "*"

var (
	validUpstreamRule = regexp.MustCompile(`^[a-z0-9*][a-z0-9*._-]*$`)
	validModelRule    = regexp.MustCompile(`^[^\s,]+$`)
)

// ParseAllow normalizes the rules naming the models a key may use. A rule is
// UPSTREAM/MODEL, with MODEL the id the upstream lists, and * matches any run
// of characters in either part. A bare UPSTREAM allows all of its models; *
// alone, or no rule at all, allows every model.
func ParseAllow(rules []string) ([]string, error) {
	var out []string
	all := false
	for _, r := range rules {
		r = strings.ToLower(strings.TrimSpace(r))
		if r == "" {
			continue
		}
		up, model, ok := strings.Cut(r, "/")
		if !ok {
			model = "*"
		}
		if !validUpstreamRule.MatchString(up) || !validModelRule.MatchString(model) {
			return nil, fmt.Errorf("allow rule %q: want UPSTREAM or UPSTREAM/MODEL, with * as a wildcard", r)
		}
		r = up + "/" + model
		all = all || r == "*/*"
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	if all || len(out) == 0 {
		return []string{AllowAll}, nil
	}
	return out, nil
}

// Allows reports whether the key may use model, an id as upstream lists it.
func (k Key) Allows(upstream, model string) bool {
	upstream = strings.ToLower(upstream)
	model = strings.ToLower(model)
	for _, r := range k.Allow {
		if r == AllowAll {
			return true
		}
		up, m, _ := strings.Cut(r, "/")
		if wildcard(up, upstream) && wildcard(m, model) {
			return true
		}
	}
	return false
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
