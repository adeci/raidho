package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

func TestLogin(t *testing.T) {
	access := testJWT(t, map[string]any{
		"exp":                            1795352400,
		"https://api.openai.com/auth":    map[string]any{"chatgpt_account_id": "acct-1", "chatgpt_plan_type": "pro"},
		"https://api.openai.com/profile": map[string]any{"email": "ada@example.com"},
	})
	id := testJWT(t, map[string]any{
		"email": "ada@example.com",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-1",
			"chatgpt_plan_type":  "pro",
			"chatgpt_user_id":    "user-1",
		},
	})
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if ua := r.Header.Values("User-Agent"); len(ua) != 0 {
			t.Errorf("%s: User-Agent %q, want none", r.URL.Path, ua)
		}
		if o := r.Header.Get("Originator"); o != "" {
			t.Errorf("%s: originator %q", r.URL.Path, o)
		}
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			checkJSONBody(t, r, map[string]any{"client_id": upstream.CodexOAuthClientID})
			io.WriteString(w, `{"device_auth_id":"deviceauth_6f2a","user_code":"KQ4M-7ZTX","interval":"1"}`)
		case "/api/accounts/deviceauth/token":
			checkJSONBody(t, r, map[string]any{"device_auth_id": "deviceauth_6f2a", "user_code": "KQ4M-7ZTX"})
			if polls++; polls == 1 {
				http.Error(w, `{"error":{"message":"Device authorization is pending"}}`, http.StatusForbidden)
				return
			}
			io.WriteString(w, `{"authorization_code":"ac_91b","code_challenge":"q3Z-challenge","code_verifier":"v-8d1"}`)
		case "/oauth/token":
			if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
				t.Errorf("token exchange Content-Type %q", ct)
			}
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			want := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {"ac_91b"},
				"redirect_uri":  {"http://" + r.Host + "/deviceauth/callback"},
				"client_id":     {upstream.CodexOAuthClientID},
				"code_verifier": {"v-8d1"},
			}
			if !reflect.DeepEqual(r.PostForm, want) {
				t.Errorf("token exchange form %v, want %v", r.PostForm, want)
			}
			fmt.Fprintf(w, `{"id_token":%q,"access_token":%q,"refresh_token":"rt_1","expires_in":864000,"token_type":"Bearer"}`, id, access)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newTest("", srv.URL+"/")
	ctx := context.Background()

	l, err := c.LoginStart(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l.URL != srv.URL+"/codex/device" || l.UserCode != "KQ4M-7ZTX" || !l.ExpiresAt.Equal(testNow.Add(deviceCodeLifetime)) {
		t.Errorf("login %q %q expires %v", l.URL, l.UserCode, l.ExpiresAt)
	}
	if strings.Contains(l.State, "KQ4M") {
		t.Errorf("state carries the user code: %s", l.State)
	}

	e, err := c.LoginFinish(ctx, l, "")
	if err != nil {
		t.Fatal(err)
	}
	if polls != 2 {
		t.Errorf("polled %d times, want 2", polls)
	}
	want := upstream.Enrollment{
		Credentials: upstream.Credentials{
			AccessToken:  access,
			RefreshToken: "rt_1",
			ExpiresAt:    time.Unix(1795352400, 0),
			AccountID:    "acct-1",
		},
		Label: "ada@example.com",
		Plan:  "pro",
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
		name     string
		status   int
		body     string
		code     string
		interval int64
		err      string
	}{
		{name: "usercode alias, numeric interval", status: 200, body: `{"device_auth_id":"d1","usercode":"AB-CD","interval":7}`, code: "AB-CD", interval: 7},
		{name: "no interval", status: 200, body: `{"device_auth_id":"d1","user_code":"AB-CD"}`, code: "AB-CD", interval: 5},
		{name: "zero interval", status: 200, body: `{"device_auth_id":"d1","user_code":"AB-CD","interval":"0"}`, code: "AB-CD", interval: 5},
		{name: "disabled", status: 404, body: `{"detail":"Not Found"}`, err: "disabled"},
		{name: "server error", status: 500, body: `{}`, err: "status 500"},
		{name: "no device id", status: 200, body: `{"user_code":"AB-CD","interval":"5"}`, err: "lacks"},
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
			if l.UserCode != tc.code || st.DeviceAuthID != "d1" || st.Interval != tc.interval || !l.ExpiresAt.Equal(testNow.Add(deviceCodeLifetime)) {
				t.Errorf("code %q state %+v expires %v", l.UserCode, st, l.ExpiresAt)
			}
		})
	}
}

func TestLoginFinishFails(t *testing.T) {
	login := &upstream.Login{UserCode: "AB-CD", State: `{"device_auth_id":"d1","interval":1}`}
	cases := []struct {
		name    string
		handler http.HandlerFunc
		err     string
	}{
		{
			name: "device auth refused",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/oauth/token" {
					t.Error("exchanged a code after a failed poll")
				}
				http.Error(w, "", http.StatusGone)
			},
			err: "status 410",
		},
		{
			name: "exchange refused",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/oauth/token" {
					w.WriteHeader(http.StatusBadRequest)
					io.WriteString(w, `{"error":"invalid_grant","error_description":"Invalid authorization code"}`)
					return
				}
				io.WriteString(w, `{"authorization_code":"ac","code_verifier":"v"}`)
			},
			err: "status 400 invalid_grant",
		},
		{
			name: "exchange lacks a token",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/oauth/token" {
					io.WriteString(w, `{"access_token":"at","refresh_token":"rt"}`)
					return
				}
				io.WriteString(w, `{"authorization_code":"ac","code_verifier":"v"}`)
			},
			err: "lacks a token",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			c := newTest("", srv.URL)
			c.sleep = func(context.Context, time.Duration) error { return nil }
			_, err := c.LoginFinish(context.Background(), login, "")
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err %v, want %q", err, tc.err)
			}
		})
	}
}

func TestLoginFinishRetriesTransient(t *testing.T) {
	access := testJWT(t, map[string]any{"exp": 1795352400})
	id := testJWT(t, map[string]any{"email": "ada@example.com"})
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/token":
			attempts++
			switch attempts {
			case 1:
				w.WriteHeader(http.StatusBadGateway)
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
			case 3:
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":"slow_down"}`)
			case 4:
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, _ := hj.Hijack()
					conn.Close()
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				io.WriteString(w, `{"authorization_code":"ac_1","code_verifier":"v_1"}`)
			}
		case "/oauth/token":
			fmt.Fprintf(w, `{"id_token":%q,"access_token":%q,"refresh_token":"rt_1"}`, id, access)
		}
	}))
	defer srv.Close()
	c := newTest("", srv.URL)
	var sleeps []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	login := &upstream.Login{UserCode: "AB-CD", State: `{"device_auth_id":"d1","interval":1}`}
	e, err := c.LoginFinish(context.Background(), login, "")
	if err != nil {
		t.Fatalf("transient blips aborted login: %v", err)
	}
	if attempts != 5 || len(sleeps) != 4 || e.RefreshToken != "rt_1" {
		t.Errorf("attempts=%d sleeps=%v enrollment=%+v", attempts, sleeps, e)
	}
}

func TestLoginFinishStopsWithContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "", http.StatusForbidden)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	login := &upstream.Login{UserCode: "AB-CD", State: `{"device_auth_id":"d1","interval":5}`}
	_, err := newTest("", srv.URL).LoginFinish(ctx, login, "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v, want deadline exceeded", err)
	}
	if _, err := newTest("", srv.URL).LoginFinish(context.Background(), &upstream.Login{State: "code#state"}, ""); err == nil {
		t.Fatal("finished a login that is not a device-code login")
	}
}

func TestEnroll(t *testing.T) {
	access := testJWT(t, map[string]any{
		"exp":                            1795352400,
		"https://api.openai.com/auth":    map[string]any{"chatgpt_account_id": "acct-access", "chatgpt_plan_type": "plus"},
		"https://api.openai.com/profile": map[string]any{"email": "access@example.com"},
	})
	cases := []struct {
		name                 string
		id, access           string
		expiresIn            int64
		account, label, plan string
		expires              time.Time
	}{
		{
			name:    "id token claims win",
			id:      testJWT(t, map[string]any{"email": "id@example.com", "https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-id", "chatgpt_plan_type": "pro"}}),
			access:  access,
			account: "acct-id", label: "id@example.com", plan: "pro", expires: time.Unix(1795352400, 0),
		},
		{
			name:    "profile e-mail",
			id:      testJWT(t, map[string]any{"https://api.openai.com/profile": map[string]any{"email": "profile@example.com"}}),
			access:  access,
			account: "acct-access", label: "profile@example.com", plan: "plus", expires: time.Unix(1795352400, 0),
		},
		{
			name:      "opaque tokens",
			id:        "not-a-jwt",
			access:    "opaque",
			expiresIn: 3600,
			expires:   testNow.Add(time.Hour),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := enroll(tokenResponse{IDToken: tc.id, AccessToken: tc.access, RefreshToken: "rt", ExpiresIn: tc.expiresIn}, testNow)
			if e.AccountID != tc.account || e.Label != tc.label || e.Plan != tc.plan || !e.ExpiresAt.Equal(tc.expires) {
				t.Errorf("got %q %q %q %v", e.AccountID, e.Label, e.Plan, e.ExpiresAt)
			}
			if e.AccessToken != tc.access || e.RefreshToken != "rt" {
				t.Errorf("tokens %q %q", e.AccessToken, e.RefreshToken)
			}
		})
	}
}
