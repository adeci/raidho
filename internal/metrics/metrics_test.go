package metrics

import (
	"bytes"
	"strings"
	"sync"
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
	if !strings.Contains(out, "raidho_capture_dropped_total 0") {
		t.Errorf("ForgetUpstream dropped raidho_capture_dropped_total:\n%s", out)
	}
}

func TestCaptureDropped(t *testing.T) {
	r := New()
	var buf bytes.Buffer
	if err := r.Write(&buf, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "raidho_capture_dropped_total 0\n") {
		t.Fatalf("missing initial capture dropped counter:\n%s", buf.String())
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				r.CaptureDropped()
			}
		})
	}
	wg.Wait()

	buf.Reset()
	if err := r.Write(&buf, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "raidho_capture_dropped_total 800\n") {
		t.Fatalf("capture dropped counter mismatch:\n%s", buf.String())
	}
}

func TestScrubMetrics(t *testing.T) {
	r := New()
	r.ScrubRequest("clean")
	r.ScrubRequest("redact")
	r.ScrubRequest("block")
	r.ScrubRequest("error")
	r.ScrubRedactions("redact", 3)
	r.ScrubRedactions("block", 2)
	r.ScrubRedactions("redact", 0)

	var buf bytes.Buffer
	if err := r.Write(&buf, nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		`raidho_scrub_requests_total{action="clean"} 1`,
		`raidho_scrub_requests_total{action="redact"} 1`,
		`raidho_scrub_requests_total{action="block"} 1`,
		`raidho_scrub_requests_total{action="error"} 1`,
		`raidho_scrub_redactions_total{action="redact"} 3`,
		`raidho_scrub_redactions_total{action="block"} 2`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, `rule=`) {
		t.Fatalf("public metrics must not include rule label:\n%s", out)
	}
}
