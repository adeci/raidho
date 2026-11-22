package cli

import "testing"

func TestTokensRoundIntoTheNextUnit(t *testing.T) {
	for _, tt := range []struct {
		n    int64
		want string
	}{
		{950, "950"},
		{12_340, "12k"},
		{999_499, "999k"},
		{999_990, "1.0M"},
		{4_100_000, "4.1M"},
		{999_949_999, "999.9M"},
		{999_950_000, "1.00B"},
	} {
		if got := tokens(tt.n); got != tt.want {
			t.Errorf("tokens(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}
