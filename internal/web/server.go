package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/capture"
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
)

//go:embed assets
var assets embed.FS

type Deps struct {
	// Optional; see hostCheck.
	Hostname string
	TZ       string
	// An argon2id PHC string and the hex SHA-256 of the admin token; empty
	// disables that way in.
	AdminPasswordHash string
	AdminTokenHash    string

	Store   *store.Store
	Capture *capture.Store
	// Default prune parameters when POST /api/admin/captures/prune omits them.
	CaptureRetentionDays int
	CaptureMaxGB         float64

	Keys    *keys.Keys
	Pool    *pool.Pool
	Catalog *catalog.Catalog
	Prices  *prices.Prices
	Ledger  *ledger.Ledger
	Live    *live.Feed
	Metrics *metrics.Registry
	Scrub   *scrub.Scrubber
	Proxy   *proxy.Proxy
	// Builds static upstreams added through the admin API.
	Env upstream.Env
	Log *slog.Logger
	Now func() time.Time
}

type Server struct {
	Deps
	liveKeepalive time.Duration
	password      *phc
	tokenHash     []byte
	sessions      sessions
	throttle      throttle
	logins        logins
	bgCtx         context.Context
	bgCancel      context.CancelFunc
	bg            sync.WaitGroup
}

func New(d Deps) (*Server, error) {
	s := &Server{Deps: d}
	if d.AdminPasswordHash != "" {
		h, err := parsePHC(d.AdminPasswordHash)
		if err != nil {
			return nil, fmt.Errorf("admin password hash: %w", err)
		}
		s.password = &h
	}
	if d.AdminTokenHash != "" {
		sum, err := hex.DecodeString(strings.TrimSpace(d.AdminTokenHash))
		if err != nil || len(sum) != 32 {
			return nil, errors.New("admin token hash: want 64 hex digits of SHA-256")
		}
		s.tokenHash = sum
	}
	s.sessions.m = map[[32]byte]time.Time{}
	s.logins.m = map[string]*pendingLogin{}
	s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	return s, nil
}

func (s *Server) tzFields(now time.Time) (tz, abbr string) {
	tz = s.TZ
	if tz == "" || tz == "Local" {
		if loc := now.Location(); loc != nil {
			if name := loc.String(); name != "" && name != "Local" {
				tz = name
			}
		}
	}
	if tz == "Local" {
		tz = ""
	}
	abbr, _ = now.Zone()
	return tz, abbr
}

// Close cancels background refreshes started by admin handlers and waits for
// them to exit. Call after the HTTP server has stopped serving new handlers
// and before closing the store.
func (s *Server) Close() {
	s.bgCancel()
	s.bg.Wait()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.Proxy.Routes(mux)

	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /metrics", s.metricsText)
	static, _ := fs.Sub(assets, "assets")
	etag := assetsETag(static)
	assetsTag := strings.Trim(etag, `"`)
	mux.HandleFunc("GET /{$}", s.page(static, "index.html"))
	mux.HandleFunc("GET /admin", s.page(static, "admin.html"))
	mux.Handle("GET /assets/", s.serveAssets(static, etag))

	mux.HandleFunc("GET /api/overview", s.overview)
	mux.HandleFunc("GET /api/accounts", s.accounts)
	mux.HandleFunc("GET /api/models", s.models)
	mux.HandleFunc("GET /api/usage", s.usage)
	mux.HandleFunc("GET /api/usage/series", s.usageSeries)
	mux.HandleFunc("GET /api/usage/heatmap", s.usageHeatmap)
	mux.HandleFunc("GET /api/requests", s.requests)
	mux.HandleFunc("GET /api/keys", s.keyList)
	mux.HandleFunc("GET /api/upstreams", s.upstreamList)
	mux.HandleFunc("GET /api/prices", s.priceTable)
	mux.HandleFunc("GET /api/live", s.liveEvents)

	mux.HandleFunc("POST /api/admin/login", s.login)
	mux.HandleFunc("POST /api/admin/logout", s.logout)
	mux.HandleFunc("GET /api/admin/session", s.admin(s.session))
	mux.HandleFunc("GET /api/admin/accounts", s.admin(s.adminAccounts))
	mux.HandleFunc("GET /api/admin/keys", s.admin(s.adminKeyList))
	mux.HandleFunc("POST /api/admin/keys", s.admin(s.createKey))
	mux.HandleFunc("POST /api/admin/keys/{name}/revoke", s.admin(s.revokeKey))
	mux.HandleFunc("POST /api/admin/keys/{name}/cap", s.admin(s.capKey))
	mux.HandleFunc("POST /api/admin/keys/{name}/allow", s.admin(s.allowKey))
	mux.HandleFunc("POST /api/admin/keys/{name}/capture", s.admin(s.captureKey))
	mux.HandleFunc("POST /api/admin/keys/{name}/scrub", s.admin(s.scrubKey))
	mux.HandleFunc("POST /api/admin/keys/{name}/color", s.admin(s.colorKey))
	mux.HandleFunc("GET /api/admin/scrub/stats", s.admin(s.scrubStats))
	mux.HandleFunc("GET /api/admin/captures", s.admin(s.listCaptures))
	mux.HandleFunc("GET /api/admin/captures/stats", s.admin(s.captureStats))
	mux.HandleFunc("GET /api/admin/captures/export", s.admin(s.exportCaptures))
	mux.HandleFunc("GET /api/admin/captures/{id}", s.admin(s.getCapture))
	mux.HandleFunc("POST /api/admin/captures/prune", s.admin(s.pruneCaptures))
	mux.HandleFunc("POST /api/admin/logins", s.admin(s.startLogin))
	mux.HandleFunc("POST /api/admin/logins/{id}", s.admin(s.finishLogin))
	mux.HandleFunc("POST /api/admin/accounts/refresh-quota", s.admin(s.refreshAllQuotas))
	mux.HandleFunc("POST /api/admin/accounts/{id}/relogin", s.admin(s.relogin))
	mux.HandleFunc("POST /api/admin/accounts/{id}/alias", s.admin(s.setAlias))
	mux.HandleFunc("POST /api/admin/accounts/{id}/enable", s.admin(s.enable))
	mux.HandleFunc("POST /api/admin/accounts/{id}/disable", s.admin(s.disable))
	mux.HandleFunc("POST /api/admin/accounts/{id}/refresh-quota", s.admin(s.refreshQuota))
	mux.HandleFunc("DELETE /api/admin/accounts/{id}", s.admin(s.removeAccount))
	mux.HandleFunc("POST /api/admin/upstreams", s.admin(s.addUpstream))
	mux.HandleFunc("PUT /api/admin/upstreams/{name}", s.admin(s.editUpstream))
	mux.HandleFunc("DELETE /api/admin/upstreams/{name}", s.admin(s.removeUpstream))
	mux.HandleFunc("POST /api/admin/models/refresh", s.admin(s.refreshModels))
	mux.HandleFunc("POST /api/admin/prices/refresh", s.admin(s.refreshPrices))

	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
	}))
	tagged := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("X-Raidho-Assets", assetsTag)
		}
		mux.ServeHTTP(w, r)
	})
	h := cop.Handler(tagged)
	if s.Hostname == "" {
		return h
	}
	return s.hostCheck(h)
}

// Without a reverse proxy routing by name, a hostname guards the unauthenticated
// viewer against DNS rebinding: any other Host except localhost, 127.0.0.1 and
// ::1 gets 421.
func (s *Server) hostCheck(next http.Handler) http.Handler {
	allowed := map[string]struct{}{
		"localhost": {},
		"127.0.0.1": {},
		"::1":       {},
	}
	configured := false
	for part := range strings.SplitSeq(s.Hostname, ",") {
		if h := normalizeHost(part); h != "" {
			allowed[h] = struct{}{}
			configured = true
		}
	}
	if !configured {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := allowed[normalizeHost(r.Host)]; !ok {
			writeError(w, http.StatusMisdirectedRequest, "unknown host")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func normalizeHost(raw string) string {
	h := strings.TrimSpace(raw)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// Scripts and styles all come from /assets, so the CSP allows nothing else.
func (s *Server) page(static fs.FS, name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := fs.ReadFile(static, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-cache")
		w.Write(body)
	}
}

func (s *Server) serveAssets(static fs.FS, etag string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/assets/")
		if name == "" || strings.HasSuffix(name, "/") ||
			strings.HasSuffix(strings.ToLower(name), ".html") || !fs.ValidPath(name) {
			http.NotFound(w, r)
			return
		}
		info, err := fs.Stat(static, name)
		if err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		body, err := fs.ReadFile(static, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("ETag", etag)
		h.Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(body))
	})
}

func assetsETag(static fs.FS) string {
	sum := sha256.New()
	_ = fs.WalkDir(static, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(static, path)
		if err != nil {
			return err
		}
		sum.Write([]byte(path))
		sum.Write([]byte{0})
		sum.Write(data)
		sum.Write([]byte{0})
		return nil
	})
	return fmt.Sprintf(`"%x"`, sum.Sum(nil)[:8])
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	var ok int
	if err := s.Store.DB().QueryRowContext(ctx, "SELECT 1").Scan(&ok); err != nil {
		s.Log.Error("healthz failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) metricsText(w http.ResponseWriter, r *http.Request) {
	counts := map[[2]string]int{}
	for _, v := range s.Pool.Views() {
		counts[[2]string{v.Upstream, string(v.State)}]++
	}
	var gauges []metrics.Gauge
	for _, u := range s.Pool.Upstreams() {
		for _, st := range []pool.State{pool.Healthy, pool.Cooling, pool.AuthError, pool.Disabled} {
			gauges = append(gauges, metrics.Gauge{
				Name: "raidho_accounts", Help: "Pool accounts by upstream and state.",
				Labels: []string{"upstream", u.Name(), "state", string(st)},
				Value:  float64(counts[[2]string{u.Name(), string(st)}]),
			})
		}
	}
	gauges = append(gauges, metrics.Gauge{
		Name: "raidho_in_flight", Help: "Upstream attempts in flight.", Value: float64(s.Live.InFlight()),
	})
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.Metrics.Write(w, gauges)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeJSONNoEscape(w http.ResponseWriter, status int, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// Input is validated before the store and pool are called, so anything else
// is the server's fault. Internal errors are logged server-side and never
// returned raw to callers.
func (s *Server) writeFailure(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, pool.ErrUnknownAccount), errors.Is(err, capture.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrExists):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, capture.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, "capture store unavailable")
	default:
		s.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "request body: "+err.Error())
		return false
	}
	return true
}

func readOptionalJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Body == nil {
		return true
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		writeError(w, http.StatusBadRequest, "request body: "+err.Error())
		return false
	}
	return true
}
