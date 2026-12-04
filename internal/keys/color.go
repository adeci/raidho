package keys

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	validHex6 = regexp.MustCompile(`^#[0-9a-f]{6}$`)
	validHex3 = regexp.MustCompile(`^#[0-9a-f]{3}$`)
)

// ParseColor normalizes a key's optional dashboard color. Empty or "auto"
// clears the override so the dashboard assigns a color automatically.
func ParseColor(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "auto" {
		return "", nil
	}
	if validHex6.MatchString(s) {
		return s, nil
	}
	if validHex3.MatchString(s) {
		return fmt.Sprintf("#%c%c%c%c%c%c", s[1], s[1], s[2], s[2], s[3], s[3]), nil
	}
	return "", fmt.Errorf("color %q: want #RRGGBB or empty (auto)", raw)
}
