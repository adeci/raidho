package grok

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

func TestLogin(t *testing.T) {
	access := testJWT(t, map[string]any{"sub": "user-sub", "exp": 1795370400})
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /.well-known/openid-configuration":
			discovery(w, r)
		case "POST /oauth2/device/code":
			checkForm(t, r, url.Values{"client_id": {upstream.GrokOAuthClientID}, "scope": {upstream.GrokOAuthScopes}})
			io.WriteString(w, `{"device_code":"dc-7f3a","user_code":"KQ4M-7ZTX","verification_uri":"https://accounts.x.ai/device","verification_uri_complete":"https://accounts.x.ai/device?user_code=KQ4M-7ZTX","interval":1,"expires_in":600}`)
		case "POST /oauth2/token":
			checkForm(t, r, url.Values{
				"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
				"client_id":   {upstream.GrokOAuthClientID},
				"device_code": {"dc-7f3a"},
			})
			if polls++; polls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"authorization_pending","error_description":"The authorization request is still pending"}`)
				return
			}
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-1","expires_in":21600,"token_type":"Bearer"}`, access)
		case "GET /oauth2/userinfo":
			if a := r.Header.Get("Authorization"); a != "Bearer "+access {
				t.Errorf("userinfo Authorization %q", a)
			}
			io.WriteString(w, `{"sub":"user-sub","name":"Ada Lovelace","given_name":"Ada","family_name":"Lovelace","picture":"https://example.com/ada.png","email":"ada@example.com","email_verified":true}`)
		default:
			t.Errorf("%s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	g := newTest("", srv.URL+"/")
	ctx := context.Background()

	l, err := g.LoginStart(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l.URL != "https://accounts.x.ai/device?user_code=KQ4M-7ZTX" || l.UserCode != "KQ4M-7ZTX" || !l.ExpiresAt.Equal(testNow.Add(600*time.Second)) {
		t.Errorf("login %q %q expires %v", l.URL, l.UserCode, l.ExpiresAt)
	}
	e, err := g.LoginFinish(ctx, l, "")
	if err != nil {
		t.Fatal(err)
	}
	if polls != 2 {
		t.Errorf("polled %d times, want 2", polls)
	}
	want := upstream.Enrollment{
		Credentials: upstream.Credentials{AccessToken: access, RefreshToken: "rt-1", ExpiresAt: testNow.Add(6 * time.Hour), AccountID: "user-sub"},
		Label:       "ada@example.com",
	}
	if !e.ExpiresAt.Equal(want.ExpiresAt) {
		t.Errorf("expires %v, want %v", e.ExpiresAt, want.ExpiresAt)
	}
	e.ExpiresAt = want.ExpiresAt
	if *e != want {
		t.Errorf("enrollment %+v, want %+v", *e, want)
	}
}

func TestLoginStart(t *testing.T) {
	cases := []struct {
		name           string
		status         int
		body           string
		url            string
		interval, life int64
		err            string
	}{
		{
			name:   "no complete URI, no timing",
			status: 200, body: `{"device_code":"d1","user_code":"AB-CD","verification_uri":"https://accounts.x.ai/device"}`,
			url: "https://accounts.x.ai/device", interval: 5, life: 900,
		},
		{name: "page not https", status: 200, body: `{"device_code":"d1","user_code":"AB-CD","verification_uri":"javascript:alert(1)"}`, err: "https"},
		{name: "no device code", status: 200, body: `{"user_code":"AB-CD","verification_uri":"https://accounts.x.ai/device"}`, err: "lacks"},
		{name: "client refused", status: 400, body: `{"error":"invalid_client","error_description":"unknown client"}`, err: "status 400 invalid_client"},
		{name: "not json", status: 200, body: `<html></html>`, err: "response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			l, err := newTest("", srv.URL).LoginStart(context.Background())
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var st deviceState
			if err := json.Unmarshal([]byte(l.State), &st); err != nil {
				t.Fatal(err)
			}
			if l.URL != tc.url || st.DeviceCode != "d1" || st.Interval != tc.interval || st.Lifetime != tc.life || !l.ExpiresAt.Equal(testNow.Add(time.Duration(tc.life)*time.Second)) {
				t.Errorf("url %q state %+v expires %v", l.URL, st, l.ExpiresAt)
			}
		})
	}
}

func TestLoginFinishFails(t *testing.T) {
	login := &upstream.Login{UserCode: "AB-CD", State: `{"device_code":"d1","interval":1,"lifetime":60}`}
	token := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/openid-configuration" {
				discovery(w, r)
				return
			}
			w.WriteHeader(status)
			io.WriteString(w, body)
		}
	}
	cases := []struct {
		name    string
		handler http.HandlerFunc
		err     string
	}{
		{name: "denied", handler: token(400, `{"error":"access_denied"}`), err: "denied"},
		{name: "expired", handler: token(400, `{"error":"expired_token"}`), err: "expired"},
		{name: "server error", handler: token(500, `upstream connect error`), err: "status 500"},
		{name: "no refresh token", handler: token(200, `{"access_token":"at","expires_in":21600}`), err: "lacks a token"},
		{
			name: "untrusted token endpoint",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/.well-known/openid-configuration" {
					t.Errorf("polled %s after an untrusted discovery", r.URL.Path)
				}
				io.WriteString(w, `{"token_endpoint":"https://auth.x.ai.example.com/oauth2/token"}`)
			},
			err: "untrusted",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			g := newTest("", srv.URL)
			g.sleep = func(context.Context, time.Duration) error { return nil }
			_, err := g.LoginFinish(context.Background(), login, "")
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err %v, want %q", err, tc.err)
			}
		})
	}
}

func TestLoginFinishRetriesTransient(t *testing.T) {
	access := testJWT(t, map[string]any{"sub": "user-sub"})
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			discovery(w, r)
		case "/oauth2/token":
			attempts++
			switch attempts {
			case 1:
				w.WriteHeader(http.StatusBadGateway)
				io.WriteString(w, `bad gateway`)
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"error":"slow_down"}`)
			case 3:
				// Simulate a dropped connection (network blip).
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, _ := hj.Hijack()
					conn.Close()
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-1","expires_in":3600}`, access)
			}
		case "/oauth2/userinfo":
			io.WriteString(w, `{"sub":"user-sub","email":"ada@example.com"}`)
		}
	}))
	defer srv.Close()
	g := newTest("", srv.URL)
	var sleeps []time.Duration
	g.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	login := &upstream.Login{UserCode: "AB-CD", State: `{"device_code":"d1","interval":1,"lifetime":60}`}
	e, err := g.LoginFinish(context.Background(), login, "")
	if err != nil {
		t.Fatalf("transient blips aborted login: %v", err)
	}
	if attempts != 4 || len(sleeps) != 3 || e.RefreshToken != "rt-1" {
		t.Errorf("attempts=%d sleeps=%v enrollment=%+v", attempts, sleeps, e)
	}
}

func TestLoginFinishStopsWithContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/openid-configuration" {
			discovery(w, r)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"authorization_pending"}`)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	login := &upstream.Login{UserCode: "AB-CD", State: `{"device_code":"d1","interval":5,"lifetime":600}`}
	_, err := newTest("", srv.URL).LoginFinish(ctx, login, "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v, want deadline exceeded", err)
	}
	if _, err := newTest("", srv.URL).LoginFinish(context.Background(), &upstream.Login{State: "code#state"}, ""); err == nil {
		t.Fatal("finished a login that is not a device-code login")
	}
}

// A failed userinfo call costs the label, not the login.
func TestLoginWithoutUserinfo(t *testing.T) {
	access := testJWT(t, map[string]any{"sub": "jwt-sub"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			discovery(w, r)
		case "/oauth2/token":
			fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-1"}`, access)
		default:
			http.Error(w, "", http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	login := &upstream.Login{State: `{"device_code":"d1","interval":1,"lifetime":60}`}
	e, err := newTest("", srv.URL).LoginFinish(context.Background(), login, "")
	if err != nil {
		t.Fatal(err)
	}
	if e.Label != "" || e.AccountID != "jwt-sub" || !e.ExpiresAt.Equal(testNow.Add(time.Hour)) {
		t.Errorf("enrollment %+v", *e)
	}
}

func TestTrusted(t *testing.T) {
	g := newTest("", "http://127.0.0.1:8080")
	for _, tc := range []struct {
		url  string
		want bool
	}{
		{"https://auth.x.ai/oauth2/token", true},
		{"https://x.ai/oauth2/token", true},
		{"http://127.0.0.1:8080/oauth2/token", true},
		{"http://auth.x.ai/oauth2/token", false},
		{"https://auth.x.ai.example.com/oauth2/token", false},
		{"https://evilx.ai/oauth2/token", false},
		{"http://127.0.0.1:9090/oauth2/token", false},
		{"", false},
	} {
		u, err := url.Parse(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		if got := g.trusted(u); got != tc.want {
			t.Errorf("trusted(%q) = %v", tc.url, got)
		}
	}
}
