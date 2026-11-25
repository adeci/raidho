package claude

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/adeci/raidho/internal/upstream"
)

var pooled = &upstream.Account{ID: 7, Credentials: upstream.Credentials{AccessToken: "sk-ant-oat01-pooled"}}

func TestPrepareRecordedTurn(t *testing.T) {
	var got *http.Request
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		gotBody, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()
	c := newFixture(srv.URL, "")
	r := loadRequest(t, "interactive-main")
	sent := r.Header.Clone()
	req, err := c.Prepare(context.Background(), r, pooled)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if got.Method != http.MethodPost || got.URL.Path != "/v1/messages" || got.URL.RawQuery != "beta=true" {
		t.Errorf("request line %s %s", got.Method, got.URL)
	}
	if !bytes.Equal(gotBody, r.Body) {
		t.Error("body changed on the way")
	}
	if a := got.Header.Get("Authorization"); a != "Bearer sk-ant-oat01-pooled" {
		t.Errorf("Authorization %q", a)
	}
	if b, want := got.Header.Get("Anthropic-Beta"), sent.Get("Anthropic-Beta")+",oauth-2025-04-20"; b != want {
		t.Errorf("anthropic-beta\n got %s\nwant %s", b, want)
	}
	for k := range sent {
		if k != "Anthropic-Beta" && !slices.Equal(got.Header[k], sent[k]) {
			t.Errorf("%s: got %q, client sent %q", k, got.Header[k], sent[k])
		}
	}
	if !equalHeaders(r.Header, sent) {
		t.Error("Prepare modified the router's request headers")
	}
}

func equalHeaders(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

func TestPrepareBetaAndVersion(t *testing.T) {
	tests := []struct {
		name        string
		beta        []string
		version     string
		wantBeta    []string
		wantVersion string
	}{
		{"neither sent", nil, "", []string{"oauth-2025-04-20"}, "2023-06-01"},
		{"OAuth beta already listed, as Claude Code logged in itself sends it", []string{"claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14"}, "2023-06-01", []string{"claude-code-20250219,oauth-2025-04-20,interleaved-thinking-2025-05-14"}, "2023-06-01"},
		{"listed with spaces", []string{"claude-code-20250219, oauth-2025-04-20"}, "2023-06-01", []string{"claude-code-20250219, oauth-2025-04-20"}, "2023-06-01"},
		{"appended to the last of several lines", []string{"claude-code-20250219", "effort-2025-11-24"}, "2023-06-01", []string{"claude-code-20250219", "effort-2025-11-24,oauth-2025-04-20"}, "2023-06-01"},
		{"a similar beta is not the OAuth beta", []string{"oauth-2025-04-20x"}, "", []string{"oauth-2025-04-20x,oauth-2025-04-20"}, "2023-06-01"},
		{"empty beta header avoids leading comma", []string{""}, "", []string{"oauth-2025-04-20"}, "2023-06-01"},
		{"whitespace beta header avoids leading comma", []string{"  "}, "", []string{"oauth-2025-04-20"}, "2023-06-01"},
		{"client's version kept", []string{"oauth-2025-04-20"}, "2026-10-21", []string{"oauth-2025-04-20"}, "2026-10-21"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &upstream.Request{Route: upstream.RouteMessages, Path: "/v1/messages", Header: http.Header{}, Body: []byte(`{}`)}
			for _, b := range tt.beta {
				r.Header.Add("Anthropic-Beta", b)
			}
			if tt.version != "" {
				r.Header.Set("Anthropic-Version", tt.version)
			}
			req, err := newFixture("", "").Prepare(context.Background(), r, pooled)
			if err != nil {
				t.Fatal(err)
			}
			if req.URL.String() != "https://api.anthropic.com/v1/messages" {
				t.Errorf("URL %s", req.URL)
			}
			if b := req.Header["Anthropic-Beta"]; !slices.Equal(b, tt.wantBeta) {
				t.Errorf("anthropic-beta %q, want %q", b, tt.wantBeta)
			}
			if v := req.Header.Get("Anthropic-Version"); v != tt.wantVersion {
				t.Errorf("anthropic-version %q, want %q", v, tt.wantVersion)
			}
			if !slices.Equal(r.Header["Anthropic-Beta"], tt.beta) {
				t.Errorf("router's header changed to %q", r.Header["Anthropic-Beta"])
			}
		})
	}
}
