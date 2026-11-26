package cli

import (
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type table struct {
	head []string
	num  []bool
	rows [][]string
}

func (t *table) text(names ...string) *table { return t.cols(false, names) }
func (t *table) nums(names ...string) *table { return t.cols(true, names) }

func (t *table) cols(num bool, names []string) *table {
	for _, n := range names {
		t.head = append(t.head, n)
		t.num = append(t.num, num)
	}
	return t
}

func (t *table) add(cells ...string) { t.rows = append(t.rows, cells) }

func (t *table) write(w io.Writer) {
	width := make([]int, len(t.head))
	for _, row := range append([][]string{t.head}, t.rows...) {
		for i, c := range row {
			width[i] = max(width[i], utf8.RuneCountInString(c))
		}
	}
	for _, row := range append([][]string{t.head}, t.rows...) {
		var b strings.Builder
		for i, c := range row {
			pad := strings.Repeat(" ", width[i]-utf8.RuneCountInString(c))
			if i > 0 {
				b.WriteString("  ")
			}
			if t.num[i] {
				b.WriteString(pad + c)
			} else {
				b.WriteString(c + pad)
			}
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}

// count adds thousands separators: 12,345.
func count(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

// tokens formats a token count as 950, 12.3k, 4.1M or 2.05B, rounding into
// the next unit rather than print 1000k or 1000.0M.
func tokens(n int64) string {
	f := float64(n)
	switch a := math.Abs(f); {
	case a >= 999.95e6:
		return strconv.FormatFloat(f/1e9, 'f', 2, 64) + "B"
	case a >= 999.5e3:
		return strconv.FormatFloat(f/1e6, 'f', 1, 64) + "M"
	case a >= 1e4:
		return strconv.FormatFloat(f/1e3, 'f', 0, 64) + "k"
	case a >= 1e3:
		return strconv.FormatFloat(f/1e3, 'f', 1, 64) + "k"
	}
	return strconv.FormatInt(n, 10)
}

func optTokens(n *int64) string {
	if n == nil {
		return "-"
	}
	return tokens(*n)
}

// usd formats micro-USD; nil is an unknown price.
func usd(micros *int64) string {
	if micros == nil {
		return "-"
	}
	return dollars(float64(*micros) / 1e6)
}

func dollars(v float64) string {
	switch a := math.Abs(v); {
	case v == 0:
		return "$0"
	case a < 0.01:
		return "$" + strconv.FormatFloat(v, 'f', 4, 64)
	case a < 1:
		return "$" + strconv.FormatFloat(v, 'f', 3, 64)
	case a < 1000:
		return "$" + strconv.FormatFloat(v, 'f', 2, 64)
	}
	return "$" + count(int64(math.Round(v)))
}

// perM formats USD per million tokens.
func perM(v *float64) string {
	if v == nil {
		return "-"
	}
	if *v == 0 {
		return "$0"
	}
	return "$" + strconv.FormatFloat(*v, 'f', -1, 64)
}

func pct(f float64) string { return strconv.Itoa(int(math.Round(f*100))) + "%" }

// span formats a duration as 45s, 12m 03s, 5h 07m or 3d 4h.
func span(d time.Duration) string {
	s := int64(max(0, d.Round(time.Second)/time.Second))
	switch m := s / 60; {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case m < 60:
		return fmt.Sprintf("%dm %02ds", m, s%60)
	case m < 48*60:
		return fmt.Sprintf("%dh %02dm", m/60, m%60)
	default:
		return fmt.Sprintf("%dd %dh", m/1440, m%1440/60)
	}
}

func millis(ms int64) string {
	switch {
	case ms < 1000:
		return strconv.FormatInt(ms, 10) + "ms"
	case ms < 60_000:
		return strconv.FormatFloat(float64(ms)/1000, 'f', 1, 64) + "s"
	}
	return span(time.Duration(ms) * time.Millisecond)
}

func ago(t, now time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return span(now.Sub(t)) + " ago"
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func humanBytes(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	u := 0
	for v >= 999.5 && u < len(units)-1 {
		v /= 1024
		u++
	}
	if u == 0 {
		return fmt.Sprintf("%d B", n)
	}
	if v >= 100 {
		return fmt.Sprintf("%.0f %s", v, units[u])
	}
	return fmt.Sprintf("%.1f %s", v, units[u])
}
