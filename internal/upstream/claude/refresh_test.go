package claude

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

var held = upstream.Credentials{AccessToken: "sk-ant-oat01-old", RefreshToken: "sk-ant-ort01-old", ExpiresAt: t0.Add(time.Minute), AccountID: "acct-uuid"}

// tokenServer records the request bodies.
func tokenServer(t *testing.T, status int, body string) (*httptest.Server, *[]string) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/oauth/token" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("User-Agent") != "axios/1.15.2" {
			t.Errorf("token request %s %s %v", r.Method, r.URL, r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		got = append(got, string(b))
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestRefresh(t *testing.T) {
	tests := []struct {
		name string
		body string
		want upstream.Credentials
	}{
		{
			"rotated",
			`{"token_type":"Bearer","access_token":"sk-ant-oat01-next","refresh_token":"sk-ant-ort01-next","expires_in":28800,"scope":"user:inference user:profile","account":{"uuid":"acct-uuid","email_address":"ada@example.com"}}`,
			upstream.Credentials{AccessToken: "sk-ant-oat01-next", RefreshToken: "sk-ant-ort01-next", ExpiresAt: t0.Add(8 * time.Hour), AccountID: "acct-uuid"},
		},
		{
			"not rotated, no lifetime",
			`{"access_token":"sk-ant-oat01-next"}`,
			upstream.Credentials{AccessToken: "sk-ant-oat01-next", RefreshToken: "sk-ant-ort01-old", ExpiresAt: t0.Add(time.Hour), AccountID: "acct-uuid"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := tokenServer(t, http.StatusOK, tt.body)
			creds, err := newFixture("", srv.URL).Refresh(context.Background(), held)
			if err != nil {
				t.Fatal(err)
			}
			if creds != tt.want {
				t.Errorf("credentials\n got %+v\nwant %+v", creds, tt.want)
			}
			// Claude Code 2.1.325's recorded refresh body, minus its scope.
			want := `{"grant_type":"refresh_token","refresh_token":"sk-ant-ort01-old","client_id":"9d1c250a-e61b-44d9-88ed-5944d1962f5e"}`
			if len(*got) != 1 || (*got)[0] != want {
				t.Errorf("refresh body %q, want %q", *got, want)
			}
		})
	}
}

// Only invalid_grant is final. Other OAuth errors count as drift, and other
// failures leave the account alone.
func TestRefreshFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		final  bool
		drift  string
	}{
		{"invalid_grant", 400, `{"error":"invalid_grant","error_description":"Refresh token not found or invalid"}`, true, ""},
		{"invalid_grant nested in the API envelope", 401, `{"type":"error","error":{"type":"invalid_grant","message":"Refresh token not found or invalid"}}`, true, ""},
		{"account on hold", 403, `{"error":"access_denied","error_description":"account_on_hold"}`, false, "claude_refresh_access_denied"},
		{"invalid_scope", 400, `{"error":"invalid_scope","error_description":"The requested scope is invalid"}`, false, "claude_refresh_invalid_scope"},
		{"invalid_client", 401, `{"error":"invalid_client"}`, false, "claude_refresh_invalid_client"},
		{"invalid_request", 400, `{"error":"invalid_request","error_description":"Missing parameter"}`, false, "claude_refresh_invalid_request"},
		{"a code nobody knows yet", 400, `{"error":"refresh_token_reused"}`, false, "claude_refresh_refresh_token_reused"},
		{"an API error in the envelope", 403, `{"type":"error","error":{"type":"permission_error","message":"Request not allowed"}}`, false, "claude_refresh_permission_error"},
		{"token endpoint rate limit", 429, `{"type":"error","error":{"type":"rate_limit_error","message":"Rate limited. Please try again later."}}`, false, ""},
		{"server error", 500, `{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`, false, ""},
		{"overloaded", 529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, false, ""},
		{"a proxy's page", 403, `<html><body>Access denied</body></html>`, false, ""},
		{"free text in the error field", 400, `{"error":"Bad Request"}`, false, ""},
		{"no access token", 200, `{"refresh_token":"sk-ant-ort01-next"}`, false, ""},
		{"not JSON", 200, `ok`, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := tokenServer(t, tt.status, tt.body)
			c := newFixture("", srv.URL)
			_, err := c.Refresh(context.Background(), held)
			if err == nil {
				t.Fatal("refresh succeeded")
			}
			oe, final := errors.AsType[*upstream.OAuthError](err)
			if final != tt.final || final && oe.Code != "invalid_grant" {
				t.Errorf("err %v: final %v, want %v", err, final, tt.final)
			}
			var drift []string
			if tt.drift != "" {
				drift = []string{tt.drift}
			}
			if !slices.Equal(c.drift, drift) {
				t.Errorf("drift %v, want %v", c.drift, drift)
			}
		})
	}
}

func TestRefreshNetworkError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	_, err = newFixture("", "http://"+addr).Refresh(context.Background(), held)
	if _, ok := errors.AsType[*upstream.OAuthError](err); err == nil || ok {
		t.Errorf("err %v, want a transient error", err)
	}
}
