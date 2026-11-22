package grok

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// testNow is 1795348800 in Unix seconds, inside the periods of the billing
// fixtures.
var testNow = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

type testGrok struct {
	*Grok
	drift []string
}

func newTest(apiURL, authURL string) *testGrok {
	g := &testGrok{}
	g.Grok = New(upstream.Env{
		Client: &http.Client{},
		Now:    func() time.Time { return testNow },
		Log:    slog.New(slog.DiscardHandler),
		Drift:  func(signal string) { g.drift = append(g.drift, signal) },
	}, apiURL, authURL)
	return g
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

// checkForm runs in server handlers, so it reports errors without stopping
// the test.
func checkForm(t *testing.T, r *http.Request, want url.Values) {
	t.Helper()
	if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
		t.Errorf("%s: Content-Type %q", r.URL.Path, ct)
	}
	if a := r.Header.Get("Accept"); a != "application/json" {
		t.Errorf("%s: Accept %q", r.URL.Path, a)
	}
	if err := r.ParseForm(); err != nil {
		t.Errorf("%s: %v", r.URL.Path, err)
		return
	}
	if !reflect.DeepEqual(r.PostForm, want) {
		t.Errorf("%s: form %v, want %v", r.URL.Path, r.PostForm, want)
	}
}

// discovery names a token endpoint on the answering server.
func discovery(w http.ResponseWriter, r *http.Request) {
	io.WriteString(w, `{"issuer":"http://`+r.Host+`","token_endpoint":"http://`+r.Host+`/oauth2/token"}`)
}

func equalQuota(a, b *upstream.Quota) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Plan == b.Plan && a.ObservedAt.Equal(b.ObservedAt) && maps.Equal(a.Notes, b.Notes) &&
		slices.EqualFunc(a.Windows, b.Windows, func(x, y upstream.Window) bool {
			return x.Name == y.Name && x.Used == y.Used && x.Shared == y.Shared && x.ResetsAt.Equal(y.ResetsAt)
		})
}

func TestKind(t *testing.T) {
	g := newTest("", "")
	if g.apiURL != defaultAPIURL || g.authURL != defaultAuthURL || g.billingURL != defaultBillingURL {
		t.Errorf("default URLs %q %q %q", g.apiURL, g.authURL, g.billingURL)
	}
	g = newTest("http://api.test/", "http://auth.test/")
	if g.apiURL != "http://api.test" || g.authURL != "http://auth.test" || g.billingURL != "http://api.test" {
		t.Errorf("overrides %q %q %q", g.apiURL, g.authURL, g.billingURL)
	}
	if g.Name() != "grok" || g.Kind() != upstream.KindGrok || g.PriceProvider() != "xai" {
		t.Errorf("identity %q %q %q", g.Name(), g.Kind(), g.PriceProvider())
	}
	if f := g.Formats(); !slices.Equal(f, []upstream.Format{upstream.Responses}) {
		t.Errorf("formats %v", f)
	}
	if err := g.Admit(&upstream.Request{}); err != nil {
		t.Errorf("admit: %v", err)
	}
}
