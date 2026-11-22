package metrics

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
)

const (
	Attempts        = "raidho_attempts_total"
	Tokens          = "raidho_tokens_total"
	CostMicros      = "raidho_cost_micros_total"
	Drift           = "raidho_drift_total"
	RefreshFailures = "raidho_refresh_failures_total"
)

var help = map[string]string{
	Attempts:        "Upstream attempts and router rejections, by upstream and outcome.",
	Tokens:          "Tokens by upstream and class (input, cache_read, cache_write, cache_write_long, output).",
	CostMicros:      "API-equivalent cost in micro-USD, by upstream.",
	Drift:           "Observations that suggest an upstream protocol changed, by signal.",
	RefreshFailures: "Failed OAuth refreshes, by upstream and error.",
}

type Registry struct {
	mu       sync.Mutex
	counters map[string]map[string]float64 // name → rendered labels → value
}

func New() *Registry {
	return &Registry{counters: map[string]map[string]float64{}}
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
	for _, name := range slices.Sorted(maps.Keys(r.counters)) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n", name, help[name], name)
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
