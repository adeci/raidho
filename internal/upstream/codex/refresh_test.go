package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestRefresh(t *testing.T) {
	access := testJWT(t, map[string]any{"exp": 1795352400})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/oauth/token" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if ua := r.Header.Get("User-Agent"); ua != upstream.CodexUserAgent {
			t.Errorf("User-Agent %q", ua)
		}
		if o := r.Header.Get("Originator"); o != "" {
			t.Errorf("originator %q", o)
		}
		checkJSONBody(t, r, map[string]any{
			"client_id":     upstream.CodexOAuthClientID,
			"grant_type":    "refresh_token",
			"refresh_token": "rt_old",
		})
		fmt.Fprintf(w, `{"id_token":%q,"access_token":%q,"refresh_token":"rt_new"}`, testJWT(t, map[string]any{"email": "ada@example.com"}), access)
	}))
	defer srv.Close()

	got, err := newTest("", srv.URL).Refresh(context.Background(), oldCreds)
	if err != nil {
		t.Fatal(err)
	}
	want := upstream.Credentials{AccessToken: access, RefreshToken: "rt_new", ExpiresAt: time.Unix(1795352400, 0), AccountID: "acct-1"}
	if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken ||
		got.AccountID != want.AccountID || !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestRefreshKeepsUnrotatedToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"access_token":"at_new","expires_in":864000}`)
	}))
	defer srv.Close()
	got, err := newTest("", srv.URL).Refresh(context.Background(), oldCreds)
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "at_new" || got.RefreshToken != "rt_old" || !got.ExpiresAt.Equal(testNow.Add(240*time.Hour)) {
		t.Errorf("got %+v", got)
	}
}

func TestRefreshErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		code   string // set when the error is final
	}{
		{
			name:   "reused",
			status: 401,
			body:   `{"error":{"message":"Your refresh token has already been used to generate a new access token. Please try signing in again.","type":"invalid_request_error","param":null,"code":"refresh_token_reused"}}`,
			code:   "refresh_token_reused",
		},
		{name: "expired", status: 400, body: `{"error":{"code":"refresh_token_expired","message":"expired"}}`, code: "refresh_token_expired"},
		{name: "revoked", status: 400, body: `{"error":{"code":"REFRESH_TOKEN_INVALIDATED"}}`, code: "refresh_token_invalidated"},
		{name: "invalid grant", status: 400, body: `{"error":"invalid_grant","error_description":"Refresh token not found or invalid"}`, code: "invalid_grant"},
		{name: "invalid grant, nested code", status: 400, body: `{"error":"invalid_grant","code":"refresh_token_reused"}`, code: "invalid_grant"},
		{name: "top-level code", status: 400, body: `{"code":"refresh_token_reused"}`, code: "refresh_token_reused"},
		{name: "401 without body", status: 401, body: ``, code: "http_401"},
		{name: "401 unknown code is bounded", status: 401, body: `{"error":{"code":"req_9f8a7b_dynamic"}}`, code: "http_401"},
		{name: "empty access token", status: 200, body: `{"refresh_token":"rt_new"}`},
		{name: "rate limited", status: 429, body: `{"error":{"code":"rate_limit_exceeded"}}`},
		{name: "server error", status: 500, body: `{"error":{"message":"internal error"}}`},
		{name: "unavailable", status: 503, body: `upstream connect error or disconnect/reset before headers`},
		{name: "cloudflare", status: 403, body: `<html><title>Attention Required! | Cloudflare</title></html>`},
		{name: "other client error", status: 400, body: `{"error":"invalid_request"}`},
		{name: "invalid grant off 400", status: 403, body: `{"error":"invalid_grant"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			_, err := newTest("", srv.URL).Refresh(context.Background(), oldCreds)
			if err == nil {
				t.Fatal("no error")
			}
			var oe *upstream.OAuthError
			if final := errors.As(err, &oe); final != (tc.code != "") {
				t.Fatalf("err %v: final %v, want %v", err, final, tc.code != "")
			}
			if oe != nil && oe.Code != tc.code {
				t.Errorf("code %q, want %q", oe.Code, tc.code)
			}
		})
	}
}

func TestRefreshNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	_, err := newTest("", srv.URL).Refresh(context.Background(), oldCreds)
	var oe *upstream.OAuthError
	if err == nil || errors.As(err, &oe) {
		t.Fatalf("err %v, want a transient error", err)
	}
}
