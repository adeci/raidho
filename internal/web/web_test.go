package web

import (
	"bufio"
	"bytes"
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
	"sync"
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
	"github.com/adeci/raidho/internal/scrub"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/upstream/upstreamtest"
	"github.com/adeci/raidho/internal/usage"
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
	pr, err := prices.New(ctx, st, http.DefaultClient, md.URL, reg, now)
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
	var scrubKey [32]byte
	for i := range scrubKey {
		scrubKey[i] = byte(i + 1)
	}
	sc, err := scrub.New(scrubKey, scrub.Config{})
	if err != nil {
		t.Fatal(err)
	}
	px := proxy.New(proxy.Deps{
		Pool: pl, Catalog: cat, Ledger: led, Live: feed, Keys: ks, Metrics: reg, Scrub: sc,
		Client: http.DefaultClient, Log: log, Now: now,
	})
	sum := sha256.Sum256([]byte(adminToken))
	e.server, err = New(Deps{
		Hostname: "raidho.test", AdminPasswordHash: cheapHash(password), AdminTokenHash: hex.EncodeToString(sum[:]),
		Store: st, Keys: ks, Pool: pl, Catalog: cat, Prices: pr, Ledger: led, Live: feed, Metrics: reg, Scrub: sc,
		Proxy: px, Env: env, Log: log, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.server.Close)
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
		"[::1]:8484": 200, "[::1]": 200, "evil.example": 421, "raidho.test.evil.example": 421,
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

	// Hostname configured with a port still matches requests with or without a port.
	e.server.Hostname = "raidho.test:8484"
	withPort := e.server.Handler()
	for host, want := range map[string]int{
		"raidho.test": 200, "raidho.test:8484": 200, "[::1]:8484": 200, "evil.example": 421,
	} {
		req := httptest.NewRequest("GET", "/healthz", nil)
		req.Host = host
		w := httptest.NewRecorder()
		withPort.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("Hostname with port, Host %s: %d, want %d", host, w.Code, want)
		}
	}

	e.server.Hostname = "raidho.test, sequoia.example.ts.net , "
	multi := e.server.Handler()
	for host, want := range map[string]int{
		"raidho.test":                 200,
		"raidho.test:8443":            200,
		"sequoia.example.ts.net":      200,
		"sequoia.example.ts.net:8443": 200,
		"localhost":                   200,
		"evil.example":                421,
	} {
		req := httptest.NewRequest("GET", "/healthz", nil)
		req.Host = host
		w := httptest.NewRecorder()
		multi.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("multi Hostname, Host %s: %d, want %d", host, w.Code, want)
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
		overview.Hostname != "raidho.test" || len(overview.Activity.Buckets) != 20 || overview.Activity.BucketMS != 180_000 ||
		len(overview.Quarters) != 48 || overview.Now.IsZero() {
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

func TestLivePing(t *testing.T) {
	e := newEnv(t)
	e.server.liveKeepalive = 15 * time.Millisecond
	srv := httptest.NewServer(e.site)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/live", nil)
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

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
		t.Fatalf("stream ended (err=%v)", lines.Err())
		return "", ""
	}

	if event, _ := next(); event != "snapshot" {
		t.Fatalf("first event = %q, want snapshot", event)
	}
	for i := range 2 {
		event, data := next()
		if event != "ping" {
			t.Fatalf("ping %d: event = %q, want ping (data=%s)", i+1, event, data)
		}
		var p LivePing
		if err := json.Unmarshal([]byte(data), &p); err != nil {
			t.Fatalf("ping %d: invalid json %q: %v", i+1, data, err)
		}
		if !p.Now.Equal(e.clock.Now()) {
			t.Errorf("ping %d: now = %v, want %v", i+1, p.Now, e.clock.Now())
		}
	}
}

func TestAssetsSecurityAndCaching(t *testing.T) {
	e := newEnv(t)
	for _, page := range []string{"/", "/admin"} {
		w := e.do(call{method: "GET", path: page})
		if w.Code != 200 {
			t.Fatalf("%s: %d", page, w.Code)
		}
		csp := w.Header().Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'self'", "frame-ancestors 'none'", "base-uri 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s CSP %q lacks %q", page, csp, want)
			}
		}
		if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s X-Content-Type-Options = %q", page, got)
		}
	}

	for _, blocked := range []string{"/assets/", "/assets/index.html", "/assets/admin.html", "/assets/INDEX.HTML", "/assets/js/", "/assets/js"} {
		if w := e.do(call{method: "GET", path: blocked}); w.Code != 404 {
			t.Errorf("%s: got %d, want 404", blocked, w.Code)
		}
	}

	w := e.do(call{method: "GET", path: "/assets/app.css"})
	if w.Code != 200 {
		t.Fatalf("/assets/app.css: %d", w.Code)
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("asset nosniff = %q", got)
	}
	etag := w.Header().Get("ETag")
	if etag == "" || w.Header().Get("Cache-Control") == "" {
		t.Errorf("asset headers: ETag=%q Cache-Control=%q", etag, w.Header().Get("Cache-Control"))
	}
	w304 := e.do(call{method: "GET", path: "/assets/app.css", header: map[string]string{"If-None-Match": etag}})
	if w304.Code != http.StatusNotModified {
		t.Errorf("If-None-Match %s: got %d, want 304", etag, w304.Code)
	}
	wAPI := e.do(call{method: "GET", path: "/api/overview"})
	if got, want := wAPI.Header().Get("X-Raidho-Assets"), strings.Trim(etag, `"`); got != want {
		t.Errorf("/api/overview X-Raidho-Assets = %q, want %q", got, want)
	}
	if got := e.do(call{method: "GET", path: "/healthz"}).Header().Get("X-Raidho-Assets"); got != "" {
		t.Errorf("/healthz unexpectedly set X-Raidho-Assets = %q", got)
	}
}

func TestRequestsExactLimitNextBefore(t *testing.T) {
	e := newEnv(t)
	e.admin("POST", "/api/admin/upstreams", `{"name":"local","base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"free"}`)
	key := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"k1"}`))
	for range 2 {
		if w := e.do(call{
			method: "POST", path: "/v1/chat/completions", body: `{"model":"local/qwen3","messages":[]}`,
			header: map[string]string{"Authorization": "Bearer " + key.Secret},
		}); w.Code != 200 {
			t.Fatalf("chat: %d %s", w.Code, w.Body)
		}
	}
	exact := decode[RequestsResponse](t, e.do(call{method: "GET", path: "/api/requests?since=1h&limit=2"}))
	if len(exact.Attempts) != 2 || exact.NextBefore != 0 {
		t.Errorf("exact limit=2: len=%d next_before=%d; want 2, 0", len(exact.Attempts), exact.NextBefore)
	}
	page1 := decode[RequestsResponse](t, e.do(call{method: "GET", path: "/api/requests?since=1h&limit=1"}))
	if len(page1.Attempts) != 1 || page1.NextBefore != page1.Attempts[0].ID {
		t.Errorf("limit=1: len=%d next_before=%d", len(page1.Attempts), page1.NextBefore)
	}
	page2 := decode[RequestsResponse](t, e.do(call{method: "GET", path: fmt.Sprintf("/api/requests?since=1h&limit=1&before=%d", page1.NextBefore)}))
	if len(page2.Attempts) != 1 || page2.NextBefore != 0 {
		t.Errorf("page 2: len=%d next_before=%d; want 1, 0", len(page2.Attempts), page2.NextBefore)
	}
}

func TestAliasCollisionsLoginExpiryAndNowTimestamps(t *testing.T) {
	e := newEnv(t)

	// Start pending login for default alias fake-1, then another default should pick fake-2.
	l1 := decode[LoginResponse](t, e.admin("POST", "/api/admin/logins", `{"kind":"fake"}`))
	if w := e.admin("POST", "/api/admin/logins", `{"kind":"fake","alias":"fake-1"}`); w.Code != 409 {
		t.Errorf("duplicate pending alias: %d %s, want 409", w.Code, w.Body)
	}
	l2 := decode[LoginResponse](t, e.admin("POST", "/api/admin/logins", `{"kind":"fake"}`))

	w := e.admin("POST", "/api/admin/logins/"+l1.LoginID, `{"code":"good#s1"}`)
	if w.Code != 200 {
		t.Fatalf("finish l1: %d %s", w.Code, w.Body)
	}
	acct1 := decode[AccountResponse](t, w)
	if acct1.Now.IsZero() || acct1.Account.Alias != "fake-1" {
		t.Errorf("acct1 = %+v", acct1)
	}
	w = e.admin("POST", "/api/admin/logins/"+l2.LoginID, `{"code":"good#s1"}`)
	if w.Code != 200 {
		t.Fatalf("finish l2: %d %s", w.Code, w.Body)
	}
	acct2 := decode[AccountResponse](t, w)
	if acct2.Account.Alias != "fake-2" {
		t.Errorf("second default alias while fake-1 was pending = %q, want fake-2", acct2.Account.Alias)
	}

	// Static upstream cannot collide with existing account alias.
	if w := e.admin("POST", "/api/admin/upstreams", `{"name":"fake-1","base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"]}`); w.Code != 409 {
		t.Errorf("static colliding with account alias: %d %s, want 409", w.Code, w.Body)
	}

	// Add static upstream "local", then verify accounts cannot take alias "local".
	if w := e.admin("POST", "/api/admin/upstreams", `{"name":"local","base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"]}`); w.Code != 201 {
		t.Fatalf("add local: %d %s", w.Code, w.Body)
	}
	if w := e.admin("POST", "/api/admin/logins", `{"kind":"fake","alias":"local"}`); w.Code != 409 {
		t.Errorf("login alias colliding with static upstream: %d %s, want 409", w.Code, w.Body)
	}
	id := fmt.Sprint(acct1.Account.Key.Account)
	if w := e.admin("POST", "/api/admin/accounts/"+id+"/alias", `{"alias":"local"}`); w.Code != 409 {
		t.Errorf("rename colliding with static upstream: %d %s, want 409", w.Code, w.Body)
	}

	// Now timestamps on prices & refresh responses.
	if p := decode[PricesResponse](t, e.do(call{method: "GET", path: "/api/prices"})); p.Now.IsZero() {
		t.Error("PricesResponse.Now is zero")
	}
	if rm := decode[RefreshModelsResponse](t, e.admin("POST", "/api/admin/models/refresh", `{}`)); rm.Now.IsZero() {
		t.Error("RefreshModelsResponse.Now is zero")
	}
	if rp := decode[RefreshPricesResponse](t, e.admin("POST", "/api/admin/prices/refresh", `{}`)); rp.Now.IsZero() {
		t.Error("RefreshPricesResponse.Now is zero")
	}

	// Removing static upstream prunes its counter series from /metrics.
	e.server.Metrics.Inc(metrics.Attempts, "upstream", "local", "outcome", "completed")
	if w := e.admin("DELETE", "/api/admin/upstreams/local", ""); w.Code != 204 {
		t.Fatalf("delete local: %d", w.Code)
	}
	if m := e.do(call{method: "GET", path: "/metrics"}).Body.String(); strings.Contains(m, `upstream="local"`) {
		t.Errorf("deleted static upstream lingered in /metrics:\n%s", m)
	}
}

func TestWriteFailureHidesInternalErrors(t *testing.T) {
	e := newEnv(t)
	e.server.Store.Close()
	if w := e.do(call{method: "GET", path: "/healthz"}); w.Code != 503 {
		t.Errorf("healthz on closed db: %d %s", w.Code, w.Body)
	}
	w := e.do(call{method: "GET", path: "/api/overview"})
	if w.Code != 500 || strings.Contains(w.Body.String(), "closed") || !strings.Contains(w.Body.String(), "internal server error") {
		t.Errorf("overview 500 leaked internal error: %d %s", w.Code, w.Body)
	}
}

func TestLiveCloseAndCap(t *testing.T) {
	e := newEnv(t)
	var cancels []func()
	for range 32 {
		_, c, err := e.server.Live.TrySubscribe()
		if err != nil {
			t.Fatal(err)
		}
		cancels = append(cancels, c)
	}
	w := e.do(call{method: "GET", path: "/api/live"})
	if w.Code != 503 || !strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		t.Errorf("over cap /api/live: %d %q %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	for _, c := range cancels {
		c()
	}

	e.server.Live.Close()
	w = e.do(call{method: "GET", path: "/api/live"})
	if w.Code != 503 {
		t.Errorf("closed /api/live: %d %s", w.Code, w.Body)
	}
}

type expiringKind struct {
	upstream.OAuth
	expiresAt time.Time
}

func (k *expiringKind) LoginStart(context.Context) (*upstream.Login, error) {
	return &upstream.Login{URL: "https://login.test/device", UserCode: "ABCD-1234", State: "s1", ExpiresAt: k.expiresAt}, nil
}

func TestLoginExpiresAtAndConsumedDrop(t *testing.T) {
	e := newEnv(t)
	wantExp := e.clock.Now().Add(7 * time.Minute)
	ek := &expiringKind{OAuth: &upstreamtest.Kind{KindName: "exp", Serves: []upstream.Format{upstream.Messages}}, expiresAt: wantExp}
	pl, err := pool.New(t.Context(), e.server.Store, e.server.Metrics, e.server.Log, e.clock.Now, ek)
	if err != nil {
		t.Fatal(err)
	}
	e.server.Pool = pl

	w := e.admin("POST", "/api/admin/logins", `{"kind":"exp","alias":"taken"}`)
	if w.Code != 201 {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	l := decode[LoginResponse](t, w)
	if !l.ExpiresAt.Equal(wantExp) {
		t.Errorf("ExpiresAt = %v, want %v", l.ExpiresAt, wantExp)
	}

	// Simulate the alias becoming taken before finishLogin saves the account.
	if _, err := pl.AddAccount(t.Context(), "exp", "taken", &upstream.Enrollment{
		Credentials: upstream.Credentials{AccessToken: "at", RefreshToken: "rt"},
	}); err != nil {
		t.Fatal(err)
	}
	if w := e.admin("POST", "/api/admin/logins/"+l.LoginID, `{"code":"good#s1"}`); w.Code != 409 {
		t.Fatalf("finish after alias conflict: %d %s, want 409", w.Code, w.Body)
	}
	// The consumed login must be dropped rather than left behind for retry.
	if w := e.admin("POST", "/api/admin/logins/"+l.LoginID, `{"code":"good#s1"}`); w.Code != 404 {
		t.Errorf("retry consumed login: %d %s, want 404", w.Code, w.Body)
	}
}

func TestAuditLogsNeverLeakSecrets(t *testing.T) {
	e := newEnv(t)
	var buf bytes.Buffer
	e.server.Log = slog.New(slog.NewJSONHandler(&buf, nil))

	e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"wrong-secret-pw"}`})
	e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"` + password + `"}`})
	key := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"auditkey"}`))
	e.admin("POST", "/api/admin/upstreams", `{"name":"auditup","base_url":"`+e.upstream.URL+`","auth":"bearer","api_key":"sk-super-secret","formats":["chat"]}`)

	logs := buf.String()
	for _, want := range []string{"admin login failed", "admin login", "admin key created", "admin upstream added"} {
		if !strings.Contains(logs, want) {
			t.Errorf("audit logs missing %q:\n%s", want, logs)
		}
	}
	for _, secret := range []string{"wrong-secret-pw", password, key.Secret, "sk-super-secret"} {
		if strings.Contains(logs, secret) {
			t.Errorf("audit logs leaked secret %q:\n%s", secret, logs)
		}
	}
}

func TestPutUpstreamRefreshesNewPriceProvider(t *testing.T) {
	e := newEnv(t)
	failFetch := false
	md := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failFetch {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, `{
			"mockai": {"models": {"qwen3": {"cost": {"input": 1.5, "output": 3.0}}}},
			"otherai": {"models": {"qwen3": {"cost": {"input": 4.0, "output": 8.0}}}}
		}`)
	}))
	defer md.Close()

	pr, err := prices.New(t.Context(), e.server.Store, http.DefaultClient, md.URL, e.server.Metrics, e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(t.Context(), e.server.Store, e.server.Pool, pr, e.server.Metrics, e.server.Log, e.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	e.server.Prices = pr
	e.server.Catalog = cat
	e.server.Proxy = proxy.New(proxy.Deps{
		Pool: e.server.Pool, Catalog: cat, Ledger: e.server.Ledger, Live: e.server.Live, Keys: e.server.Keys,
		Metrics: e.server.Metrics, Client: http.DefaultClient, Log: e.server.Log, Now: e.clock.Now,
	})
	e.site = e.server.Handler()

	// Adding a static upstream with a new price provider immediately fetches prices.
	w := e.admin("POST", "/api/admin/upstreams", `{"name":"mock","base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"mockai"}`)
	if w.Code != 201 {
		t.Fatalf("add upstream: %d %s", w.Code, w.Body)
	}
	models := decode[ModelsResponse](t, e.do(call{method: "GET", path: "/api/models"}))
	if len(models.Models) != 1 || models.Models[0].Price == nil || models.Models[0].Price.Input != 1.5 || models.Models[0].Price.Output != 3.0 {
		t.Fatalf("models after add = %+v", models.Models)
	}

	// Editing the static upstream to a different price provider refreshes prices again.
	w = e.admin("PUT", "/api/admin/upstreams/mock", `{"base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"otherai"}`)
	if w.Code != 200 {
		t.Fatalf("edit upstream: %d %s", w.Code, w.Body)
	}
	models = decode[ModelsResponse](t, e.do(call{method: "GET", path: "/api/models"}))
	if len(models.Models) != 1 || models.Models[0].Price == nil || models.Models[0].Price.Input != 4.0 || models.Models[0].Price.Output != 8.0 {
		t.Fatalf("models after edit = %+v", models.Models)
	}

	// Unpriced rows for mock/qwen3 are immediately repriced when editing to "free"
	// or to an already-loaded price_provider without re-fetching models.dev.
	if err := e.server.Ledger.Insert(t.Context(), ledger.Row{
		RequestID: "unp-free", TS: e.clock.Now().Add(-time.Minute), Route: upstream.RouteChat,
		Upstream: "mock", Model: "mock/qwen3", Status: 200, Outcome: usage.Completed,
		Tokens: usage.Tokens{Input: new(int64(1000)), Output: new(int64(500))},
	}); err != nil {
		t.Fatal(err)
	}
	failFetch = true // prove neither edit depends on models.dev
	w = e.admin("PUT", "/api/admin/upstreams/mock", `{"base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"free"}`)
	if w.Code != 200 {
		t.Fatalf("edit to free: %d %s", w.Code, w.Body)
	}
	reqs := decode[RequestsResponse](t, e.do(call{method: "GET", path: "/api/requests?since=1h"}))
	if len(reqs.Attempts) != 1 || reqs.Attempts[0].CostMicros == nil || *reqs.Attempts[0].CostMicros != 0 {
		t.Fatalf("after edit to free, attempt = %+v, want CostMicros=0", reqs.Attempts)
	}

	if err := e.server.Ledger.Insert(t.Context(), ledger.Row{
		RequestID: "unp-loaded", TS: e.clock.Now().Add(-30 * time.Second), Route: upstream.RouteChat,
		Upstream: "mock", Model: "mock/qwen3", Status: 200, Outcome: usage.Completed,
		Tokens: usage.Tokens{Input: new(int64(1000)), Output: new(int64(500))},
	}); err != nil {
		t.Fatal(err)
	}
	w = e.admin("PUT", "/api/admin/upstreams/mock", `{"base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"otherai"}`)
	if w.Code != 200 {
		t.Fatalf("edit to already-loaded provider: %d %s", w.Code, w.Body)
	}
	reqs = decode[RequestsResponse](t, e.do(call{method: "GET", path: "/api/requests?since=1h&request=unp-loaded"}))
	// otherai: 1000×4.0 + 500×8.0 = 8000 micro-USD.
	if len(reqs.Attempts) != 1 || reqs.Attempts[0].CostMicros == nil || *reqs.Attempts[0].CostMicros != 8000 {
		t.Fatalf("after edit to loaded provider, attempt = %+v, want CostMicros=8000", reqs.Attempts)
	}

	// A models.dev failure during putUpstream does not fail the upstream mutation,
	// and does not mark the provider loaded.
	w = e.admin("PUT", "/api/admin/upstreams/mock", `{"base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"brokenai"}`)
	if w.Code != 200 {
		t.Errorf("edit upstream with failing models.dev: %d %s, want 200", w.Code, w.Body)
	}
	if pr.HasProvider("brokenai") {
		t.Error("failed models.dev fetch should not mark brokenai loaded")
	}

	// Once models.dev recovers, re-editing with the same price_provider retries
	// fetching because HasProvider("brokenai") is still false.
	failFetch = false
	w = e.admin("PUT", "/api/admin/upstreams/mock", `{"base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"brokenai"}`)
	if w.Code != 200 {
		t.Fatalf("retry edit upstream: %d %s", w.Code, w.Body)
	}
	if !pr.HasProvider("brokenai") {
		t.Error("recovered models.dev fetch should mark brokenai loaded")
	}
}

func TestRemoveLastOAuthAccountClearsGhostModels(t *testing.T) {
	e := newEnv(t)
	e.kind.ModelList = []upstream.Model{{ID: "fake-opus"}}

	login := decode[LoginResponse](t, e.admin("POST", "/api/admin/logins", `{"kind":"fake","alias":"fake-1"}`))
	w := e.admin("POST", "/api/admin/logins/"+login.LoginID, `{"code":"good#s1"}`)
	if w.Code != 200 {
		t.Fatalf("enroll: %d %s", w.Code, w.Body)
	}
	acct := decode[AccountResponse](t, w).Account
	models := decode[ModelsResponse](t, e.do(call{method: "GET", path: "/api/models"}))
	if len(models.Models) != 1 || models.Models[0].ID != "fake-opus" {
		t.Fatalf("models after enroll = %+v", models.Models)
	}

	w = e.admin("DELETE", fmt.Sprintf("/api/admin/accounts/%d", acct.Account.View.Key.Account), "")
	if w.Code != 204 {
		t.Fatalf("remove account: %d %s", w.Code, w.Body)
	}
	models = decode[ModelsResponse](t, e.do(call{method: "GET", path: "/api/models"}))
	if len(models.Models) != 0 {
		t.Fatalf("ghost models remained after removing last account: %+v", models.Models)
	}
}

func TestOverviewSpan(t *testing.T) {
	e := newEnv(t)
	now := e.clock.Now()
	// Seed one recent attempt and one 3 hours ago so 1h vs 6h+ differ.
	for i, ts := range []time.Time{now.Add(-2 * time.Minute), now.Add(-3 * time.Hour)} {
		if err := e.server.Ledger.Insert(t.Context(), ledger.Row{
			RequestID: fmt.Sprintf("sp%d", i), TS: ts, Route: upstream.RouteChat,
			Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: "completed",
			Tokens:     usage.Tokens{Input: new(int64(100)), Output: new(int64(25))},
			CostMicros: new(int64(500)),
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		query    string
		wantSpan string
		wantMS   int64
		wantLen  int
		wantSum  int64
	}{
		{"", "1h", 180_000, 20, 1},
		{"?span=", "1h", 180_000, 20, 1},
		{"?span=1h", "1h", 180_000, 20, 1},
		{"?span=6h", "6h", 600_000, 36, 2},
		{"?span=24h", "24h", 1_800_000, 48, 2},
		{"?span=7d", "7d", 10_800_000, 56, 2},
		{"?span=30d", "30d", 86_400_000, 30, 2},
	} {
		w := e.do(call{method: "GET", path: "/api/overview" + tc.query})
		if w.Code != 200 {
			t.Fatalf("%q: %d %s", tc.query, w.Code, w.Body)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatalf("%q: unmarshal raw: %v", tc.query, err)
		}
		if _, hasMin := raw["minutes"]; hasMin {
			t.Errorf("%q: raw JSON should not include removed minutes field", tc.query)
		}
		ov := decode[OverviewResponse](t, w)
		if ov.Activity.Span != tc.wantSpan || ov.Activity.BucketMS != tc.wantMS || len(ov.Activity.Buckets) != tc.wantLen {
			t.Errorf("%q: activity = (%q, %d, len=%d), want (%q, %d, len=%d)",
				tc.query, ov.Activity.Span, ov.Activity.BucketMS, len(ov.Activity.Buckets),
				tc.wantSpan, tc.wantMS, tc.wantLen)
		}
		var sum, tokSum, costSum int64
		for _, b := range ov.Activity.Buckets {
			sum += b.Attempts["local"]
			tokSum += b.TokensByUpstream["local"]
			costSum += b.CostByUpstream["local"]
		}
		if sum != tc.wantSum || tokSum != tc.wantSum*125 || costSum != tc.wantSum*500 {
			t.Errorf("%q: bucket sums = (req:%d tok:%d cost:%d), want (%d, %d, %d)",
				tc.query, sum, tokSum, costSum, tc.wantSum, tc.wantSum*125, tc.wantSum*500)
		}
	}

	for _, bad := range []string{"2h", "all", "1H", "365d"} {
		w := e.do(call{method: "GET", path: "/api/overview?span=" + bad})
		if w.Code != 400 || !strings.Contains(w.Header().Get("Content-Type"), "application/json") ||
			!strings.Contains(w.Body.String(), `"error"`) {
			t.Errorf("span=%q: %d %q %s; want 400 JSON error", bad, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
	}
}

func TestUsageSeriesAPI(t *testing.T) {
	e := newEnv(t)
	now := e.clock.Now()

	// Empty DB returns empty JSON arrays (never null) and valid buckets.
	wEmpty := e.do(call{method: "GET", path: "/api/usage/series"})
	if wEmpty.Code != 200 {
		t.Fatalf("empty /api/usage/series: %d %s", wEmpty.Code, wEmpty.Body)
	}
	if !strings.Contains(wEmpty.Body.String(), `"items":[]`) || !strings.Contains(wEmpty.Body.String(), `"flame":[]`) {
		t.Errorf("empty /api/usage/series did not encode [] arrays: %s", wEmpty.Body)
	}
	emptyRes := decode[ledger.UsageSeries](t, wEmpty)
	if emptyRes.Span != "7d" || emptyRes.By != "key" || emptyRes.BucketMS != 10_800_000 || len(emptyRes.Buckets) != 56 || emptyRes.Now.IsZero() {
		t.Errorf("empty meta = %+v", emptyRes)
	}

	// Seed an active key, a revoked key, and attempts spanning 24h/7d/30d plus a router rejection.
	k1 := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"laptop"}`)).Key
	k2 := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"old"}`)).Key
	if w := e.admin("POST", "/api/admin/keys/old/revoke", ""); w.Code != 204 {
		t.Fatalf("revoke old: %d %s", w.Code, w.Body)
	}

	for _, r := range []ledger.Row{
		{
			RequestID: "u1", TS: now.Add(-10 * time.Minute), KeyID: k1.ID, Route: upstream.RouteMessages,
			Upstream: "claude", Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed,
			Tokens: usage.Tokens{
				Input: new(int64(100)), CacheRead: new(int64(400)), CacheWrite: new(int64(20)),
				CacheWriteLong: new(int64(30)), Output: new(int64(50)), Reasoning: new(int64(25)),
			},
			CostMicros: new(int64(4000)),
		},
		{
			RequestID: "u2", TS: now.Add(-48 * time.Hour), KeyID: k2.ID, Route: upstream.RouteChat,
			Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
			Tokens: usage.Tokens{Input: new(int64(200)), Output: new(int64(50))}, CostMicros: new(int64(0)),
		},
		{
			RequestID: "u3", TS: now.Add(-15 * 24 * time.Hour), KeyID: k1.ID, Route: upstream.RouteResponses,
			Upstream: "codex", Model: "gpt-6-sol", Status: 200, Outcome: usage.Completed,
			Tokens: usage.Tokens{Input: new(int64(50)), Output: new(int64(50))},
		},
		{
			RequestID: "rej", TS: now.Add(-5 * time.Minute), KeyID: k1.ID, Route: upstream.RouteMessages,
			Model: "claude-opus-5-5", Status: 429, Outcome: ledger.Rejected, ErrorCode: "pool_saturated",
		},
	} {
		if err := e.server.Ledger.Insert(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		query     string
		wantSpan  string
		wantBy    string
		wantMS    int64
		wantLen   int
		wantItems int
		wantFlame int
	}{
		{"", "7d", "key", 10_800_000, 56, 2, 2},
		{"?span=&by=", "7d", "key", 10_800_000, 56, 2, 2},
		{"?span=24h&by=key", "24h", "key", 1_800_000, 48, 1, 1},
		{"?span=24h&by=model", "24h", "model", 1_800_000, 48, 1, 1},
		{"?span=7d&by=model", "7d", "model", 10_800_000, 56, 2, 2},
		{"?span=30d&by=key", "30d", "key", 86_400_000, 30, 2, 2},
		{"?span=30d&by=model", "30d", "model", 86_400_000, 30, 3, 3},
	} {
		w := e.do(call{method: "GET", path: "/api/usage/series" + tc.query})
		if w.Code != 200 {
			t.Fatalf("%q: %d %s", tc.query, w.Code, w.Body)
		}
		res := decode[ledger.UsageSeries](t, w)
		if res.Now.IsZero() || res.Span != tc.wantSpan || res.By != tc.wantBy ||
			res.BucketMS != tc.wantMS || len(res.Buckets) != tc.wantLen ||
			len(res.Items) != tc.wantItems || len(res.Flame) != tc.wantFlame {
			t.Errorf("%q: got span=%q by=%q ms=%d buckets=%d items=%d flame=%d; want (%q, %q, %d, %d, %d, %d)",
				tc.query, res.Span, res.By, res.BucketMS, len(res.Buckets), len(res.Items), len(res.Flame),
				tc.wantSpan, tc.wantBy, tc.wantMS, tc.wantLen, tc.wantItems, tc.wantFlame)
		}
		for _, it := range res.Items {
			if len(it.SeriesReq) != tc.wantLen || len(it.SeriesTok) != tc.wantLen || len(it.SeriesCost) != tc.wantLen {
				t.Errorf("%q item %q series lens = %d/%d/%d, want %d", tc.query, it.Key, len(it.SeriesReq), len(it.SeriesTok), len(it.SeriesCost), tc.wantLen)
			}
		}
	}

	// Verify 30d by=key details: laptop has u1 (600 tok, 4000 cost) + u3 (100 tok, unpriced); old has revoked_at > 0.
	res30 := decode[ledger.UsageSeries](t, e.do(call{method: "GET", path: "/api/usage/series?span=30d&by=key"}))
	if res30.Items[0].Key != "laptop" || res30.Items[0].Requests != 2 || res30.Items[0].CacheWrite != 50 ||
		res30.Items[0].Tokens != 700 || res30.Items[0].CostMicros != 4000 || res30.Items[0].Unpriced != 1 || res30.Items[0].RevokedAt != 0 {
		t.Errorf("30d laptop = %+v", res30.Items[0])
	}
	if res30.Items[1].Key != "old" || res30.Items[1].RevokedAt == 0 || res30.Flame[1].RevokedAt == 0 {
		t.Errorf("30d old revoked key = item:%+v flame:%+v", res30.Items[1], res30.Flame[1])
	}

	// Host check guards /api/usage/series just like /api/usage.
	req := httptest.NewRequest("GET", "/api/usage/series", nil)
	req.Host = "evil.example"
	wHost := httptest.NewRecorder()
	e.site.ServeHTTP(wHost, req)
	if wHost.Code != 421 {
		t.Errorf("bad host on /api/usage/series: %d, want 421", wHost.Code)
	}

	// Invalid query parameters return HTTP 400 JSON errors.
	for _, bad := range []string{
		"?span=1h",
		"?span=6h",
		"?span=all",
		"?span=365d",
		"?by=account",
		"?by=day",
		"?by=weather",
		"?span=bogus&by=key",
		"?span=7d&by=bogus",
	} {
		w := e.do(call{method: "GET", path: "/api/usage/series" + bad})
		if w.Code != 400 || !strings.Contains(w.Header().Get("Content-Type"), "application/json") ||
			!strings.Contains(w.Body.String(), `"error"`) {
			t.Errorf("%q: %d %q %s; want 400 JSON error", bad, w.Code, w.Header().Get("Content-Type"), w.Body)
		}
	}
}

func TestUsageHeatmapAPI(t *testing.T) {
	e := newEnv(t)
	now := e.clock.Now()

	// Empty DB returns empty [] cells array (never null) and default days=365.
	wEmpty := e.do(call{method: "GET", path: "/api/usage/heatmap"})
	if wEmpty.Code != 200 {
		t.Fatalf("empty /api/usage/heatmap: %d %s", wEmpty.Code, wEmpty.Body)
	}
	if !strings.Contains(wEmpty.Body.String(), `"cells":[]`) {
		t.Errorf("empty heatmap did not encode []: %s", wEmpty.Body)
	}
	emptyHM := decode[ledger.Heatmap](t, wEmpty)
	if emptyHM.Days != 365 || emptyHM.Now.IsZero() || emptyHM.MaxCost != 0 || emptyHM.MaxTokens != 0 {
		t.Errorf("empty heatmap = %+v", emptyHM)
	}

	k1 := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"laptop"}`)).Key
	k2 := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"ci"}`)).Key
	for _, r := range []ledger.Row{
		{
			RequestID: "h1", TS: now.Add(-10 * time.Minute), KeyID: k1.ID, Route: upstream.RouteMessages,
			Upstream: "claude", Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed,
			Tokens: usage.Tokens{Input: new(int64(100)), Output: new(int64(50))}, CostMicros: new(int64(3000)),
		},
		{
			RequestID: "h2", TS: now.Add(-20 * time.Minute), KeyID: k1.ID, Route: upstream.RouteMessages,
			Upstream: "claude", Model: "claude-opus-5-5", Status: 200, Outcome: usage.Completed,
			Tokens: usage.Tokens{Input: new(int64(20)), Output: new(int64(10))},
		},
		{
			RequestID: "h3", TS: now.AddDate(0, 0, -10), KeyID: k2.ID, Route: upstream.RouteChat,
			Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
			Tokens: usage.Tokens{Input: new(int64(500)), Output: new(int64(100))}, CostMicros: new(int64(0)),
		},
		{
			RequestID: "h-rej", TS: now.Add(-5 * time.Minute), KeyID: k1.ID, Route: upstream.RouteMessages,
			Model: "claude-opus-5-5", Status: 429, Outcome: ledger.Rejected, ErrorCode: "pool_saturated",
		},
	} {
		if err := e.server.Ledger.Insert(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}

	hm := decode[ledger.Heatmap](t, e.do(call{method: "GET", path: "/api/usage/heatmap?days=365"}))
	if hm.Days != 365 || hm.MaxCost != 3000 || hm.MaxTokens != 600 || len(hm.Cells) != 2 {
		t.Fatalf("heatmap = %+v", hm)
	}
	if hm.Cells[0].Day != "2026-11-12" || hm.Cells[0].Tokens != 600 ||
		hm.Cells[1].Day != "2026-11-22" || hm.Cells[1].Requests != 2 || hm.Cells[1].Tokens != 180 ||
		hm.Cells[1].CostMicros != 3000 || hm.Cells[1].Unpriced != 1 {
		t.Errorf("heatmap cells = %+v", hm.Cells)
	}

	// Clamping: days=3 -> 7 (excludes 10 days ago); days=999 -> 730.
	hmMin := decode[ledger.Heatmap](t, e.do(call{method: "GET", path: "/api/usage/heatmap?days=3"}))
	if hmMin.Days != 7 || len(hmMin.Cells) != 1 {
		t.Errorf("days=3 clamped = %+v", hmMin)
	}
	hmMax := decode[ledger.Heatmap](t, e.do(call{method: "GET", path: "/api/usage/heatmap?days=999"}))
	if hmMax.Days != 730 || len(hmMax.Cells) != 2 {
		t.Errorf("days=999 clamped = %+v", hmMax)
	}

	// Filter by key/model/account.
	hmCI := decode[ledger.Heatmap](t, e.do(call{method: "GET", path: "/api/usage/heatmap?key=ci&model=local/qwen3&account=local"}))
	if len(hmCI.Cells) != 1 || hmCI.Cells[0].Day != "2026-11-12" {
		t.Errorf("filtered heatmap = %+v", hmCI)
	}

	// Invalid days return 400.
	for _, bad := range []string{"?days=0", "?days=-5", "?days=abc", "?days=3.5"} {
		if w := e.do(call{method: "GET", path: "/api/usage/heatmap" + bad}); w.Code != 400 {
			t.Errorf("%q: %d %s, want 400", bad, w.Code, w.Body)
		}
	}

	// Host check guards /api/usage/heatmap.
	req := httptest.NewRequest("GET", "/api/usage/heatmap", nil)
	req.Host = "evil.example"
	wHost := httptest.NewRecorder()
	e.site.ServeHTTP(wHost, req)
	if wHost.Code != 421 {
		t.Errorf("bad host on /api/usage/heatmap: %d, want 421", wHost.Code)
	}
}

func TestFilterToWithoutFromAndInvalidRange(t *testing.T) {
	e := newEnv(t)
	now := e.clock.Now()
	// Insert an attempt 3 days ago at 10:00 UTC.
	past := now.AddDate(0, 0, -3)
	if err := e.server.Ledger.Insert(t.Context(), ledger.Row{
		RequestID: "past1", TS: past, Route: upstream.RouteChat,
		Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
		Tokens: usage.Tokens{Input: new(int64(10)), Output: new(int64(5))}, CostMicros: new(int64(0)),
	}); err != nil {
		t.Fatal(err)
	}

	// to set without from: default since (24h on /api/usage, 1h on /api/requests) is relative to to.
	to := past.Add(30 * time.Minute).Format(time.RFC3339)
	w := e.do(call{method: "GET", path: "/api/usage?to=" + to})
	if w.Code != 200 {
		t.Fatalf("usage?to=...: %d %s", w.Code, w.Body)
	}
	u := decode[UsageResponse](t, w)
	if u.Total.Requests != 1 || !u.Since.Equal(past.Add(30*time.Minute).Add(-24*time.Hour)) {
		t.Errorf("usage?to=... = since:%v until:%v total:%+v", u.Since, u.Until, u.Total)
	}

	w = e.do(call{method: "GET", path: "/api/requests?to=" + to})
	if w.Code != 200 {
		t.Fatalf("requests?to=...: %d %s", w.Code, w.Body)
	}
	reqs := decode[RequestsResponse](t, w)
	if len(reqs.Attempts) != 1 || reqs.Attempts[0].RequestID != "past1" {
		t.Errorf("requests?to=... = %+v", reqs.Attempts)
	}

	// Explicit relative duration since with to is also anchored on to.
	w = e.do(call{method: "GET", path: "/api/usage?since=6h&to=" + to})
	if w.Code != 200 {
		t.Fatalf("usage?since=6h&to=...: %d %s", w.Code, w.Body)
	}
	u6 := decode[UsageResponse](t, w)
	if !u6.Since.Equal(past.Add(30*time.Minute).Add(-6*time.Hour)) || u6.Total.Requests != 1 {
		t.Errorf("usage?since=6h&to=... = since:%v total:%+v", u6.Since, u6.Total)
	}

	// Inverted or empty ranges return HTTP 400.
	t1 := past.Format(time.RFC3339)
	t2 := past.Add(time.Hour).Format(time.RFC3339)
	for _, path := range []string{
		"/api/usage?from=" + t2 + "&to=" + t1,
		"/api/usage?from=" + t1 + "&to=" + t1,
		"/api/usage?since=today&to=" + t1,
		"/api/requests?from=" + t2 + "&to=" + t1,
		"/api/requests?from=" + now.Add(time.Hour).Format(time.RFC3339),
	} {
		if w := e.do(call{method: "GET", path: path}); w.Code != 400 {
			t.Errorf("%s: %d %s, want 400", path, w.Code, w.Body)
		}
	}
}

func TestAccountsAdminFlag(t *testing.T) {
	e := newEnv(t)

	// Unauthenticated request gets 200 with admin omitted (never 401).
	w := e.do(call{method: "GET", path: "/api/accounts"})
	if w.Code != 200 || strings.Contains(w.Body.String(), `"admin"`) {
		t.Fatalf("unauthenticated /api/accounts: %d %s", w.Code, w.Body)
	}

	// Wrong bearer token still gets 200 with admin omitted.
	w = e.do(call{method: "GET", path: "/api/accounts", header: map[string]string{"Authorization": "Bearer wrong"}})
	if w.Code != 200 || strings.Contains(w.Body.String(), `"admin"`) {
		t.Fatalf("wrong bearer /api/accounts: %d %s", w.Code, w.Body)
	}

	// Valid admin bearer token sets admin: true.
	w = e.admin("GET", "/api/accounts", "")
	if w.Code != 200 || !decode[AccountsResponse](t, w).Admin {
		t.Fatalf("admin bearer /api/accounts: %d %s", w.Code, w.Body)
	}

	// Valid admin session cookie sets admin: true; expired cookie returns admin omitted.
	loginW := e.do(call{method: "POST", path: "/api/admin/login", body: `{"password":"` + password + `"}`})
	if loginW.Code != 204 {
		t.Fatalf("login: %d %s", loginW.Code, loginW.Body)
	}
	cookie := loginW.Result().Cookies()[0]
	w = e.do(call{method: "GET", path: "/api/accounts", cookie: cookie})
	if w.Code != 200 || !decode[AccountsResponse](t, w).Admin {
		t.Fatalf("session cookie /api/accounts: %d %s", w.Code, w.Body)
	}
	e.clock.Add(sessionTTL + time.Second)
	w = e.do(call{method: "GET", path: "/api/accounts", cookie: cookie})
	if w.Code != 200 || strings.Contains(w.Body.String(), `"admin"`) {
		t.Fatalf("expired cookie /api/accounts: %d %s", w.Code, w.Body)
	}
}

func TestAdminRefreshQuotaEndpointsAndCooldown(t *testing.T) {
	e := newEnv(t)

	// Unauthenticated POST is rejected with 401.
	if w := e.do(call{method: "POST", path: "/api/admin/accounts/refresh-quota"}); w.Code != 401 {
		t.Fatalf("unauthenticated refresh-quota: %d", w.Code)
	}

	// Enroll two OAuth accounts.
	var fetches int
	used := 0.2
	e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
		fetches++
		return &upstream.Quota{
			ObservedAt: e.clock.Now(),
			Plan:       "max",
			Windows: []upstream.Window{
				{Name: "5h", Used: used, ResetsAt: e.clock.Now().Add(3 * time.Hour), Shared: true},
				{Name: "7d_fable", Used: 0.4, ResetsAt: e.clock.Now().Add(5 * 24 * time.Hour)},
			},
		}, nil
	}
	enroll := func(alias string) AdminAccount {
		t.Helper()
		l := decode[LoginResponse](t, e.admin("POST", "/api/admin/logins", `{"kind":"fake","alias":"`+alias+`"}`))
		w := e.admin("POST", "/api/admin/logins/"+l.LoginID, `{"code":"good#s1"}`)
		if w.Code != 200 {
			t.Fatalf("enroll %s: %d %s", alias, w.Code, w.Body)
		}
		return decode[AccountResponse](t, w).Account
	}
	acct1 := enroll("fake-1")
	_ = enroll("fake-2")
	fetches = 0

	// Immediate refresh-all hits 30s cooldown on both accounts (polled during enroll).
	e.clock.Add(10 * time.Second)
	w := e.admin("POST", "/api/admin/accounts/refresh-quota", `{}`)
	if w.Code != 200 {
		t.Fatalf("cooldown refresh-all: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"refreshed":[]`) || strings.Contains(w.Body.String(), `"errors"`) {
		t.Errorf("cooldown raw JSON shape: %s", w.Body)
	}
	res := decode[RefreshQuotasResponse](t, w)
	if len(res.Refreshed) != 0 || len(res.Skipped) != 2 || res.RetryAfterS != 20 || fetches != 0 {
		t.Fatalf("cooldown res = %+v, fetches = %d", res, fetches)
	}

	// Advance past 30s cooldown: both refresh cleanly.
	e.clock.Add(20 * time.Second)
	used = 0.35
	w = e.admin("POST", "/api/admin/accounts/refresh-quota", `{}`)
	if w.Code != 200 {
		t.Fatalf("refresh-all: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"skipped":[]`) || strings.Contains(w.Body.String(), `"errors"`) {
		t.Errorf("fresh raw JSON shape: %s", w.Body)
	}
	res = decode[RefreshQuotasResponse](t, w)
	if len(res.Refreshed) != 2 || len(res.Skipped) != 0 || res.RetryAfterS != 0 || fetches != 2 {
		t.Fatalf("refresh-all res = %+v, fetches = %d", res, fetches)
	}
	// Verify polled_at is serialized on /api/accounts.
	accts := decode[AccountsResponse](t, e.do(call{method: "GET", path: "/api/accounts"}))
	if accts.Accounts[0].Quota == nil || accts.Accounts[0].Quota.PolledAt.IsZero() {
		t.Fatalf("polled_at missing after refresh: %+v", accts.Accounts[0].Quota)
	}

	// Partial error returns 200 with errors map and preserves last-good quota.
	e.clock.Add(30 * time.Second)
	e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
		fetches++
		if acct.ID == acct1.Key.Account {
			return nil, upstream.StatusError(429, "rate_limit_error")
		}
		return &upstream.Quota{
			ObservedAt: e.clock.Now(),
			Windows:    []upstream.Window{{Name: "5h", Used: 0.5, Shared: true}},
		}, nil
	}
	w = e.admin("POST", "/api/admin/accounts/refresh-quota", `{}`)
	if w.Code != 200 {
		t.Fatalf("partial error refresh-all: %d %s", w.Code, w.Body)
	}
	res = decode[RefreshQuotasResponse](t, w)
	if len(res.Refreshed) != 1 || res.Refreshed[0] != "fake-2" || !strings.Contains(res.Errors["fake-1"], "429") {
		t.Fatalf("partial error res = %+v", res)
	}
	// fake-1 kept its last-good 0.35 reading.
	accts = decode[AccountsResponse](t, e.do(call{method: "GET", path: "/api/accounts"}))
	if accts.Accounts[0].Quota == nil || accts.Accounts[0].Quota.Windows[0].Used != 0.35 {
		t.Fatalf("fake-1 quota after 429 = %+v, want preserved 0.35", accts.Accounts[0].Quota)
	}

	// Per-account refresh respects 15s cooldown (200 with skipped/retry_after_s + Retry-After)
	// and refreshes after 15s.
	id1 := fmt.Sprint(acct1.Key.Account)
	beforeFetches := fetches
	e.kind.OnFetchQuota = func(acct *upstream.Account) (*upstream.Quota, error) {
		fetches++
		return &upstream.Quota{
			ObservedAt: e.clock.Now(),
			Windows:    []upstream.Window{{Name: "5h", Used: 0.6, Shared: true}},
		}, nil
	}
	e.clock.Add(5 * time.Second)
	w = e.admin("POST", "/api/admin/accounts/"+id1+"/refresh-quota", `{}`)
	if w.Code != 200 || fetches != beforeFetches {
		t.Fatalf("per-account within 15s cooldown: %d fetches=%d (before %d) %s", w.Code, fetches, beforeFetches, w.Body)
	}
	skippedResp := decode[AccountResponse](t, w)
	if !skippedResp.Skipped || skippedResp.RetryAfterS != 10 || w.Header().Get("Retry-After") != "10" {
		t.Fatalf("per-account cooldown response = %+v, Retry-After=%q", skippedResp, w.Header().Get("Retry-After"))
	}
	e.clock.Add(10 * time.Second)
	w = e.admin("POST", "/api/admin/accounts/"+id1+"/refresh-quota", `{}`)
	if w.Code != 200 || fetches != beforeFetches+1 {
		t.Fatalf("per-account after 15s cooldown: %d fetches=%d %s", w.Code, fetches, w.Body)
	}
	gotResp := decode[AccountResponse](t, w)
	if gotResp.Skipped || gotResp.RetryAfterS != 0 || w.Header().Get("Retry-After") != "" {
		t.Fatalf("per-account fresh response had cooldown metadata: %+v, Retry-After=%q", gotResp, w.Header().Get("Retry-After"))
	}
	gotAcct := gotResp.Account
	if gotAcct.Quota == nil || gotAcct.Quota.Windows[0].Used != 0.6 || !gotAcct.Quota.PolledAt.Equal(e.clock.Now()) {
		t.Fatalf("per-account refreshed quota = %+v", gotAcct.Quota)
	}

	// Explicit single-account refresh works on disabled accounts, while auth_error returns 409.
	if w := e.admin("POST", "/api/admin/accounts/"+id1+"/disable", `{}`); w.Code != 204 {
		t.Fatalf("disable: %d %s", w.Code, w.Body)
	}
	e.clock.Add(15 * time.Second)
	w = e.admin("POST", "/api/admin/accounts/"+id1+"/refresh-quota", `{}`)
	if w.Code != 200 || decode[AccountResponse](t, w).Account.State != pool.Disabled {
		t.Fatalf("disabled account single refresh: %d %s", w.Code, w.Body)
	}
	if w := e.admin("POST", "/api/admin/accounts/"+id1+"/enable", `{}`); w.Code != 204 {
		t.Fatalf("enable: %d %s", w.Code, w.Body)
	}
	e.server.Pool.MarkAuthError(acct1.Key)
	w = e.admin("POST", "/api/admin/accounts/"+id1+"/refresh-quota", `{}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("auth_error single refresh: %d %s, want 409", w.Code, w.Body)
	}
}

func TestScrubAPIAndVisibility(t *testing.T) {
	e := newEnv(t)
	e.admin("POST", "/api/admin/upstreams", `{"name":"local","base_url":"`+e.upstream.URL+`","auth":"none","formats":["chat"],"price_provider":"free"}`)

	// Unauthenticated admin scrub endpoints return 401.
	if w := e.do(call{method: "GET", path: "/api/admin/scrub/stats"}); w.Code != 401 {
		t.Fatalf("anon scrub stats: %d", w.Code)
	}
	if w := e.do(call{method: "POST", path: "/api/admin/keys/k1/scrub", body: `{"scrub":"redact"}`}); w.Code != 401 {
		t.Fatalf("anon scrub toggle: %d", w.Code)
	}

	// Create key with invalid scrub mode -> 400.
	if w := e.admin("POST", "/api/admin/keys", `{"name":"bad","scrub":"audit"}`); w.Code != 400 {
		t.Fatalf("invalid create scrub: %d %s", w.Code, w.Body)
	}

	// Create key with default scrub ("off") and one with "redact".
	kOff := decode[CreateKeyResponse](t, e.admin("POST", "/api/admin/keys", `{"name":"off-key"}`))
	if kOff.Key.Scrub != "off" {
		t.Fatalf("default scrub = %q, want off", kOff.Key.Scrub)
	}
	w := e.admin("POST", "/api/admin/keys", `{"name":"red-key","scrub":"redact"}`)
	if w.Code != 201 {
		t.Fatalf("create redact key: %d %s", w.Code, w.Body)
	}
	kRed := decode[CreateKeyResponse](t, w)
	if kRed.Key.Scrub != "redact" {
		t.Fatalf("created scrub = %q, want redact", kRed.Key.Scrub)
	}

	// Public GET /api/keys MUST NEVER serialize "scrub"; admin GET /api/admin/keys MUST include it.
	pubKeysRaw := e.do(call{method: "GET", path: "/api/keys"}).Body.String()
	if strings.Contains(pubKeysRaw, `"scrub"`) {
		t.Fatalf("public /api/keys leaked scrub field: %s", pubKeysRaw)
	}
	adminKeys := decode[AdminKeysResponse](t, e.admin("GET", "/api/admin/keys", ""))
	if len(adminKeys.Keys) != 2 || adminKeys.Keys[0].Scrub != "off" || adminKeys.Keys[1].Scrub != "redact" {
		t.Fatalf("admin keys = %+v", adminKeys.Keys)
	}

	// Send clean request, redacted request, then switch key to block and send blocked request.
	const awsSecret = "AKIA47CR2N3P5Q7R6S2T"
	if w := e.do(call{
		method: "POST", path: "/v1/chat/completions",
		body:   `{"model":"local/qwen3","messages":[{"role":"user","content":"hello"}]}`,
		header: map[string]string{"Authorization": "Bearer " + kRed.Secret},
	}); w.Code != 200 {
		t.Fatalf("clean chat: %d %s", w.Code, w.Body)
	}
	if w := e.do(call{
		method: "POST", path: "/v1/chat/completions",
		body:   `{"model":"local/qwen3","messages":[{"role":"user","content":"` + awsSecret + `"}]}`,
		header: map[string]string{"Authorization": "Bearer " + kRed.Secret},
	}); w.Code != 200 || w.Header().Get("X-Raidho-Scrubbed") != "1" {
		t.Fatalf("redacted chat: %d header=%q body=%s", w.Code, w.Header().Get("X-Raidho-Scrubbed"), w.Body)
	}

	// Toggle key to block; invalid mode -> 400; unknown key -> 404.
	if w := e.admin("POST", "/api/admin/keys/red-key/scrub", `{"scrub":"nope"}`); w.Code != 400 {
		t.Fatalf("bad scrub toggle: %d", w.Code)
	}
	if w := e.admin("POST", "/api/admin/keys/missing/scrub", `{"scrub":"block"}`); w.Code != 404 {
		t.Fatalf("missing scrub toggle: %d", w.Code)
	}
	w = e.admin("POST", "/api/admin/keys/red-key/scrub", `{"scrub":"block"}`)
	if w.Code != 200 || decode[AdminKeyResponse](t, w).Key.Scrub != "block" {
		t.Fatalf("toggle to block: %d %s", w.Code, w.Body)
	}
	if w := e.do(call{
		method: "POST", path: "/v1/chat/completions",
		body:   `{"model":"local/qwen3","messages":[{"role":"user","content":"` + awsSecret + `"}]}`,
		header: map[string]string{"Authorization": "Bearer " + kRed.Secret},
	}); w.Code != 400 || w.Header().Get("X-Should-Retry") != "false" {
		t.Fatalf("blocked chat: %d retry=%q body=%s", w.Code, w.Header().Get("X-Should-Retry"), w.Body)
	}

	// Public /api/requests?scrubbed=1 and ?scrubbed=true filter properly and NEVER leak rule names.
	for _, qs := range []string{"?since=1h&scrubbed=1", "?since=1h&scrubbed=true"} {
		rw := e.do(call{method: "GET", path: "/api/requests" + qs})
		if rw.Code != 200 {
			t.Fatalf("GET /api/requests%s: %d %s", qs, rw.Code, rw.Body)
		}
		if strings.Contains(rw.Body.String(), "aws_access_key_id") || strings.Contains(rw.Body.String(), "scrub_rules") || strings.Contains(rw.Body.String(), awsSecret) {
			t.Fatalf("public /api/requests leaked rule/secret: %s", rw.Body)
		}
		rr := decode[RequestsResponse](t, rw)
		if len(rr.Attempts) != 2 {
			t.Fatalf("/api/requests%s got %d attempts, want 2", qs, len(rr.Attempts))
		}
	}
	if w := e.do(call{method: "GET", path: "/api/requests?since=1h&scrubbed=maybe"}); w.Code != 400 {
		t.Fatalf("bad scrubbed param: %d", w.Code)
	}

	// Public /api/overview includes scrubbed_requests without rule names.
	ovW := e.do(call{method: "GET", path: "/api/overview"})
	if strings.Contains(ovW.Body.String(), "aws_access_key_id") {
		t.Fatalf("overview leaked rule name: %s", ovW.Body)
	}
	ov := decode[OverviewResponse](t, ovW)
	if ov.Today.ScrubbedRequests != 2 || ov.Month.ScrubbedRequests != 2 {
		t.Fatalf("overview scrubbed_requests = today:%d month:%d, want 2/2", ov.Today.ScrubbedRequests, ov.Month.ScrubbedRequests)
	}

	// Public /metrics has scrub action counters and NEVER rule names.
	metricsRaw := e.do(call{method: "GET", path: "/metrics"}).Body.String()
	for _, want := range []string{
		`raidho_scrub_requests_total{action="clean"} 1`,
		`raidho_scrub_requests_total{action="redact"} 1`,
		`raidho_scrub_requests_total{action="block"} 1`,
		`raidho_scrub_redactions_total{action="redact"} 1`,
		`raidho_scrub_redactions_total{action="block"} 1`,
	} {
		if !strings.Contains(metricsRaw, want) {
			t.Errorf("metrics missing %q:\n%s", want, metricsRaw)
		}
	}
	if strings.Contains(metricsRaw, "aws_access_key_id") || strings.Contains(metricsRaw, "rule=") {
		t.Fatalf("public /metrics leaked rule name:\n%s", metricsRaw)
	}

	// Public /api/live snapshot carries scrub_hits and scrub_action, NEVER rule names.
	srv := httptest.NewServer(e.site)
	defer srv.Close()
	liveReq, _ := http.NewRequestWithContext(t.Context(), "GET", srv.URL+"/api/live", nil)
	liveReq.Host = "localhost"
	liveResp, err := http.DefaultClient.Do(liveReq)
	if err != nil {
		t.Fatal(err)
	}
	defer liveResp.Body.Close()
	sc := bufio.NewScanner(liveResp.Body)
	var snapData string
	for sc.Scan() {
		if line := sc.Text(); strings.HasPrefix(line, "data: ") {
			snapData = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	if !strings.Contains(snapData, `"scrub_hits":1`) || !strings.Contains(snapData, `"scrub_action":"redact"`) || !strings.Contains(snapData, `"scrub_action":"block"`) {
		t.Fatalf("live snapshot missing scrub fields: %s", snapData)
	}
	if strings.Contains(snapData, "aws_access_key_id") || strings.Contains(snapData, awsSecret) {
		t.Fatalf("live snapshot leaked rule/secret: %s", snapData)
	}

	// Admin GET /api/admin/scrub/stats returns full counts + per-rule breakdown.
	sw := e.admin("GET", "/api/admin/scrub/stats", "")
	if sw.Code != 200 {
		t.Fatalf("admin scrub stats: %d %s", sw.Code, sw.Body)
	}
	st := decode[ScrubStatsResponse](t, sw)
	if st.TodayRequests != 2 || st.MonthRequests != 2 || st.TodayHits != 2 || st.MonthHits != 2 ||
		st.BlockedToday != 1 || st.BlockedMonth != 1 || st.RulesTotal == 0 || st.RulesEnabled == 0 ||
		len(st.ByRule) != 1 || st.ByRule[0] != (ledger.RuleStat{Rule: "aws_access_key_id", Hits: 2, Blocked: 1}) {
		t.Fatalf("admin scrub stats = %+v", st)
	}
}

func TestLiveTotals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.server.Ledger.Insert(ctx, ledger.Row{
		RequestID: "seed", TS: e.clock.Now(), Route: upstream.RouteChat,
		Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
		Tokens:     usage.Tokens{Input: new(int64(50)), Output: new(int64(10))},
		CostMicros: new(int64(1000)),
	}); err != nil {
		t.Fatal(err)
	}
	ov0 := decode[OverviewResponse](t, e.do(call{method: "GET", path: "/api/overview"}))

	srv := httptest.NewServer(e.site)
	defer srv.Close()

	reqCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, "GET", srv.URL+"/api/live", nil)
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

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
		t.Fatalf("stream ended (err=%v)", lines.Err())
		return "", ""
	}

	ev, data := next()
	if ev != "snapshot" {
		t.Fatalf("first event = %q, want snapshot", ev)
	}
	var snap LiveSnapshot
	if err := json.Unmarshal([]byte(data), &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snap.Today == nil || snap.Month == nil || snap.TotalsSeq <= 0 || snap.TotalsSeq != ov0.TotalsSeq ||
		snap.Today.Requests != 1 || snap.Today.Input != 50 || snap.Today.Output != 10 || snap.Today.CostMicros != 1000 {
		t.Fatalf("snapshot totals = %+v (overview seq=%d)", snap, ov0.TotalsSeq)
	}

	// Insert + End immediately pushes event: totals with authoritative counts.
	if err := e.server.Ledger.Insert(ctx, ledger.Row{
		RequestID: "r2", TS: e.clock.Now(), Route: upstream.RouteChat,
		Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
		Tokens:     usage.Tokens{Input: new(int64(100)), CacheRead: new(int64(300)), Output: new(int64(40))},
		CostMicros: new(int64(1500)), ScrubHits: 2, ScrubRules: map[string]int{"r": 2},
	}); err != nil {
		t.Fatal(err)
	}
	e.server.Live.End(live.Entry{RequestID: "r2", Model: "local/qwen3", Status: 200, Outcome: usage.Completed})

	if ev, _ := next(); ev != "end" {
		t.Fatalf("got %q, want end", ev)
	}
	ev, data = next()
	if ev != "totals" {
		t.Fatalf("got %q, want totals", ev)
	}
	var tot LiveTotals
	if err := json.Unmarshal([]byte(data), &tot); err != nil {
		t.Fatalf("decode totals: %v", err)
	}
	ov1 := decode[OverviewResponse](t, e.do(call{method: "GET", path: "/api/overview"}))
	if tot.TotalsSeq <= snap.TotalsSeq || tot.TotalsSeq != ov1.TotalsSeq ||
		tot.Today.Requests != 2 || tot.Today.Attempts != 2 || tot.Today.ScrubbedRequests != 1 ||
		tot.Today.Input != 150 || tot.Today.CacheRead != 300 || tot.Today.Output != 50 ||
		tot.Today.CostMicros != 2500 || tot.Month.CostMicros != 2500 {
		t.Fatalf("totals = %+v, overview = %+v", tot, ov1.Overview)
	}

	// Retry attempt on same request_id increments Attempts without double-counting Requests.
	if err := e.server.Ledger.Insert(ctx, ledger.Row{
		RequestID: "r2", TS: e.clock.Now(), Route: upstream.RouteChat,
		Upstream: "local", Model: "local/qwen3", Status: 503, Outcome: usage.Failed,
	}); err != nil {
		t.Fatal(err)
	}
	e.server.Live.End(live.Entry{RequestID: "r2", Model: "local/qwen3", Status: 503, Outcome: usage.Failed})
	if ev, _ := next(); ev != "end" {
		t.Fatalf("retry got %q, want end", ev)
	}
	ev, data = next()
	if ev != "totals" {
		t.Fatalf("retry got %q, want totals", ev)
	}
	if err := json.Unmarshal([]byte(data), &tot); err != nil {
		t.Fatalf("decode retry totals: %v", err)
	}
	if tot.Today.Requests != 2 || tot.Today.Attempts != 3 || tot.TotalsSeq <= ov1.TotalsSeq {
		t.Fatalf("retry totals = %+v", tot)
	}

	// Live.End without a ledger change skips redundant totals.
	e.server.Live.End(live.Entry{RequestID: "noop", Model: "local/qwen3", Status: 200, Outcome: usage.Completed})
	e.server.Live.Start(live.Entry{RequestID: "after-noop", Model: "local/qwen3"})
	if ev, _ := next(); ev != "end" {
		t.Fatalf("noop got %q, want end", ev)
	}
	if ev, _ := next(); ev != "start" {
		t.Fatalf("after noop end got %q, want start (no redundant totals)", ev)
	}
}

type sseEvent struct {
	name string
	data string
}

type blockingSSEWriter struct {
	mu          sync.Mutex
	header      http.Header
	buf         bytes.Buffer
	flushes     int
	pauseAt     int
	paused      chan struct{}
	release     chan struct{}
	onEvent     func(sseEvent)
	parsedBytes int
}

func newBlockingSSEWriter(pauseAt int) *blockingSSEWriter {
	return &blockingSSEWriter{
		header:  make(http.Header),
		pauseAt: pauseAt,
		paused:  make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingSSEWriter) Header() http.Header        { return w.header }
func (w *blockingSSEWriter) WriteHeader(statusCode int) {}
func (w *blockingSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *blockingSSEWriter) Flush() {
	w.mu.Lock()
	w.flushes++
	n := w.flushes
	raw := w.buf.Bytes()[w.parsedBytes:]
	chunks := bytes.Split(raw, []byte("\n\n"))
	var events []sseEvent
	if len(chunks) > 1 {
		consumed := 0
		for _, ch := range chunks[:len(chunks)-1] {
			consumed += len(ch) + 2
			var ev sseEvent
			for line := range strings.SplitSeq(string(ch), "\n") {
				switch {
				case strings.HasPrefix(line, "event: "):
					ev.name = strings.TrimPrefix(line, "event: ")
				case strings.HasPrefix(line, "data: "):
					ev.data = strings.TrimPrefix(line, "data: ")
				}
			}
			if ev.name != "" {
				events = append(events, ev)
			}
		}
		w.parsedBytes += consumed
	}
	cb := w.onEvent
	pause := n == w.pauseAt
	w.mu.Unlock()

	if cb != nil {
		for _, ev := range events {
			cb(ev)
		}
	}
	if pause {
		close(w.paused)
		<-w.release
	}
}

func (w *blockingSSEWriter) events() []sseEvent {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []sseEvent
	for chunk := range strings.SplitSeq(w.buf.String(), "\n\n") {
		var ev sseEvent
		for line := range strings.SplitSeq(chunk, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.data = strings.TrimPrefix(line, "data: ")
			}
		}
		if ev.name != "" {
			out = append(out, ev)
		}
	}
	return out
}

func TestLiveTotalsBurstCoalescing(t *testing.T) {
	runBurst := func(t *testing.T, total int) []LiveTotals {
		t.Helper()
		e := newEnv(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		snapDone := make(chan struct{})
		targetDone := make(chan struct{})
		var targetOnce sync.Once
		// Flush #1 is snapshot; Flush #2 is the first end event of the burst.
		w := newBlockingSSEWriter(2)
		w.onEvent = func(ev sseEvent) {
			if ev.name == "snapshot" {
				close(snapDone)
			}
			if ev.name == "totals" {
				var lt LiveTotals
				if json.Unmarshal([]byte(ev.data), &lt) == nil && lt.Today.Requests == int64(total) {
					targetOnce.Do(func() { close(targetDone) })
				}
			}
		}

		req := httptest.NewRequest("GET", "http://raidho.test/api/live", nil).WithContext(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.server.liveEvents(w, req)
		}()

		<-snapDone

		insertAndEnd := func(i int) {
			id := fmt.Sprintf("b-%d", i)
			if err := e.server.Ledger.Insert(context.Background(), ledger.Row{
				RequestID: id, TS: e.clock.Now(), Route: upstream.RouteChat,
				Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
				Tokens:     usage.Tokens{Input: new(int64(10)), Output: new(int64(5))},
				CostMicros: new(int64(100)),
			}); err != nil {
				t.Fatal(err)
			}
			e.server.Live.End(live.Entry{RequestID: id, Model: "local/qwen3", Status: 200, Outcome: usage.Completed})
		}

		// Trigger first end and pause liveEvents inside its Flush while queueing the rest.
		insertAndEnd(1)
		<-w.paused
		for i := 2; i <= total; i++ {
			insertAndEnd(i)
		}
		close(w.release)

		select {
		case <-targetDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for totals with %d requests", total)
		}
		cancel()
		<-done

		var totals []LiveTotals
		var ends int
		for _, ev := range w.events() {
			switch ev.name {
			case "end":
				ends++
			case "totals":
				var lt LiveTotals
				if err := json.Unmarshal([]byte(ev.data), &lt); err != nil {
					t.Fatalf("decode totals: %v", err)
				}
				totals = append(totals, lt)
			}
		}
		if ends != total {
			t.Fatalf("end events = %d, want %d", ends, total)
		}
		return totals
	}

	t.Run("coalesces_queued_ends", func(t *testing.T) {
		totals := runBurst(t, 5)
		if len(totals) != 1 {
			t.Fatalf("got %d totals events for 5-end burst, want 1 coalesced: %+v", len(totals), totals)
		}
		if totals[0].Today.Requests != 5 || totals[0].Today.Attempts != 5 || totals[0].Today.CostMicros != 500 {
			t.Fatalf("coalesced totals = %+v", totals[0])
		}
	})

	t.Run("burst_cap_prevents_starvation", func(t *testing.T) {
		e := newEnv(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		snapDone := make(chan struct{})
		firstTotals := make(chan LiveTotals, 1)
		finalTotals := make(chan LiveTotals, 1)
		w := newBlockingSSEWriter(2)
		w.onEvent = func(ev sseEvent) {
			if ev.name == "snapshot" {
				close(snapDone)
			}
			if ev.name == "totals" {
				var lt LiveTotals
				if json.Unmarshal([]byte(ev.data), &lt) == nil {
					if lt.Today.Requests == 17 {
						select {
						case firstTotals <- lt:
						default:
						}
					}
					if lt.Today.Requests == 18 {
						select {
						case finalTotals <- lt:
						default:
						}
					}
				}
			}
		}

		req := httptest.NewRequest("GET", "http://raidho.test/api/live", nil).WithContext(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.server.liveEvents(w, req)
		}()

		<-snapDone
		insertAndEnd := func(i int) {
			id := fmt.Sprintf("cap-%d", i)
			if err := e.server.Ledger.Insert(context.Background(), ledger.Row{
				RequestID: id, TS: e.clock.Now(), Route: upstream.RouteChat,
				Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
				CostMicros: new(int64(100)),
			}); err != nil {
				t.Fatal(err)
			}
			e.server.Live.End(live.Entry{RequestID: id, Model: "local/qwen3", Status: 200, Outcome: usage.Completed})
		}

		// Queue 17 ends so end #16 hits totalsBurstLimit while end #17 is still buffered.
		insertAndEnd(1)
		<-w.paused
		for i := 2; i <= 17; i++ {
			insertAndEnd(i)
		}
		close(w.release)

		var t1 LiveTotals
		select {
		case t1 = <-firstTotals:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for cap-triggered totals")
		}
		insertAndEnd(18)
		var t2 LiveTotals
		select {
		case t2 = <-finalTotals:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for post-burst totals")
		}
		cancel()
		<-done

		// First totals must arrive right after the 16th end, before the 17th end.
		endsBeforeFirstTotals := 0
		sawFirst := false
		for _, ev := range w.events() {
			if ev.name == "end" && !sawFirst {
				endsBeforeFirstTotals++
			}
			if ev.name == "totals" {
				sawFirst = true
				break
			}
		}
		if !sawFirst || endsBeforeFirstTotals != totalsBurstLimit {
			t.Fatalf("ends before first totals = %d, want %d", endsBeforeFirstTotals, totalsBurstLimit)
		}
		if t2.TotalsSeq <= t1.TotalsSeq || t2.Today.Requests != 18 || t2.Today.CostMicros != 1800 {
			t.Fatalf("t1=%+v t2=%+v", t1, t2)
		}
	})
}

func TestTimezoneResponses(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	e.server.TZ = "America/New_York"

	var mu sync.Mutex
	curNow := time.Date(2026, 1, 15, 12, 0, 0, 0, ny)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		mu.Lock()
		curNow = ts
		mu.Unlock()
	}
	e.server.Now = getNow
	e.server.Ledger = ledger.New(e.server.Store.DB(), getNow)
	e.server.liveKeepalive = 15 * time.Millisecond

	checkEndpoints := func(wantAbbr string) {
		t.Helper()
		for _, path := range []string{
			"/api/overview",
			"/api/accounts",
			"/api/models",
			"/api/keys",
			"/api/usage",
			"/api/usage/series",
			"/api/usage/heatmap",
			"/api/requests",
			"/api/prices",
		} {
			w := e.do(call{method: "GET", path: path})
			if w.Code != 200 {
				t.Fatalf("%s: status %d: %s", path, w.Code, w.Body)
			}
			m := decode[map[string]any](t, w)
			if m["tz"] != "America/New_York" || m["tz_abbr"] != wantAbbr {
				t.Errorf("%s: got tz=%v tz_abbr=%v, want America/New_York / %s", path, m["tz"], m["tz_abbr"], wantAbbr)
			}
		}
		for _, path := range []string{"/api/admin/session", "/api/admin/accounts", "/api/admin/keys"} {
			w := e.admin("GET", path, "")
			if w.Code != 200 {
				t.Fatalf("%s: status %d: %s", path, w.Code, w.Body)
			}
			m := decode[map[string]any](t, w)
			if m["tz"] != "America/New_York" || m["tz_abbr"] != wantAbbr {
				t.Errorf("%s: got tz=%v tz_abbr=%v, want America/New_York / %s", path, m["tz"], m["tz_abbr"], wantAbbr)
			}
		}
	}

	// January -> EST; July -> EDT.
	checkEndpoints("EST")
	setNow(time.Date(2026, 7, 15, 12, 0, 0, 0, ny))
	checkEndpoints("EDT")

	// /api/live snapshot, ping, and totals carry tz and tz_abbr across DST.
	setNow(time.Date(2026, 1, 15, 12, 0, 0, 0, ny))
	srv := httptest.NewServer(e.site)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/live", nil)
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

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
		t.Fatalf("stream ended (err=%v)", lines.Err())
		return "", ""
	}

	ev, data := next()
	if ev != "snapshot" {
		t.Fatalf("first event = %q, want snapshot", ev)
	}
	var snap LiveSnapshot
	if err := json.Unmarshal([]byte(data), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.TZ != "America/New_York" || snap.TZAbbr != "EST" {
		t.Fatalf("snapshot tz=%q abbr=%q, want America/New_York / EST", snap.TZ, snap.TZAbbr)
	}

	// Advance clock into July (EDT), verify ping and totals reflect EDT.
	setNow(time.Date(2026, 7, 15, 12, 0, 0, 0, ny))
	var gotPing, gotTotals bool
	if err := e.server.Ledger.Insert(context.Background(), ledger.Row{
		RequestID: "tz-live-1", TS: getNow(), Route: upstream.RouteChat,
		Upstream: "local", Model: "local/qwen3", Status: 200, Outcome: usage.Completed,
	}); err != nil {
		t.Fatal(err)
	}
	e.server.Live.End(live.Entry{RequestID: "tz-live-1", Model: "local/qwen3", Status: 200, Outcome: usage.Completed})
	for !(gotPing && gotTotals) {
		ev, data := next()
		switch ev {
		case "ping":
			var p LivePing
			if err := json.Unmarshal([]byte(data), &p); err != nil {
				t.Fatal(err)
			}
			if p.TZ != "America/New_York" || p.TZAbbr != "EDT" {
				t.Fatalf("ping tz=%q abbr=%q, want America/New_York / EDT", p.TZ, p.TZAbbr)
			}
			gotPing = true
		case "totals":
			var tot LiveTotals
			if err := json.Unmarshal([]byte(data), &tot); err != nil {
				t.Fatal(err)
			}
			if tot.TZ != "America/New_York" || tot.TZAbbr != "EDT" {
				t.Fatalf("totals tz=%q abbr=%q, want America/New_York / EDT", tot.TZ, tot.TZAbbr)
			}
			gotTotals = true
		}
	}
	cancel()
	resp.Body.Close()
	srv.Close()

	// Literal "Local" is never emitted as tz.
	e.server.TZ = "Local"
	setNow(time.Date(2026, 1, 15, 12, 0, 0, 0, time.Local))
	w := e.do(call{method: "GET", path: "/api/overview"})
	if w.Code != 200 {
		t.Fatalf("overview Local: %d", w.Code)
	}
	m := decode[map[string]any](t, w)
	if m["tz"] == "Local" {
		t.Fatalf("overview leaked literal Local tz: %v", m)
	}

	// Overview response now and tz_abbr come from OverviewSpan's headline instant.
	e.server.TZ = "America/New_York"
	winter := time.Date(2026, 1, 15, 23, 59, 59, 0, ny)
	summer := time.Date(2026, 7, 15, 12, 0, 0, 0, ny)
	e.server.Ledger = ledger.New(e.server.Store.DB(), func() time.Time { return winter })
	setNow(summer)
	w = e.do(call{method: "GET", path: "/api/overview"})
	if w.Code != 200 {
		t.Fatalf("overview consistent now: %d", w.Code)
	}
	ovNow := decode[OverviewResponse](t, w)
	if !ovNow.Now.Equal(winter) || ovNow.TZAbbr != "EST" {
		t.Fatalf("overview now=%v abbr=%q, want %v / EST", ovNow.Now, ovNow.TZAbbr, winter)
	}
}

func TestKeyColorAndDenyRulesAPI(t *testing.T) {
	e := newEnv(t)
	if w := e.do(call{method: "POST", path: "/api/admin/keys/k1/color", body: `{"color":"#d8734f"}`}); w.Code != 401 {
		t.Fatalf("unauth color: %d", w.Code)
	}
	w := e.admin("POST", "/api/admin/keys", `{"name":"pal","color":"#D8734F","allow":["*","!local/qwen3"]}`)
	if w.Code != 201 {
		t.Fatalf("create key: %d %s", w.Code, w.Body)
	}
	created := decode[CreateKeyResponse](t, w)
	if created.Key.Color != "#d8734f" || fmt.Sprint(created.Key.Allow) != "[* !local/qwen3]" {
		t.Fatalf("created = %+v", created.Key)
	}

	// Denied model gets 404.
	if w := e.do(call{
		method: "POST", path: "/v1/chat/completions",
		body:   `{"model":"local/qwen3","messages":[{"role":"user","content":"hi"}]}`,
		header: map[string]string{"Authorization": "Bearer " + created.Secret},
	}); w.Code != 404 {
		t.Fatalf("denied model got %d %s, want 404", w.Code, w.Body)
	}

	// Update color + validation.
	if w := e.admin("POST", "/api/admin/keys/pal/color", `{"color":"not-a-color"}`); w.Code != 400 {
		t.Fatalf("bad color got %d", w.Code)
	}
	if w := e.admin("POST", "/api/admin/keys/missing/color", `{"color":"#55a394"}`); w.Code != 404 {
		t.Fatalf("missing color got %d", w.Code)
	}
	w = e.admin("POST", "/api/admin/keys/pal/color", `{"color":"#5a9"}`)
	if w.Code != 200 || decode[AdminKeyResponse](t, w).Key.Color != "#55aa99" {
		t.Fatalf("set color got %d %s", w.Code, w.Body)
	}
	// Public /api/keys exposes the custom color.
	kw := e.do(call{method: "GET", path: "/api/keys"})
	keysResp := decode[KeysResponse](t, kw)
	found := false
	for _, k := range keysResp.Keys {
		if k.Name == "pal" {
			found = true
			if k.Color != "#55aa99" {
				t.Fatalf("public /api/keys color = %q, want #55aa99", k.Color)
			}
		}
	}
	if !found {
		t.Fatal("key pal missing from /api/keys")
	}
	// Reset to auto.
	w = e.admin("POST", "/api/admin/keys/pal/color", `{"color":""}`)
	if w.Code != 200 || decode[AdminKeyResponse](t, w).Key.Color != "" {
		t.Fatalf("reset color got %d %s", w.Code, w.Body)
	}
}
