package web

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/adeci/raidho/internal/catalog"
	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/live"
	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/proxy"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/upstream/upstreamtest"
)

const (
	password   = "correct horse"
	adminToken = "admin-token-for-tests"
)

// Parameters small enough for tests.
func cheapHash(pw string) string {
	salt := []byte("0123456789abcdef")
	sum := argon2.IDKey([]byte(pw), salt, 1, 64, 1, 32)
	return fmt.Sprintf("$argon2id$v=19$m=64,t=1,p=1$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(sum))
}

type env struct {
	server   *Server
	site     http.Handler
	clock    *upstreamtest.Clock
	kind     *upstreamtest.Kind
	upstream *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{clock: upstreamtest.NewClock(time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC))}
	e.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			upstreamtest.JSON(w, 200, map[string]any{"data": []map[string]any{{"id": "qwen3"}}})
		case "/v1/chat/completions":
			upstreamtest.JSON(w, 200, map[string]any{
				"choices": []map[string]any{{"finish_reason": "stop"}},
				"usage":   map[string]int{"prompt_tokens": 12, "completion_tokens": 3},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.upstream.Close)
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) }))
	t.Cleanup(md.Close)

	log := slog.New(slog.DiscardHandler)
	reg := metrics.New()
	now := e.clock.Now
	env := upstream.Env{Client: http.DefaultClient, Now: now, Log: log, Drift: reg.Drift}
	e.kind = &upstreamtest.Kind{KindName: "fake", Serves: []upstream.Format{upstream.Messages}}
	pl, err := pool.New(ctx, st, reg, log, now, e.kind)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := prices.New(ctx, st, http.DefaultClient, md.URL, reg, log, now)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(ctx, st, pl, pr, reg, log, now)
	if err != nil {
		t.Fatal(err)
	}
	ks, err := keys.New(ctx, st, now)
	if err != nil {
		t.Fatal(err)
	}
	led := ledger.New(st.DB(), now)
	feed := live.New(now)
	px := proxy.New(proxy.Deps{
		Pool: pl, Catalog: cat, Ledger: led, Live: feed, Keys: ks, Metrics: reg,
		Client: http.DefaultClient, Log: log, Now: now,
	})
	sum := sha256.Sum256([]byte(adminToken))
	e.server, err = New(Deps{
		Hostname: "raidho.test", AdminPasswordHash: cheapHash(password), AdminTokenHash: hex.EncodeToString(sum[:]),
		Store: st, Keys: ks, Pool: pl, Catalog: cat, Prices: pr, Ledger: led, Live: feed, Metrics: reg,
		Proxy: px, Env: env, Log: log, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.site = e.server.Handler()
	return e
}

type call struct {
	method, path, body string
	header             map[string]string
	cookie             *http.Cookie
}

func (e *env) do(c call) *httptest.ResponseRecorder {
	req := httptest.NewRequest(c.method, "http://raidho.test"+c.path, strings.NewReader(c.body))
	for k, v := range c.header {
		req.Header.Set(k, v)
	}
	if c.cookie != nil {
		req.AddCookie(c.cookie)
	}
	w := httptest.NewRecorder()
	e.site.ServeHTTP(w, req)
	return w
}

func (e *env) admin(method, path, body string) *httptest.ResponseRecorder {
	return e.do(call{method: method, path: path, body: body, header: map[string]string{"Authorization": "Bearer " + adminToken}})
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %s: %v", w.Body, err)
	}
	return v
}

func TestHostCheck(t *testing.T) {
	e := newEnv(t)
	for host, want := range map[string]int{
		"raidho.test": 200, "RAIDHO.TEST": 200, "raidho.test.": 200, "localhost:8484": 200, "127.0.0.1:8484": 200,
		"evil.example": 421, "raidho.test.evil.example": 421, "[::1]:8484": 421,
	} {
		req := httptest.NewRequest("GET", "/healthz", nil)
		req.Host = host
		w := httptest.NewRecorder()
		e.site.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("Host %s: %d, want %d", host, w.Code, want)
		}
		if want == 421 && !strings.Contains(w.Body.String(), `"error"`) {
			t.Errorf("Host %s: body %s", host, w.Body)
		}
	}

	e.server.Hostname = ""
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.Host = "evil.example"
	w := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(w, req)
	if w.Code != 200 {
		t.Errorf("no hostname: %d, want any Host accepted", w.Code)
	}
}

func TestCrossOriginRequestsRejected(t *testing.T) {
	e := newEnv(t)
	login := `{"password":"` + password + `"}`
	for _, h := range []map[string]string{
		{"Sec-Fetch-Site": "cross-site"},
		{"Origin": "https://evil.example"},
	} {
		if w := e.do(call{method: "POST", path: "/api/admin/login", body: login, header: h}); w.Code != 403 ||
			!strings.Contains(w.Body.String(), "cross-origin") {
			t.Errorf("%v: %d %s", h, w.Code, w.Body)
		}
	}
	if w := e.do(call{method: "POST", path: "/api/admin/login", body: login, header: map[string]string{"Sec-Fetch-Site": "same-origin"}}); w.Code != 204 {
		t.Errorf("same-origin login: %d %s", w.Code, w.Body)
	}
	if w := e.do(call{method: "GET", path: "/api/overview", header: map[string]string{"Sec-Fetch-Site": "cross-site"}}); w.Code != 200 {
		t.Errorf("a GET was blocked: %d", w.Code)
	}
	if w := e.do(call{method: "GET", path: "/api/overview"}); w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("CORS header sent")
	}
}

func TestAdminLogin(t *testing.T) {
	e := newEnv(t)
	if w := e.do(call{method: "GET", path: "/api/admin/session"}); w.Code != 401 {
		t.Fatalf("anonymous admin: %d", w.Code)
	}
	if w := e.do(call{method: "POST", path: "/api/admin/keys", body: `{"name":"x"}`}); w.Code != 401 {
		t.Fatalf("anonymous key creation: %d", w.Code)
	}
	if w := e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"nope"}`}); w.Code != 403 {
		t.Errorf("wrong password: %d", w.Code)
	}
	w := e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"` + password + `"}`})
	if w.Code != 204 {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	cookie := w.Result().Cookies()[0]
	if cookie.Name != sessionCookie || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode ||
		cookie.MaxAge != 12*3600 || cookie.Path != "/" {
		t.Errorf("cookie = %+v", cookie)
	}
	if w := e.do(call{method: "GET", path: "/api/admin/session", cookie: cookie}); w.Code != 200 ||
		decode[map[string]any](t, w)["via"] != "session" {
		t.Errorf("session: %d %s", w.Code, w.Body)
	}
	e.clock.Add(12*time.Hour + time.Second)
	if w := e.do(call{method: "GET", path: "/api/admin/session", cookie: cookie}); w.Code != 401 {
		t.Errorf("expired session: %d", w.Code)
	}

	if w := e.admin("GET", "/api/admin/session", ""); w.Code != 200 || decode[map[string]any](t, w)["via"] != "token" {
		t.Errorf("admin token: %d %s", w.Code, w.Body)
	}
	if w := e.do(call{method: "GET", path: "/api/admin/session", header: map[string]string{"Authorization": "Bearer wrong"}}); w.Code != 401 {
		t.Errorf("wrong token: %d", w.Code)
	}

	w = e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"` + password + `"}`})
	cookie = w.Result().Cookies()[0]
	e.do(call{method: "POST", path: "/api/admin/logout", cookie: cookie})
	if w := e.do(call{method: "GET", path: "/api/admin/session", cookie: cookie}); w.Code != 401 {
		t.Errorf("session after logout: %d", w.Code)
	}
}

func TestLoginThrottle(t *testing.T) {
	e := newEnv(t)
	for i := range freeTries {
		if w := e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"nope"}`}); w.Code != 403 {
			t.Fatalf("attempt %d: %d", i+1, w.Code)
		}
	}
	w := e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"` + password + `"}`})
	if w.Code != 429 || w.Header().Get("Retry-After") != "1" {
		t.Errorf("throttled login: %d Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	e.clock.Add(time.Second)
	if w := e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"` + password + `"}`}); w.Code != 204 {
		t.Errorf("login after the wait: %d", w.Code)
	}
}

func TestPasswordHash(t *testing.T) {
	h, err := parsePHC(HashPassword("s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	if !h.matches("s3cret") || h.matches("s3cret ") {
		t.Error("hash does not verify")
	}
	for _, bad := range []string{"", "$argon2i$v=19$m=64,t=1,p=1$c2FsdA$aGFzaA", "$argon2id$v=16$m=64,t=1,p=1$c2FsdA$aGFzaA", "$argon2id$v=19$m=0,t=1,p=1$c2FsdA$aGFzaA"} {
		if _, err := parsePHC(bad); err == nil {
			t.Errorf("parsePHC(%q) passed", bad)
		}
	}
}

func TestAdminFlow(t *testing.T) {
	e := newEnv(t)

	w := e.admin("POST", "/api/admin/upstreams", `{"name":"local","base_url":"`+e.upstream.URL+`","auth":"bearer","api_key":"sk-local","formats":["chat"],"price_provider":"free"}`)
	if w.Code != 201 {
		t.Fatalf("add upstream: %d %s", w.Code, w.Body)
	}
	if up := decode[UpstreamResponse](t, w); up.Models != 1 || !up.Upstream.HasKey || up.ModelsError != "" {
		t.Errorf("added upstream = %+v", up)
	}
	if w := e.admin("POST", "/api/admin/upstreams", `{"name":"local","base_url":"http://x","auth":"none","formats":["chat"]}`); w.Code != 409 {
		t.Errorf("duplicate upstream: %d", w.Code)
	}
	if w := e.admin("POST", "/api/admin/upstreams", `{"name":"x","base_url":"http://x","auth":"bearer","formats":["chat"]}`); w.Code != 400 {
		t.Errorf("bearer without a key: %d", w.Code)
	}

	w = e.admin("POST", "/api/admin/keys", `{"name":"laptop"}`)
	if w.Code != 201 {
		t.Fatalf("create key: %d %s", w.Code, w.Body)
	}
	created := decode[CreateKeyResponse](t, w)
	if !strings.HasPrefix(created.Secret, "raidho_") || created.Key.Cap != 16 {
		t.Errorf("created = %+v", created)
	}

	chat := e.do(call{
		method: "POST", path: "/v1/chat/completions", body: `{"model":"local/qwen3","messages":[]}`,
		header: map[string]string{"Authorization": "Bearer " + created.Secret, "User-Agent": "openai-python/2.0"},
	})
	if chat.Code != 200 {
		t.Fatalf("chat: %d %s", chat.Code, chat.Body)
	}

	overview := decode[OverviewResponse](t, e.do(call{method: "GET", path: "/api/overview"}))
	if overview.Today.Requests != 1 || overview.Today.Input != 12 || overview.Today.Output != 3 ||
		overview.Hostname != "raidho.test" || len(overview.Minutes) != 60 || len(overview.Quarters) != 48 || overview.Now.IsZero() {
		t.Errorf("overview = %+v", overview)
	}
	requests := decode[RequestsResponse](t, e.do(call{method: "GET", path: "/api/requests?since=1h"}))
	if len(requests.Attempts) != 1 || requests.Attempts[0].Key != "laptop" || *requests.Attempts[0].CostMicros != 0 {
		t.Errorf("requests = %+v", requests)
	}
	usage := decode[UsageResponse](t, e.do(call{method: "GET", path: "/api/usage?since=today&by=model"}))
	if len(usage.Groups) != 1 || usage.Groups[0].Label != "local/qwen3" || usage.Total.Requests != 1 {
		t.Errorf("usage = %+v", usage)
	}
	if w := e.do(call{method: "GET", path: "/api/usage?by=weather"}); w.Code != 400 {
		t.Errorf("bad grouping: %d", w.Code)
	}
	if w := e.do(call{method: "GET", path: "/api/usage?since=yesterday"}); w.Code != 400 {
		t.Errorf("bad since: %d", w.Code)
	}
	keyList := decode[KeysResponse](t, e.do(call{method: "GET", path: "/api/keys"}))
	if len(keyList.Keys) != 1 || keyList.Keys[0].Today.Requests != 1 || keyList.Keys[0].LastUsedAt.IsZero() {
		t.Errorf("keys = %+v", keyList)
	}
	if strings.Contains(e.do(call{method: "GET", path: "/api/keys"}).Body.String(), created.Secret) {
		t.Error("the key list shows a secret")
	}
	models := decode[ModelsResponse](t, e.do(call{method: "GET", path: "/api/models"}))
	if len(models.Models) != 1 || models.Models[0].ID != "local/qwen3" || models.Models[0].Price == nil || *models.Models[0].Price != (prices.Rates{}) || models.Models[0].Today.Requests != 1 {
		t.Errorf("models = %+v", models)
	}
	accounts := decode[AccountsResponse](t, e.do(call{method: "GET", path: "/api/accounts"}))
	if len(accounts.Accounts) != 1 || accounts.Accounts[0].Auth != "bearer" || accounts.Accounts[0].Month.Requests != 1 {
		t.Errorf("accounts = %+v", accounts)
	}
	ups := decode[UpstreamsResponse](t, e.do(call{method: "GET", path: "/api/upstreams"}))
	if len(ups.Upstreams) != 1 || strings.Contains(e.do(call{method: "GET", path: "/api/upstreams"}).Body.String(), "sk-local") {
		t.Errorf("upstreams = %+v", ups)
	}

	metricsText := e.do(call{method: "GET", path: "/metrics"}).Body.String()
	for _, want := range []string{
		`raidho_attempts_total{upstream="local",outcome="completed"} 1`,
		`raidho_tokens_total{upstream="local",class="input"} 12`,
		`raidho_accounts{upstream="local",state="healthy"} 1`,
		`raidho_in_flight 0`,
	} {
		if !strings.Contains(metricsText, want) {
			t.Errorf("metrics lack %s:\n%s", want, metricsText)
		}
	}

	scoped := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"scoped","allow":["Claude"]}`))
	if fmt.Sprint(scoped.Key.Allow) != "[claude/*]" {
		t.Errorf("scoped key = %+v", scoped.Key)
	}
	qwen := call{
		method: "POST", path: "/v1/chat/completions", body: `{"model":"local/qwen3","messages":[]}`,
		header: map[string]string{"Authorization": "Bearer " + scoped.Secret},
	}
	if w := e.do(qwen); w.Code != 404 || !strings.Contains(w.Body.String(), "model_not_found") {
		t.Errorf("a model outside the key's rules: %d %s", w.Code, w.Body)
	}
	if w := e.admin("POST", "/api/admin/keys/scoped/allow", `{"allow":["local/qwen*"]}`); w.Code != 204 {
		t.Errorf("allow: %d %s", w.Code, w.Body)
	}
	if w := e.do(qwen); w.Code != 200 {
		t.Errorf("after allowing it: %d %s", w.Code, w.Body)
	}
	if w := e.admin("POST", "/api/admin/keys", `{"name":"bad","allow":["claude opus"]}`); w.Code != 400 {
		t.Errorf("a rule with a space: %d", w.Code)
	}

	if w := e.admin("PUT", "/api/admin/upstreams/local", `{"base_url":"`+e.upstream.URL+`","auth":"bearer","formats":["chat"]}`); w.Code != 200 ||
		!decode[UpstreamResponse](t, w).Upstream.HasKey {
		t.Errorf("edit: %d %s", w.Code, w.Body)
	}
	if w := e.admin("DELETE", "/api/admin/upstreams/local", ""); w.Code != 204 {
		t.Errorf("remove: %d", w.Code)
	}
	if w := e.admin("DELETE", "/api/admin/upstreams/local", ""); w.Code != 404 {
		t.Errorf("remove again: %d", w.Code)
	}

	if w := e.admin("POST", "/api/admin/keys/laptop/cap", `{"inflight_cap":2}`); w.Code != 204 {
		t.Errorf("cap: %d %s", w.Code, w.Body)
	}
	if w := e.admin("POST", "/api/admin/keys/laptop/revoke", ""); w.Code != 204 {
		t.Errorf("revoke: %d", w.Code)
	}
	if w := e.admin("POST", "/api/admin/keys/laptop/revoke", ""); w.Code != 404 {
		t.Errorf("revoke again: %d", w.Code)
	}
}

func TestEnrollment(t *testing.T) {
	e := newEnv(t)
	quota := &upstream.Quota{Plan: "max", Windows: []upstream.Window{{Name: "5h", Used: 0.25, Shared: true}}}
	e.kind.OnFetchQuota = func(*upstream.Account) (*upstream.Quota, error) { return quota, nil }

	if w := e.admin("POST", "/api/admin/logins", `{"kind":"nope"}`); w.Code != 400 {
		t.Errorf("unknown kind: %d", w.Code)
	}
	w := e.admin("POST", "/api/admin/logins", `{"kind":"fake","alias":"max-1"}`)
	if w.Code != 201 {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	login := decode[LoginResponse](t, w)
	if login.URL == "" || login.LoginID == "" {
		t.Errorf("login = %+v", login)
	}
	if w := e.admin("POST", "/api/admin/logins/"+login.LoginID, `{"code":"bad#s1"}`); w.Code != 502 {
		t.Errorf("bad code: %d", w.Code)
	}
	w = e.admin("POST", "/api/admin/logins/"+login.LoginID, `{"code":"good#s1"}`)
	if w.Code != 200 {
		t.Fatalf("finish: %d %s", w.Code, w.Body)
	}
	if w := e.admin("POST", "/api/admin/logins/"+login.LoginID, `{"code":"good#s1"}`); w.Code != 404 {
		t.Errorf("finishing twice: %d", w.Code)
	}
	account := decode[AccountResponse](t, w).Account
	if account.Alias != "max-1" || account.Label != "new@example.com" || account.Quota == nil || account.Plan != "max" {
		t.Errorf("enrolled = %+v", account)
	}
	id := fmt.Sprint(account.Account.View.Key.Account)

	viewer := e.do(call{method: "GET", path: "/api/accounts"}).Body.String()
	if strings.Contains(viewer, "new@example.com") || strings.Contains(viewer, `"label"`) {
		t.Errorf("the viewer shows the e-mail: %s", viewer)
	}
	if !strings.Contains(e.admin("GET", "/api/admin/accounts", "").Body.String(), "new@example.com") {
		t.Error("the admin does not see the e-mail")
	}

	for _, step := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/api/admin/accounts/" + id + "/alias", `{"alias":"max-one"}`, 204},
		{"POST", "/api/admin/accounts/" + id + "/disable", ``, 204},
		{"POST", "/api/admin/accounts/" + id + "/enable", ``, 204},
		{"POST", "/api/admin/accounts/" + id + "/refresh-quota", ``, 200},
		{"POST", "/api/admin/accounts/" + id + "/relogin", ``, 201},
		{"POST", "/api/admin/accounts/999/disable", ``, 404},
		{"POST", "/api/admin/accounts/x/disable", ``, 400},
		{"DELETE", "/api/admin/accounts/" + id, ``, 204},
		{"DELETE", "/api/admin/accounts/" + id, ``, 404},
	} {
		if w := e.admin(step.method, step.path, step.body); w.Code != step.want {
			t.Errorf("%s %s: %d %s, want %d", step.method, step.path, w.Code, w.Body, step.want)
		}
	}
}

func TestDefaultAliasIsTheLowestFree(t *testing.T) {
	e := newEnv(t)
	enroll := func() AdminAccount {
		t.Helper()
		login := decode[LoginResponse](t, e.admin("POST", "/api/admin/logins", `{"kind":"fake"}`))
		w := e.admin("POST", "/api/admin/logins/"+login.LoginID, `{"code":"good#s1"}`)
		if w.Code != 200 {
			t.Fatalf("enroll: %d %s", w.Code, w.Body)
		}
		return decode[AccountResponse](t, w).Account
	}
	first, second := enroll(), enroll()
	if first.Alias != "fake-1" || second.Alias != "fake-2" {
		t.Fatalf("aliases %q, %q", first.Alias, second.Alias)
	}
	e.admin("DELETE", fmt.Sprintf("/api/admin/accounts/%d", first.Account.View.Key.Account), "")
	if third := enroll(); third.Alias != "fake-1" {
		t.Errorf("after removing fake-1 the next alias is %q", third.Alias)
	}
}

func TestLiveEvents(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewServer(e.site)
	defer srv.Close()
	e.server.Live.End(live.Entry{RequestID: "r1", Model: "m", Status: 200, Outcome: "completed"})

	req, _ := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/api/live", nil)
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
	lines := bufio.NewScanner(resp.Body)
	next := func() (string, string) {
		t.Helper()
		var event, data string
		for lines.Scan() {
			line := lines.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			case line == "" && event != "":
				return event, data
			}
		}
		t.Fatal("stream ended")
		return "", ""
	}
	event, data := next()
	var snap LiveSnapshot
	if json.Unmarshal([]byte(data), &snap); event != "snapshot" || len(snap.Recent) != 1 || snap.Recent[0].RequestID != "r1" {
		t.Fatalf("first event %s %s", event, data)
	}
	id := e.server.Live.Start(live.Entry{RequestID: "r2", Model: "m"})
	if event, data := next(); event != "start" || !strings.Contains(data, `"r2"`) || !strings.Contains(data, `"ttft_ms":null`) {
		t.Errorf("got %s %s", event, data)
	}
	e.server.Live.Output(id, 900*time.Millisecond)
	if event, data := next(); event != "output" || !strings.Contains(data, `"ttft_ms":900`) || !strings.Contains(data, `"in_flight":true`) {
		t.Errorf("got %s %s", event, data)
	}
	e.server.Live.End(live.Entry{ID: id, RequestID: "r2", Outcome: "completed"})
	if event, data := next(); event != "end" || !strings.Contains(data, `"completed"`) {
		t.Errorf("got %s %s", event, data)
	}
}
