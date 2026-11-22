package codex

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"github.com/adeci/raidho/internal/upstream"
)

// testdata/models.json is codex-rs's offline copy of this endpoint
// (models-manager/models.json at 44b9011) without the instruction text, plus
// gpt-7-preview, which needs a newer client than upstream.CodexClientVersion.
func TestModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/backend-api/codex/models" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if q := r.URL.RawQuery; q != "client_version="+upstream.CodexClientVersion {
			t.Errorf("query %q", q)
		}
		for name, want := range map[string]string{
			"Authorization":      "Bearer at_1",
			"ChatGPT-Account-Id": "acct-1",
			"User-Agent":         upstream.CodexUserAgent,
			"Originator":         "",
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("%s: %q, want %q", name, got, want)
			}
		}
		w.Write(fixture(t, "models.json"))
	}))
	defer srv.Close()

	got, err := newTest(srv.URL+"/backend-api", "").Models(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	// Every row here reasons and takes images; the picker hides four.
	yes := new(true)
	row := func(id, name string, window int64, hidden bool) upstream.Model {
		return upstream.Model{ID: id, DisplayName: name, ContextWindow: window, Hidden: hidden, Reasoning: yes, Images: yes}
	}
	want := []upstream.Model{
		row("gpt-6-astra", "GPT-6-Astra", 272000, false),
		row("gpt-5.6-sol", "GPT-5.6-Sol", 272000, false),
		row("gpt-5.6-terra", "GPT-5.6-Terra", 272000, false),
		row("gpt-5.6-luna", "GPT-5.6-Luna", 272000, false),
		row("gpt-daybreak-blue-latest", "Daybreak Blue", 272000, true),
		row("gpt-daybreak-red-latest", "Daybreak Red", 372000, true),
		row("gpt-5.5", "GPT-5.5", 272000, false),
		row("gpt-5.4", "GPT-5.4", 272000, true),
		row("codex-auto-review", "Codex Auto Review", 272000, true),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestModelsClientVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"models":[
			{"slug":"array-form","display_name":"Array","minimal_client_version":[0,99,0],"context_window":200000},
			{"slug":"same-release","display_name":"Same","minimal_client_version":"0.171.0","context_window":200000},
			{"slug":"prerelease","display_name":"Pre","minimal_client_version":"0.171.0-alpha.3","context_window":200000},
			{"slug":"next-patch","display_name":"Next","minimal_client_version":"0.171.1","context_window":200000},
			{"slug":"next-array","display_name":"Next","minimal_client_version":[0,172],"context_window":200000},
			{"slug":"no-version","minimal_client_version":null,"max_context_window":400000},
			{"slug":"","display_name":"No slug"}
		]}`)
	}))
	defer srv.Close()
	got, err := newTest(srv.URL, "").Models(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	want := []upstream.Model{
		{ID: "array-form", DisplayName: "Array", ContextWindow: 200000},
		{ID: "same-release", DisplayName: "Same", ContextWindow: 200000},
		{ID: "prerelease", DisplayName: "Pre", ContextWindow: 200000},
		{ID: "no-version", DisplayName: "no-version", ContextWindow: 400000},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestModelsFails(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusUnauthorized, `{"detail":"Could not parse your authentication token. Please try signing in again."}`},
		{http.StatusOK, `{"models":[{"slug":"x","minimal_client_version":{"major":1}}]}`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		if _, err := newTest(srv.URL, "").Models(context.Background(), account); err == nil {
			t.Errorf("%d %s: no error", tc.status, tc.body)
		}
		srv.Close()
	}
}
