package metrics

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	Attempts        = "raidho_attempts_total"
	Tokens          = "raidho_tokens_total"
	CostMicros      = "raidho_cost_micros_total"
	Drift           = "raidho_drift_total"
	RefreshFailures = "raidho_refresh_failures_total"
	CaptureDropped  = "raidho_capture_dropped_total"
	ScrubRequests   = "raidho_scrub_requests_total"
	ScrubRedactions = "raidho_scrub_redactions_total"
	ClientFallbacks = "raidho_client_fallbacks_total"
)

var help = map[string]string{
	Attempts:        "Upstream attempts and local router responses, by upstream and outcome.",
	Tokens:          "Tokens by upstream and class (input, cache_read, cache_write, cache_write_long, output).",
	CostMicros:      "API-equivalent cost in micro-USD, by upstream.",
	Drift:           "Observations that suggest an upstream protocol changed, by signal.",
	RefreshFailures: "Failed OAuth refreshes, by upstream and error.",
	CaptureDropped:  "Captured attempts dropped because the capture queue was full or closed.",
	ScrubRequests:   "Requests inspected by the secret scrubber, by action (clean, redact, block, error).",
	ScrubRedactions: "Secrets detected by the secret scrubber, by action (redact, block).",
	ClientFallbacks: "Expected local refusals that trigger a built-in client fallback, by kind.",
}

// Known drift signals pre-registered at 0 so Prometheus increase() alerts fire
// on the first incident instead of dropping the initial 0→1 series creation.
var knownDriftSignals = []string{
	"auth_rejected_after_refresh",
	"catalog_fetch_failed",
	"claude_429_without_unified",
	"claude_gate_rejected_cli",
	"claude_org_disabled",
	"claude_third_party_400",
	"price_fetch_failed",
	"stream_without_usage",
}

type Registry struct {
	mu             sync.Mutex
	counters       map[string]map[string]float64 // name → rendered labels → value
	captureDropped atomic.Uint64
}

func New() *Registry {
	r := &Registry{counters: map[string]map[string]float64{}}
	drift := map[string]float64{}
	for _, sig := range knownDriftSignals {
		drift[render([]string{"signal", sig})] = 0
	}
	r.counters[Drift] = drift
	return r
}

// labels are key, value pairs.
func (r *Registry) Add(name string, v float64, labels ...string) {
	set := render(labels)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counters[name] == nil {
		r.counters[name] = map[string]float64{}
	}
	r.counters[name][set] += v
}

func (r *Registry) Inc(name string, labels ...string) { r.Add(name, 1, labels...) }

func (r *Registry) Drift(signal string) { r.Inc(Drift, "signal", signal) }

func (r *Registry) CaptureDropped() { r.captureDropped.Add(1) }

func (r *Registry) ScrubRequest(action string) { r.Inc(ScrubRequests, "action", action) }

func (r *Registry) ScrubRedactions(action string, n int) {
	if n > 0 {
		r.Add(ScrubRedactions, float64(n), "action", action)
	}
}

// ForgetUpstream removes counter series labelled with the given upstream so
// deleted static upstreams do not retain stale series until restart.
func (r *Registry) ForgetUpstream(upstream string) {
	want := fmt.Sprintf(`upstream="%s"`, escaper.Replace(upstream))
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, values := range r.counters {
		for set := range values {
			if hasLabel(set, want) {
				delete(values, set)
			}
		}
		if len(values) == 0 {
			delete(r.counters, name)
		}
	}
}

func hasLabel(set, pair string) bool {
	if len(set) < 2 || set[0] != '{' || set[len(set)-1] != '}' {
		return false
	}
	for i := 1; i < len(set)-1; {
		if strings.HasPrefix(set[i:], pair) {
			end := i + len(pair)
			if end == len(set)-1 || set[end] == ',' {
				return true
			}
		}
		inQuote := false
		for i < len(set)-1 {
			c := set[i]
			i++
			if inQuote {
				if c == '\\' && i < len(set)-1 {
					i++
				} else if c == '"' {
					inQuote = false
				}
			} else if c == '"' {
				inQuote = true
			} else if c == ',' {
				break
			}
		}
	}
	return false
}

// Gauge is a value computed at scrape time.
type Gauge struct {
	Name   string
	Help   string
	Labels []string
	Value  float64
}

// Write uses the Prometheus text exposition format.
func (r *Registry) Write(w io.Writer, gauges []Gauge) error {
	var b strings.Builder
	byName := map[string][]Gauge{}
	for _, g := range gauges {
		byName[g.Name] = append(byName[g.Name], g)
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", name, byName[name][0].Help, name)
		for _, g := range byName[name] {
			fmt.Fprintf(&b, "%s%s %g\n", name, render(g.Labels), g.Value)
		}
	}
	r.mu.Lock()
	names := slices.Collect(maps.Keys(r.counters))
	if _, ok := r.counters[CaptureDropped]; !ok {
		names = append(names, CaptureDropped)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n", name, help[name], name)
		if name == CaptureDropped {
			fmt.Fprintf(&b, "%s %d\n", name, r.captureDropped.Load())
			continue
		}
		values := r.counters[name]
		for _, set := range slices.Sorted(maps.Keys(values)) {
			fmt.Fprintf(&b, "%s%s %g\n", name, set, values[set])
		}
	}
	r.mu.Unlock()
	_, err := io.WriteString(w, b.String())
	return err
}

var escaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func render(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i+1 < len(labels); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `%s="%s"`, labels[i], escaper.Replace(labels[i+1]))
	}
	b.WriteByte('}')
	return b.String()
}
