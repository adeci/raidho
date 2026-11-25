package codex

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// testNow is 1795348800 in Unix seconds.
var testNow = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

func newTest(apiURL, authURL string) *Codex {
	return New(upstream.Env{
		Client: &http.Client{},
		Now:    func() time.Time { return testNow },
		Log:    slog.New(slog.DiscardHandler),
		Drift:  func(string) {},
	}, apiURL, authURL)
}

func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(payload) + ".c2lnbmF0dXJl"
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// checkJSONBody runs in server handlers, so it reports errors without
// stopping the test.
func checkJSONBody(t *testing.T, r *http.Request, want map[string]any) {
	t.Helper()
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("%s: Content-Type %q", r.URL.Path, ct)
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("%s: %v", r.URL.Path, err)
		return
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Errorf("%s: body %s: %v", r.URL.Path, b, err)
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: body %v, want %v", r.URL.Path, got, want)
	}
}

func equalQuota(a, b *upstream.Quota) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Plan == b.Plan && a.ObservedAt.Equal(b.ObservedAt) &&
		slices.EqualFunc(a.Windows, b.Windows, func(x, y upstream.Window) bool {
			return x.Name == y.Name && x.Used == y.Used && x.Shared == y.Shared && x.Status == y.Status && x.ResetsAt.Equal(y.ResetsAt)
		})
}

func TestKind(t *testing.T) {
	c := newTest("", "")
	if c.apiURL != defaultAPIURL || c.authURL != defaultAuthURL {
		t.Errorf("default URLs %q %q", c.apiURL, c.authURL)
	}
	if c.Name() != "codex" || c.Kind() != upstream.KindCodex || c.PriceProvider() != "openai" {
		t.Errorf("identity %q %q %q", c.Name(), c.Kind(), c.PriceProvider())
	}
	if f := c.Formats(); !slices.Equal(f, []upstream.Format{upstream.Responses}) {
		t.Errorf("formats %v", f)
	}
	if err := c.Admit(&upstream.Request{}); err != nil {
		t.Errorf("admit: %v", err)
	}
}
