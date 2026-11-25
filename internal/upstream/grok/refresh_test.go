package grok

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

var oldCreds = upstream.Credentials{
	AccessToken:  "at_old",
	RefreshToken: "rt_old",
	ExpiresAt:    testNow.Add(2 * time.Minute),
	AccountID:    "acct-1",
}

// tokenServer answers discovery and the token endpoint with status and body.
func tokenServer(t *testing.T, status int, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /.well-known/openid-configuration":
			discovery(w, r)
		case "POST /oauth2/token":
			checkForm(t, r, url.Values{
				"grant_type":    {"refresh_token"},
				"client_id":     {upstream.GrokOAuthClientID},
				"refresh_token": {"rt_old"},
			})
			w.WriteHeader(status)
			io.WriteString(w, body)
		default:
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRefresh(t *testing.T) {
	access := testJWT(t, map[string]any{"sub": "acct-1", "exp": 1795370400})
	tests := []struct {
		name string
		body string
		want upstream.Credentials
	}{
		{
			"rotated",
			fmt.Sprintf(`{"access_token":%q,"refresh_token":"rt_new","expires_in":21600,"token_type":"Bearer"}`, access),
			upstream.Credentials{AccessToken: access, RefreshToken: "rt_new", ExpiresAt: testNow.Add(6 * time.Hour), AccountID: "acct-1"},
		},
		{
			"not rotated, lifetime from the token",
			fmt.Sprintf(`{"access_token":%q}`, access),
			upstream.Credentials{AccessToken: access, RefreshToken: "rt_old", ExpiresAt: time.Unix(1795370400, 0), AccountID: "acct-1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := tokenServer(t, http.StatusOK, tt.body)
			got, err := newTest("", srv.URL).Refresh(context.Background(), oldCreds)
			if err != nil {
				t.Fatal(err)
			}
			if got.AccessToken != tt.want.AccessToken || got.RefreshToken != tt.want.RefreshToken ||
				got.AccountID != tt.want.AccountID || !got.ExpiresAt.Equal(tt.want.ExpiresAt) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Only invalid_grant is final. Other OAuth errors count as drift, and other
// failures leave the account alone.
func TestRefreshErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		final  bool
		drift  string
	}{
		{"invalid_grant", 400, `{"error":"invalid_grant","error_description":"The refresh token is invalid"}`, true, ""},
		{"invalid_grant as 401", 401, `{"error":"invalid_grant"}`, true, ""},
		{"invalid_client", 401, `{"error":"invalid_client","error_description":"Client authentication failed"}`, false, "grok_refresh_invalid_client"},
		{"unauthorized_client", 400, `{"error":"unauthorized_client"}`, false, "grok_refresh_unauthorized_client"},
		{"no API access", 403, `forbidden`, false, ""},
		{"rate limited", 429, `{"error":"slow_down"}`, false, ""},
		{"server error", 500, `{"error":"server_error"}`, false, ""},
		{"free text in the error field", 400, `{"error":"Bad Request"}`, false, ""},
		{"a proxy's page", 403, `<html><title>Attention Required! | Cloudflare</title></html>`, false, ""},
		{"no access token", 200, `{"refresh_token":"rt_new"}`, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := tokenServer(t, tt.status, tt.body)
			g := newTest("", srv.URL)
			_, err := g.Refresh(context.Background(), oldCreds)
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
			if !slices.Equal(g.drift, drift) {
				t.Errorf("drift %v, want %v", g.drift, drift)
			}
		})
	}
}

func TestRefreshUntrustedEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			t.Errorf("sent the refresh token to %s", r.URL.Path)
		}
		io.WriteString(w, `{"token_endpoint":"https://login.example.com/oauth2/token"}`)
	}))
	defer srv.Close()
	_, err := newTest("", srv.URL).Refresh(context.Background(), oldCreds)
	if _, final := errors.AsType[*upstream.OAuthError](err); err == nil || final || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("err %v, want a transient untrusted-endpoint error", err)
	}
}

func TestRefreshNetworkError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	_, err = newTest("", "http://"+addr).Refresh(context.Background(), oldCreds)
	if _, final := errors.AsType[*upstream.OAuthError](err); err == nil || final {
		t.Errorf("err %v, want a transient error", err)
	}
}

func TestRefreshCachesDiscovery(t *testing.T) {
	access := testJWT(t, map[string]any{"sub": "acct-1", "exp": 1795370400})
	discoveries := 0
	failToken := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			discoveries++
			discovery(w, r)
		case "/oauth2/token":
			if failToken {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt_new","expires_in":3600}`, access)
		}
	}))
	defer srv.Close()
	g := newTest("", srv.URL)
	if _, err := g.Refresh(context.Background(), oldCreds); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Refresh(context.Background(), oldCreds); err != nil {
		t.Fatal(err)
	}
	if discoveries != 1 {
		t.Fatalf("discoveries = %d after two refreshes, want 1", discoveries)
	}
	// A 5xx invalidates the cached endpoint so the next refresh re-discovers it.
	failToken = true
	if _, err := g.Refresh(context.Background(), oldCreds); err == nil {
		t.Fatal("expected 502 error")
	}
	failToken = false
	if _, err := g.Refresh(context.Background(), oldCreds); err != nil {
		t.Fatal(err)
	}
	if discoveries != 2 {
		t.Fatalf("discoveries = %d after invalidation, want 2", discoveries)
	}
}
