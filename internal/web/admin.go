package web

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/adeci/raidho/internal/catalog"
	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/scrub"
	"github.com/adeci/raidho/internal/store"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/upstream/static"
)

type AdminAccount struct {
	Account
	Label string `json:"label"` // e-mail
}

func (s *Server) adminAccounts(w http.ResponseWriter, r *http.Request) {
	list, err := s.accountList(r)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	out := make([]AdminAccount, 0, len(list))
	for _, a := range list {
		out = append(out, AdminAccount{Account: a, Label: a.Label})
	}
	now := s.Now()
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, AdminAccountsResponse{Now: now, TZ: tz, TZAbbr: tzAbbr, Accounts: out})
}

type AdminAccountsResponse struct {
	Now      time.Time      `json:"now"`
	TZ       string         `json:"tz,omitempty"`
	TZAbbr   string         `json:"tz_abbr,omitempty"`
	Accounts []AdminAccount `json:"accounts"`
}

type AdminKey struct {
	KeyInfo
	Capture bool   `json:"capture"`
	Scrub   string `json:"scrub"`
}

func adminKey(k KeyInfo) AdminKey {
	mode := k.Key.Scrub
	if mode == "" {
		mode = string(scrub.Off)
	}
	return AdminKey{KeyInfo: k, Capture: k.Key.Capture, Scrub: mode}
}

type AdminKeysResponse struct {
	Now    time.Time  `json:"now"`
	TZ     string     `json:"tz,omitempty"`
	TZAbbr string     `json:"tz_abbr,omitempty"`
	Keys   []AdminKey `json:"keys"`
}

func (s *Server) adminKeyList(w http.ResponseWriter, r *http.Request) {
	now := s.Now()
	list, err := s.keysInfo(r.Context(), now)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	out := make([]AdminKey, 0, len(list))
	for _, k := range list {
		out = append(out, adminKey(k))
	}
	tz, tzAbbr := s.tzFields(now)
	writeJSON(w, http.StatusOK, AdminKeysResponse{Now: now, TZ: tz, TZAbbr: tzAbbr, Keys: out})
}

type CreateKeyRequest struct {
	Name string `json:"name"`
	Cap  int    `json:"inflight_cap,omitempty"` // default 16
	// Allow lists the models the key may use; empty allows every model.
	Allow   []string `json:"allow,omitempty"`
	Capture bool     `json:"capture,omitempty"`
	Scrub   string   `json:"scrub,omitempty"`
	Color   string   `json:"color,omitempty"`
}

type CreateKeyResponse struct {
	Key AdminKey `json:"key"`
	// Secret is shown this once; only its SHA-256 is stored.
	Secret string `json:"secret"`
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	var req CreateKeyRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := keys.CheckName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Cap < 0 {
		writeError(w, http.StatusBadRequest, "inflight_cap must be at least 1")
		return
	}
	if _, err := keys.ParseAllow(req.Allow); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Scrub) != "" {
		if _, err := scrub.ParseMode(req.Scrub); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	color, err := keys.ParseColor(req.Color)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	secret, key, err := s.Keys.Create(r.Context(), req.Name, req.Cap, req.Allow, req.Capture, req.Scrub, color)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin key created", "key", key.Name, "cap", key.Cap, "allow", key.Allow, "capture", key.Capture, "scrub", key.Scrub, "color", key.Color, "via", s.adminVia(r))
	writeJSON(w, http.StatusCreated, CreateKeyResponse{
		Key:    adminKey(KeyInfo{Key: key}),
		Secret: secret,
	})
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.Keys.Revoke(r.Context(), name); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin key revoked", "key", name, "via", s.adminVia(r))
	w.WriteHeader(http.StatusNoContent)
}

type CapRequest struct {
	Cap int `json:"inflight_cap"`
}

func (s *Server) capKey(w http.ResponseWriter, r *http.Request) {
	var req CapRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Cap < 1 {
		writeError(w, http.StatusBadRequest, "inflight_cap must be at least 1")
		return
	}
	name := r.PathValue("name")
	if err := s.Keys.SetCap(r.Context(), name, req.Cap); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin key cap updated", "key", name, "cap", req.Cap, "via", s.adminVia(r))
	w.WriteHeader(http.StatusNoContent)
}

type AllowRequest struct {
	Allow []string `json:"allow"`
}

func (s *Server) allowKey(w http.ResponseWriter, r *http.Request) {
	var req AllowRequest
	if !readJSON(w, r, &req) {
		return
	}
	if _, err := keys.ParseAllow(req.Allow); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := r.PathValue("name")
	if err := s.Keys.SetAllow(r.Context(), name, req.Allow); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin key allow updated", "key", name, "allow", req.Allow, "via", s.adminVia(r))
	w.WriteHeader(http.StatusNoContent)
}

type CaptureRequest struct {
	Capture bool `json:"capture"`
}

type AdminKeyResponse struct {
	Key AdminKey `json:"key"`
}

func (s *Server) captureKey(w http.ResponseWriter, r *http.Request) {
	var req CaptureRequest
	if !readJSON(w, r, &req) {
		return
	}
	name := r.PathValue("name")
	if err := s.Keys.SetCapture(r.Context(), name, req.Capture); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin key capture updated", "key", name, "capture", req.Capture, "via", s.adminVia(r))
	list, err := s.keysInfo(r.Context(), s.Now())
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	for _, k := range list {
		if k.Name == name && k.RevokedAt.IsZero() {
			writeJSON(w, http.StatusOK, AdminKeyResponse{Key: adminKey(k)})
			return
		}
	}
	writeError(w, http.StatusNotFound, fmt.Sprintf("no active key %q", name))
}

type ScrubRequest struct {
	Scrub string `json:"scrub"`
}

func (s *Server) scrubKey(w http.ResponseWriter, r *http.Request) {
	var req ScrubRequest
	if !readJSON(w, r, &req) {
		return
	}
	mode, err := scrub.ParseMode(req.Scrub)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := r.PathValue("name")
	if err := s.Keys.SetScrub(r.Context(), name, string(mode)); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin key scrub updated", "key", name, "scrub", string(mode), "via", s.adminVia(r))
	list, err := s.keysInfo(r.Context(), s.Now())
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	for _, k := range list {
		if k.Name == name && k.RevokedAt.IsZero() {
			writeJSON(w, http.StatusOK, AdminKeyResponse{Key: adminKey(k)})
			return
		}
	}
	writeError(w, http.StatusNotFound, fmt.Sprintf("no active key %q", name))
}

type ColorRequest struct {
	Color string `json:"color"`
}

func (s *Server) colorKey(w http.ResponseWriter, r *http.Request) {
	var req ColorRequest
	if !readJSON(w, r, &req) {
		return
	}
	color, err := keys.ParseColor(req.Color)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := r.PathValue("name")
	if err := s.Keys.SetColor(r.Context(), name, color); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin key color updated", "key", name, "color", color, "via", s.adminVia(r))
	list, err := s.keysInfo(r.Context(), s.Now())
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	for _, k := range list {
		if k.Name == name && k.RevokedAt.IsZero() {
			writeJSON(w, http.StatusOK, AdminKeyResponse{Key: adminKey(k)})
			return
		}
	}
	writeError(w, http.StatusNotFound, fmt.Sprintf("no active key %q", name))
}

type ScrubStatsResponse struct {
	ledger.ScrubStats
	RulesEnabled int `json:"rules_enabled"`
	RulesTotal   int `json:"rules_total"`
}

func (s *Server) scrubStats(w http.ResponseWriter, r *http.Request) {
	now := s.Now()
	st, err := s.Ledger.ScrubStats(r.Context(), ledger.StartOfDay(now), ledger.StartOfMonth(now))
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	resp := ScrubStatsResponse{ScrubStats: st}
	if s.Scrub != nil {
		rules := s.Scrub.Rules()
		resp.RulesTotal = len(rules)
		for _, rule := range rules {
			if rule.Enabled {
				resp.RulesEnabled++
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// A claude login finishes with the pasted code#state, a codex or grok one by
// waiting for device-code approval.

const loginTTL = 30 * time.Minute

type pendingLogin struct {
	kind    string
	alias   string // a new account
	account int64  // a re-login
	login   *upstream.Login
	expires time.Time
	busy    bool
}

type logins struct {
	mu sync.Mutex
	m  map[string]*pendingLogin
}

type StartLoginRequest struct {
	Kind  string `json:"kind"`  // claude | codex | grok
	Alias string `json:"alias"` // optional; default <kind>-<n>
}

type LoginResponse struct {
	LoginID string `json:"login_id"`
	Kind    string `json:"kind"`
	// The authorize page (claude) or the device verification page (codex, grok).
	URL       string    `json:"url"`
	UserCode  string    `json:"user_code,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s *Server) startLogin(w http.ResponseWriter, r *http.Request) {
	var req StartLoginRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Alias == "" {
		req.Alias = s.defaultAlias(req.Kind)
	}
	if err := checkAlias(req.Alias); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if msg := s.aliasConflict(req.Alias, 0); msg != "" {
		writeError(w, http.StatusConflict, msg)
		return
	}
	s.beginLogin(w, r, &pendingLogin{kind: req.Kind, alias: req.Alias})
}

func (s *Server) relogin(w http.ResponseWriter, r *http.Request) {
	id, ok := accountID(w, r)
	if !ok {
		return
	}
	k, err := s.Pool.AccountKey(id)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.beginLogin(w, r, &pendingLogin{kind: k.Upstream, account: id})
}

func (s *Server) beginLogin(w http.ResponseWriter, r *http.Request, p *pendingLogin) {
	kind, ok := s.Pool.OAuth(p.kind)
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("kind %q: no such OAuth kind is registered", p.kind))
		return
	}
	login, err := kind.LoginStart(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "start login: "+err.Error())
		return
	}
	now := s.Now()
	expires := login.ExpiresAt
	if expires.IsZero() {
		expires = now.Add(loginTTL)
	}
	p.login, p.expires = login, expires
	id := strings.ToLower(rand.Text())
	s.logins.mu.Lock()
	for k, old := range s.logins.m {
		if !old.expires.After(now) {
			delete(s.logins.m, k)
		}
	}
	if p.account == 0 {
		if msg := s.aliasConflictLocked(p.alias, 0); msg != "" {
			s.logins.mu.Unlock()
			writeError(w, http.StatusConflict, msg)
			return
		}
	}
	s.logins.m[id] = p
	s.logins.mu.Unlock()
	writeJSON(w, http.StatusCreated, LoginResponse{
		LoginID: id, Kind: p.kind, URL: login.URL, UserCode: login.UserCode, ExpiresAt: p.expires,
	})
}

type FinishLoginRequest struct {
	Code string `json:"code"` // claude: the pasted code#state; codex, grok: empty
}

func (s *Server) finishLogin(w http.ResponseWriter, r *http.Request) {
	var req FinishLoginRequest
	if !readJSON(w, r, &req) {
		return
	}
	id := r.PathValue("id")
	s.logins.mu.Lock()
	p := s.logins.m[id]
	if p == nil || !p.expires.After(s.Now()) {
		s.logins.mu.Unlock()
		writeError(w, http.StatusNotFound, "no such login; start again")
		return
	}
	if p.busy {
		s.logins.mu.Unlock()
		writeError(w, http.StatusConflict, "this login is already finishing")
		return
	}
	p.busy = true
	s.logins.mu.Unlock()
	defer func() {
		s.logins.mu.Lock()
		p.busy = false
		s.logins.mu.Unlock()
	}()

	kind, ok := s.Pool.OAuth(p.kind)
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("kind %q: no such OAuth kind is registered", p.kind))
		return
	}
	enrolled, err := kind.LoginFinish(r.Context(), p.login, strings.TrimSpace(req.Code))
	if err != nil {
		writeError(w, http.StatusBadGateway, "finish login: "+err.Error())
		return
	}
	// LoginFinish consumed the authorization/device code, so drop the pending
	// entry regardless of whether saving to the pool succeeds.
	s.logins.mu.Lock()
	delete(s.logins.m, id)
	s.logins.mu.Unlock()

	ctx := context.WithoutCancel(r.Context())
	var k pool.Key
	if p.account != 0 {
		if err := s.Pool.Relogin(ctx, p.account, enrolled); err != nil {
			s.writeFailure(w, r, err)
			return
		}
		k = pool.Key{Upstream: p.kind, Account: p.account}
		s.Log.Info("admin account relogin", "account", k.Account, "kind", p.kind, "via", s.adminVia(r))
	} else {
		if k, err = s.Pool.AddAccount(ctx, p.kind, p.alias, enrolled); err != nil {
			s.writeFailure(w, r, err)
			return
		}
		s.Log.Info("admin account enrolled", "account", k.Account, "kind", p.kind, "alias", p.alias, "via", s.adminVia(r))
	}
	if err := s.Pool.RefreshQuota(ctx, k); err != nil {
		s.Log.Warn("quota after login", "account", k.Account, "err", err)
	}
	if p.account == 0 {
		if err := s.Catalog.Refresh(ctx, p.kind); err != nil {
			s.Log.Warn("models after enrollment", "kind", p.kind, "err", err)
		}
	}
	s.respondAccount(w, r, k)
}

type AccountResponse struct {
	Now         time.Time    `json:"now,omitzero"`
	Account     AdminAccount `json:"account"`
	Skipped     bool         `json:"skipped,omitempty"`
	RetryAfterS int          `json:"retry_after_s,omitempty"`
}

func (s *Server) respondAccount(w http.ResponseWriter, r *http.Request, k pool.Key) {
	s.respondAccountWithMeta(w, r, k, false, 0)
}

func (s *Server) respondAccountWithMeta(w http.ResponseWriter, r *http.Request, k pool.Key, skipped bool, retryAfterS int) {
	list, err := s.accountList(r)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	for _, a := range list {
		if a.Key == k {
			writeJSON(w, http.StatusOK, AccountResponse{
				Now:         s.Now(),
				Account:     AdminAccount{Account: a, Label: a.Label},
				Skipped:     skipped,
				RetryAfterS: retryAfterS,
			})
			return
		}
	}
	writeError(w, http.StatusNotFound, "account is gone")
}

func (s *Server) defaultAlias(kind string) string {
	taken := map[string]bool{}
	for _, v := range s.Pool.Views() {
		taken[v.Alias] = true
	}
	for _, u := range s.Pool.Upstreams() {
		taken[u.Name()] = true
	}
	now := s.Now()
	s.logins.mu.Lock()
	for _, p := range s.logins.m {
		if p.account == 0 && p.expires.After(now) {
			taken[p.alias] = true
		}
	}
	s.logins.mu.Unlock()
	for n := 1; ; n++ {
		if alias := kind + "-" + strconv.Itoa(n); !taken[alias] {
			return alias
		}
	}
}

func (s *Server) aliasConflict(alias string, ignoreAccount int64) string {
	now := s.Now()
	s.logins.mu.Lock()
	defer s.logins.mu.Unlock()
	for k, old := range s.logins.m {
		if !old.expires.After(now) {
			delete(s.logins.m, k)
		}
	}
	return s.aliasConflictLocked(alias, ignoreAccount)
}

// aliasConflictLocked checks live accounts, static upstreams and unexpired
// pending logins. Caller must hold s.logins.mu.
func (s *Server) aliasConflictLocked(alias string, ignoreAccount int64) string {
	if u, ok := s.Pool.Upstream(alias); ok && u.Kind() == upstream.KindStatic {
		return fmt.Sprintf("alias %q conflicts with static upstream", alias)
	}
	for _, v := range s.Pool.Views() {
		if v.Key.Account != ignoreAccount && v.Alias == alias {
			return fmt.Sprintf("alias %q already exists", alias)
		}
	}
	for _, p := range s.logins.m {
		if p.account == 0 && p.alias == alias {
			return fmt.Sprintf("alias %q already has a login in progress", alias)
		}
	}
	return ""
}

func checkAlias(alias string) error {
	if alias == "" || len(alias) > 64 || strings.ContainsFunc(alias, unicode.IsControl) {
		return fmt.Errorf("alias %q: use 1-64 printable characters", alias)
	}
	return nil
}

func accountID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "account id: want a positive integer")
		return 0, false
	}
	return id, true
}

type AliasRequest struct {
	Alias string `json:"alias"`
}

func (s *Server) setAlias(w http.ResponseWriter, r *http.Request) {
	id, ok := accountID(w, r)
	if !ok {
		return
	}
	var req AliasRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := checkAlias(req.Alias); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if msg := s.aliasConflict(req.Alias, id); msg != "" {
		writeError(w, http.StatusConflict, msg)
		return
	}
	if err := s.Pool.SetAlias(r.Context(), id, req.Alias); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin account renamed", "account", id, "alias", req.Alias, "via", s.adminVia(r))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) enable(w http.ResponseWriter, r *http.Request) {
	s.setStatus(w, r, "enabled", s.Pool.Enable)
}

func (s *Server) disable(w http.ResponseWriter, r *http.Request) {
	s.setStatus(w, r, "disabled", s.Pool.Disable)
}

func (s *Server) setStatus(w http.ResponseWriter, r *http.Request, action string, set func(pool.Key) error) {
	id, ok := accountID(w, r)
	if !ok {
		return
	}
	k, err := s.Pool.AccountKey(id)
	if err == nil {
		err = set(k)
	}
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin account "+action, "account", id, "via", s.adminVia(r))
	w.WriteHeader(http.StatusNoContent)
}

type RefreshQuotasResponse struct {
	Refreshed   []string          `json:"refreshed"`
	Skipped     []string          `json:"skipped"`
	Errors      map[string]string `json:"errors,omitempty"`
	RetryAfterS int               `json:"retry_after_s,omitempty"`
}

func (s *Server) refreshAllQuotas(w http.ResponseWriter, r *http.Request) {
	res, err := s.Pool.RefreshAllQuotas(r.Context(), pool.ManualRefreshAllCooldown)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin accounts quota refresh",
		"refreshed", len(res.Refreshed), "skipped", len(res.Skipped), "errors", len(res.Errors), "via", s.adminVia(r))
	writeJSON(w, http.StatusOK, RefreshQuotasResponse{
		Refreshed:   res.Refreshed,
		Skipped:     res.Skipped,
		Errors:      res.Errors,
		RetryAfterS: res.RetryAfterS,
	})
}

func (s *Server) refreshQuota(w http.ResponseWriter, r *http.Request) {
	id, ok := accountID(w, r)
	if !ok {
		return
	}
	k, err := s.Pool.AccountKey(id)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	refreshed, wait, err := s.Pool.RefreshQuotaWithCooldown(r.Context(), k, pool.ManualRefreshOneCooldown)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if errors.Is(err, pool.ErrUnknownAccount) {
			s.writeFailure(w, r, err)
			return
		}
		if errors.Is(err, pool.ErrAccountAuthError) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !refreshed && wait > 0 {
		retryS := int((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(retryS))
		s.respondAccountWithMeta(w, r, k, true, retryS)
		return
	}
	s.respondAccount(w, r, k)
}

func (s *Server) removeAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := accountID(w, r)
	if !ok {
		return
	}
	k, err := s.Pool.AccountKey(id)
	if err != nil {
		s.writeFailure(w, r, err)
		return
	}
	if err := s.Pool.Remove(r.Context(), id); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	if len(s.Pool.Members(k.Upstream)) == 0 {
		if err := s.Catalog.Refresh(context.WithoutCancel(r.Context()), k.Upstream); err != nil {
			s.Log.Warn("models after account removal", "account", id, "kind", k.Upstream, "err", err)
		}
	} else {
		s.bg.Go(func() {
			if err := s.Catalog.Refresh(s.bgCtx, k.Upstream); err != nil && !errors.Is(err, context.Canceled) {
				s.Log.Warn("models after account removal", "account", id, "kind", k.Upstream, "err", err)
			}
		})
	}
	s.Log.Info("admin account removed", "account", id, "via", s.adminVia(r))
	w.WriteHeader(http.StatusNoContent)
}

// On edit, an empty APIKey keeps the stored key.
type UpstreamRequest struct {
	Name          string            `json:"name"`
	BaseURL       string            `json:"base_url"`
	Auth          string            `json:"auth"`
	APIKey        string            `json:"api_key"`
	Formats       []upstream.Format `json:"formats"`
	PriceProvider string            `json:"price_provider"`
}

type UpstreamResponse struct {
	Upstream    Upstream `json:"upstream"`
	Models      int      `json:"models"`
	ModelsError string   `json:"models_error,omitempty"`
}

func (s *Server) addUpstream(w http.ResponseWriter, r *http.Request) {
	var req UpstreamRequest
	if !readJSON(w, r, &req) {
		return
	}
	cfg := static.Config{
		Name: req.Name, BaseURL: req.BaseURL, Auth: req.Auth, APIKey: req.APIKey,
		Formats: req.Formats, PriceProvider: req.PriceProvider,
	}
	if err := cfg.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, taken := s.Pool.Upstream(cfg.Name); taken {
		writeError(w, http.StatusConflict, fmt.Sprintf("upstream %q already exists", cfg.Name))
		return
	}
	if msg := s.aliasConflict(cfg.Name, 0); msg != "" {
		writeError(w, http.StatusConflict, msg)
		return
	}
	if err := s.Store.InsertStaticUpstream(r.Context(), storeUpstream(cfg), s.Now()); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin upstream added", "upstream", cfg.Name, "base_url", cfg.BaseURL, "auth", cfg.Auth, "formats", cfg.Formats, "via", s.adminVia(r))
	s.putUpstream(w, r, cfg, http.StatusCreated)
}

// Health starts over, which is how a key rejected with 401 returns to
// rotation.
func (s *Server) editUpstream(w http.ResponseWriter, r *http.Request) {
	var req UpstreamRequest
	if !readJSON(w, r, &req) {
		return
	}
	name := r.PathValue("name")
	u, _ := s.Pool.Upstream(name)
	old, ok := u.(*static.Static)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no static upstream %q", name))
		return
	}
	cfg := static.Config{
		Name: name, BaseURL: req.BaseURL, Auth: req.Auth, APIKey: req.APIKey,
		Formats: req.Formats, PriceProvider: req.PriceProvider,
	}
	if cfg.APIKey == "" {
		cfg.APIKey = old.Config().APIKey
	}
	if err := cfg.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.Store.UpdateStaticUpstream(r.Context(), storeUpstream(cfg)); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Log.Info("admin upstream updated", "upstream", cfg.Name, "base_url", cfg.BaseURL, "auth", cfg.Auth, "formats", cfg.Formats, "via", s.adminVia(r))
	s.putUpstream(w, r, cfg, http.StatusOK)
}

func (s *Server) putUpstream(w http.ResponseWriter, r *http.Request, cfg static.Config, status int) {
	provider := strings.ToLower(strings.TrimSpace(cfg.PriceProvider))
	needPrices := provider != "" && provider != upstream.PriceFree && !s.Prices.HasProvider(provider)
	s.Pool.PutStatic(static.New(cfg, s.Env))
	resp := UpstreamResponse{Upstream: upstreamInfo(cfg)}
	ctx := context.WithoutCancel(r.Context())
	if err := s.Catalog.Refresh(ctx, cfg.Name); err != nil {
		resp.ModelsError = err.Error()
	}
	repriced := false
	if needPrices {
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if _, err := s.RefreshPrices(pctx); err != nil {
			s.Log.Warn("prices after upstream update", "upstream", cfg.Name, "provider", provider, "err", err)
		} else {
			repriced = true
		}
		cancel()
	}
	if !repriced {
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if _, err := s.Ledger.Reprice(rctx, s.Proxy.Cost); err != nil {
			s.Log.Warn("reprice after upstream update", "upstream", cfg.Name, "err", err)
		}
		cancel()
	}
	for _, st := range s.Catalog.Status() {
		if st.Upstream == cfg.Name {
			resp.Models = st.Models
		}
	}
	writeJSON(w, status, resp)
}

func (s *Server) removeUpstream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if u, ok := s.Pool.Upstream(name); !ok || u.Kind() != upstream.KindStatic {
		writeError(w, http.StatusNotFound, fmt.Sprintf("no static upstream %q", name))
		return
	}
	if err := s.Store.DeleteStaticUpstream(r.Context(), name); err != nil {
		s.writeFailure(w, r, err)
		return
	}
	s.Pool.RemoveStatic(name)
	s.Catalog.Forget(name)
	s.Metrics.ForgetUpstream(name)
	s.Log.Info("admin upstream removed", "upstream", name, "via", s.adminVia(r))
	w.WriteHeader(http.StatusNoContent)
}

func storeUpstream(c static.Config) store.StaticUpstream {
	formats := make([]string, len(c.Formats))
	for i, f := range c.Formats {
		formats[i] = string(f)
	}
	return store.StaticUpstream{
		Name: c.Name, BaseURL: c.BaseURL, Auth: c.Auth, APIKey: c.APIKey,
		Formats: formats, PriceProvider: c.PriceProvider,
	}
}

type RefreshModelsResponse struct {
	Now     time.Time        `json:"now,omitzero"`
	Catalog []catalog.Status `json:"catalog"`
	Error   string           `json:"error,omitempty"`
}

func (s *Server) refreshModels(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context())
	resp := RefreshModelsResponse{Now: s.Now()}
	if err := s.Catalog.Refresh(ctx); err != nil {
		resp.Error = err.Error()
	}
	resp.Catalog = s.Catalog.Status()
	writeJSON(w, http.StatusOK, resp)
}

type RefreshPricesResponse struct {
	Now      time.Time     `json:"now,omitzero"`
	Status   prices.Status `json:"status"`
	Repriced int64         `json:"repriced"`
	Error    string        `json:"error,omitempty"`
}

func (s *Server) refreshPrices(w http.ResponseWriter, r *http.Request) {
	n, err := s.RefreshPrices(context.WithoutCancel(r.Context()))
	resp := RefreshPricesResponse{Now: s.Now(), Status: s.Prices.Status(), Repriced: n}
	if err != nil {
		resp.Error = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) RefreshPrices(ctx context.Context) (int64, error) {
	if err := s.Prices.Refresh(ctx, s.Catalog.PriceProviders()); err != nil {
		return 0, err
	}
	n, err := s.Ledger.Reprice(ctx, s.Proxy.Cost)
	if err != nil {
		s.Log.Error("reprice ledger", "err", err)
	}
	return n, err
}
