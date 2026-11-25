package claude

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// recordedAuthorizeURL is what Claude Code 2.1.325 printed for
// `claude auth login --claudeai` on 2026-11-22, cut before the challenge.
const recordedAuthorizeURL = "https://claude.com/cai/oauth/authorize?code=true&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e&response_type=code&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback&scope=org%3Acreate_api_key+user%3Aprofile+user%3Ainference+user%3Asessions%3Aclaude_code+user%3Amcp_servers+user%3Afile_upload+user%3Aplugins+user%3Aprivacy_consents%3Awrite&code_challenge="

func decodeState(t *testing.T, l *upstream.Login) loginState {
	t.Helper()
	var st loginState
	if err := json.Unmarshal([]byte(l.State), &st); err != nil {
		t.Fatalf("decode login state: %v", err)
	}
	return st
}

func TestLoginStart(t *testing.T) {
	c := newFixture("", "")
	l, err := c.LoginStart(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st := decodeState(t, l)
	if len(st.Verifier) != 43 || len(st.State) != 43 || st.Verifier == st.State {
		t.Fatalf("verifier %q, state %q: want two distinct 43-character values", st.Verifier, st.State)
	}
	sum := sha256.Sum256([]byte(st.Verifier))
	want := recordedAuthorizeURL + base64.RawURLEncoding.EncodeToString(sum[:]) + "&code_challenge_method=S256&state=" + st.State
	if l.URL != want {
		t.Errorf("authorize URL\n got %s\nwant %s", l.URL, want)
	}
	if l.UserCode != "" || !l.ExpiresAt.Equal(t0.Add(15*time.Minute)) || !st.Expires.Equal(t0.Add(15*time.Minute)) {
		t.Errorf("user code %q, expires %v / %v", l.UserCode, l.ExpiresAt, st.Expires)
	}
	if strings.Contains(l.URL, st.Verifier) {
		t.Error("the verifier leaked into the URL")
	}
}

// loginServer answers like the live token and profile endpoints.
type loginServer struct {
	*httptest.Server
	tokenStatus   int
	tokenBody     string
	profileStatus int
	exchanges     []string
}

func newLoginServer(t *testing.T) *loginServer {
	s := &loginServer{
		tokenStatus: http.StatusOK,
		tokenBody: `{"token_type":"Bearer","access_token":"sk-ant-oat01-new","refresh_token":"sk-ant-ort01-new","expires_in":28800,
			"scope":"user:file_upload user:inference user:mcp_servers user:plugins user:profile user:sessions:claude_code",
			"account":{"uuid":"acct-uuid","email_address":"token@example.com"},"organization":{"uuid":"org-uuid"}}`,
		profileStatus: http.StatusOK,
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/oauth/token":
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("User-Agent") != "axios/1.15.2" {
				t.Errorf("token request %s %q %q", r.Method, r.Header.Get("Content-Type"), r.Header.Get("User-Agent"))
			}
			body, _ := io.ReadAll(r.Body)
			s.exchanges = append(s.exchanges, string(body))
			w.WriteHeader(s.tokenStatus)
			io.WriteString(w, s.tokenBody)
		case "/api/oauth/profile":
			if r.Header.Get("Authorization") != "Bearer sk-ant-oat01-new" || r.Header.Get("User-Agent") != "claude-code/2.1.325" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("profile request headers %v", r.Header)
			}
			w.WriteHeader(s.profileStatus)
			io.WriteString(w, `{"account":{"uuid":"acct-uuid","full_name":"Ada","display_name":"Ada","email":"ada@example.com","has_claude_max":true,"has_claude_pro":false,"created_at":"2025-01-01T00:00:00Z"},
				"organization":{"uuid":"org-uuid","name":"Ada's org","organization_type":"claude_max","billing_type":"stripe_subscription","rate_limit_tier":"default_claude_max_20x","seat_tier":null,"has_extra_usage_enabled":false,"subscription_status":"active","subscription_created_at":"2025-01-01T00:00:00Z"},
				"application":{"uuid":"9d1c250a-e61b-44d9-88ed-5944d1962f5e","name":"Claude Code","slug":"claude-code"}}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestLoginFinish(t *testing.T) {
	srv := newLoginServer(t)
	c := newFixture(srv.URL, srv.URL)
	l, err := c.LoginStart(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st := decodeState(t, l)
	e, err := c.LoginFinish(context.Background(), l, "  the-code#"+st.State+"\n")
	if err != nil {
		t.Fatal(err)
	}
	// Key order of Claude Code 2.1.325's exchange, recorded 2026-11-22.
	want := `{"grant_type":"authorization_code","code":"the-code","redirect_uri":"https://platform.claude.com/oauth/code/callback","client_id":"9d1c250a-e61b-44d9-88ed-5944d1962f5e","code_verifier":"` + st.Verifier + `","state":"` + st.State + `"}`
	if len(srv.exchanges) != 1 || srv.exchanges[0] != want {
		t.Errorf("exchange body\n got %q\nwant %q", srv.exchanges, want)
	}
	wantCreds := upstream.Credentials{AccessToken: "sk-ant-oat01-new", RefreshToken: "sk-ant-ort01-new", ExpiresAt: t0.Add(8 * time.Hour), AccountID: "acct-uuid"}
	if e.Credentials != wantCreds || e.Label != "ada@example.com" || e.Plan != "max" {
		t.Errorf("enrollment %+v", e)
	}
}

func TestLoginFinishPasteForms(t *testing.T) {
	for _, paste := range []string{
		"the-code#STATE",
		"https://platform.claude.com/oauth/code/callback?code=the-code&state=STATE",
		"http://localhost:54545/callback?code=the-code&state=STATE",
	} {
		srv := newLoginServer(t)
		c := newFixture(srv.URL, srv.URL)
		l, _ := c.LoginStart(context.Background())
		st := decodeState(t, l)
		if _, err := c.LoginFinish(context.Background(), l, strings.ReplaceAll(paste, "STATE", url.QueryEscape(st.State))); err != nil {
			t.Errorf("%s: %v", paste, err)
			continue
		}
		if !strings.Contains(srv.exchanges[0], `"code":"the-code"`) {
			t.Errorf("%s: exchanged %s", paste, srv.exchanges[0])
		}
	}
}

func TestLoginFinishRefusals(t *testing.T) {
	tests := []struct {
		name  string
		paste func(state string) string
		setup func(*fixture, *loginServer)
		calls int
	}{
		{"code without state", func(string) string { return "the-code" }, nil, 0},
		{"state of another login", func(string) string { return "the-code#other-state" }, nil, 0},
		{"expired login", func(s string) string { return "the-code#" + s }, func(f *fixture, _ *loginServer) { f.now = f.now.Add(16 * time.Minute) }, 0},
		{"code refused", func(s string) string { return "the-code#" + s }, func(_ *fixture, s *loginServer) {
			s.tokenStatus, s.tokenBody = http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Invalid 'code' in request."}`
		}, 1},
		{"no inference scope", func(s string) string { return "the-code#" + s }, func(_ *fixture, s *loginServer) {
			s.tokenBody = `{"access_token":"sk-ant-oat01-new","refresh_token":"sk-ant-ort01-new","expires_in":28800,"scope":"org:create_api_key user:profile"}`
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newLoginServer(t)
			c := newFixture(srv.URL, srv.URL)
			l, _ := c.LoginStart(context.Background())
			st := decodeState(t, l)
			if tt.setup != nil {
				tt.setup(c, srv)
			}
			if _, err := c.LoginFinish(context.Background(), l, tt.paste(st.State)); err == nil {
				t.Fatal("login finished")
			}
			if len(srv.exchanges) != tt.calls {
				t.Errorf("%d token calls, want %d", len(srv.exchanges), tt.calls)
			}
		})
	}
	if _, err := newFixture("", "").LoginFinish(context.Background(), &upstream.Login{State: "not-json"}, "the-code#s"); err == nil {
		t.Fatal("accepted malformed login state")
	}
}

// A refused code leaves the login state usable: the admin can paste again.
func TestLoginFinishRetryAfterRefusal(t *testing.T) {
	srv := newLoginServer(t)
	c := newFixture(srv.URL, srv.URL)
	l, _ := c.LoginStart(context.Background())
	st := decodeState(t, l)
	srv.tokenStatus, srv.tokenBody = http.StatusBadRequest, `{"error":"invalid_grant"}`
	_, err := c.LoginFinish(context.Background(), l, "typo#"+st.State)
	if _, ok := errors.AsType[*upstream.OAuthError](err); !ok {
		t.Fatalf("err %v, want an OAuth error", err)
	}
	srv.tokenStatus, srv.tokenBody = http.StatusOK, `{"access_token":"sk-ant-oat01-new","refresh_token":"sk-ant-ort01-new","expires_in":28800}`
	if _, err := c.LoginFinish(context.Background(), l, "the-code#"+st.State); err != nil {
		t.Fatal(err)
	}
}

// Without a profile the login still succeeds, labeled from the token
// response.
func TestLoginFinishWithoutProfile(t *testing.T) {
	srv := newLoginServer(t)
	srv.profileStatus = http.StatusInternalServerError
	c := newFixture(srv.URL, srv.URL)
	l, _ := c.LoginStart(context.Background())
	st := decodeState(t, l)
	e, err := c.LoginFinish(context.Background(), l, "the-code#"+st.State)
	if err != nil {
		t.Fatal(err)
	}
	if e.Label != "token@example.com" || e.Plan != "" || e.AccessToken != "sk-ant-oat01-new" {
		t.Errorf("enrollment %+v", e)
	}
}
