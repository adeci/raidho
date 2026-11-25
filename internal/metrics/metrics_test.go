package metrics

import (
	"bytes"
	"strings"
	"testing"
)

func TestKnownDriftSignalsPreregistered(t *testing.T) {
	r := New()
	var buf bytes.Buffer
	if err := r.Write(&buf, nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, sig := range knownDriftSignals {
		want := `raidho_drift_total{signal="` + sig + `"} 0`
		if !strings.Contains(out, want) {
			t.Errorf("missing pre-registered drift counter %q:\n%s", want, out)
		}
	}

	r.Drift("price_fetch_failed")
	buf.Reset()
	if err := r.Write(&buf, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `raidho_drift_total{signal="price_fetch_failed"} 1`) {
		t.Errorf("drift counter did not increment:\n%s", buf.String())
	}
}

func TestForgetUpstream(t *testing.T) {
	r := New()
	r.Inc(Attempts, "upstream", "local", "outcome", "completed")
	r.Add(Tokens, 100, "upstream", "local", "class", "input")
	r.Add(CostMicros, 50, "upstream", "local")
	r.Inc(Attempts, "upstream", "local2", "outcome", "completed")

	r.ForgetUpstream("local")

	var buf bytes.Buffer
	if err := r.Write(&buf, nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, `upstream="local"`) {
		t.Errorf("forgotten upstream still present:\n%s", out)
	}
	if !strings.Contains(out, `raidho_attempts_total{upstream="local2",outcome="completed"} 1`) {
		t.Errorf("other upstream was removed:\n%s", out)
	}
	if strings.Contains(out, Tokens) || strings.Contains(out, CostMicros) {
		t.Errorf("empty metric families were not pruned:\n%s", out)
	}
}
