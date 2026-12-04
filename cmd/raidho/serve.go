package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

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
	"github.com/adeci/raidho/internal/upstream/claude"
	"github.com/adeci/raidho/internal/upstream/codex"
	"github.com/adeci/raidho/internal/upstream/grok"
	"github.com/adeci/raidho/internal/upstream/static"
	"github.com/adeci/raidho/internal/web"
)

const shutdownGrace = time.Minute

type config struct {
	listen               string
	hostname             string
	stateDir             string
	retentionDays        int
	captureRetentionDays int
	captureMaxGB         float64
	scrubConfig          string
	tz                   string
	tzLoc                *time.Location
	tzWarn               string

	adminPasswordHash string
	adminTokenHash    string
	scrubHMACKey      []byte
	claudeAPIURL      string
	claudeAuthURL     string
	codexAPIURL       string
	codexAuthURL      string
	grokAPIURL        string
	grokAuthURL       string
	modelsDevURL      string
}

func parseConfig(args []string) (config, error) {
	return parseConfigEnv(args, os.Getenv)
}

func parseConfigEnv(args []string, getenv func(string) string) (config, error) {
	envOr := func(name, fallback string) string {
		if v := getenv(name); v != "" {
			return v
		}
		return fallback
	}
	retention := 730
	if v := getenv("RAIDHO_RETENTION_DAYS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return config{}, fmt.Errorf("RAIDHO_RETENTION_DAYS=%q: want a number of days", v)
		}
		retention = n
	}
	captureRetention := 90
	if v := getenv("RAIDHO_CAPTURE_RETENTION_DAYS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return config{}, fmt.Errorf("RAIDHO_CAPTURE_RETENTION_DAYS=%q: want a number of days", v)
		}
		captureRetention = n
	}
	captureMaxGB := 0.0
	if v := getenv("RAIDHO_CAPTURE_MAX_GB"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return config{}, fmt.Errorf("RAIDHO_CAPTURE_MAX_GB=%q: want a number of GiB", v)
		}
		captureMaxGB = f
	}
	var c config
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.StringVar(&c.listen, "listen", envOr("RAIDHO_LISTEN", "127.0.0.1:8484"),
		"address to listen on (env RAIDHO_LISTEN)")
	fs.StringVar(&c.hostname, "hostname", getenv("RAIDHO_HOSTNAME"),
		"if set, refuse requests for any other host except localhost, 127.0.0.1 and ::1; unset accepts any (env RAIDHO_HOSTNAME)")
	fs.StringVar(&c.stateDir, "state-dir", envOr("RAIDHO_STATE_DIR", defaultStateDir(getenv)),
		"directory holding router.db, captures.db and scrub.key (env RAIDHO_STATE_DIR)")
	fs.IntVar(&c.retentionDays, "retention-days", retention,
		"days of ledger rows to keep (env RAIDHO_RETENTION_DAYS)")
	fs.IntVar(&c.captureRetentionDays, "capture-retention-days", captureRetention,
		"days of captured payloads to keep; 0 disables age expiry (env RAIDHO_CAPTURE_RETENTION_DAYS)")
	fs.Float64Var(&c.captureMaxGB, "capture-max-gb", captureMaxGB,
		"maximum live size of captures.db in GiB; 0 is unlimited (env RAIDHO_CAPTURE_MAX_GB)")
	fs.StringVar(&c.scrubConfig, "scrub-config", getenv("RAIDHO_SCRUB_CONFIG"),
		"optional JSON config file for outbound secret scrubbing (env RAIDHO_SCRUB_CONFIG)")
	var rawTZ string
	fs.StringVar(&rawTZ, "tz", getenv("RAIDHO_TZ"),
		"IANA timezone for daily/monthly boundaries and dashboard timestamps (env RAIDHO_TZ)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: raidho serve [flags]\n\nRuns the router. Flags:")
		fs.PrintDefaults()
		fmt.Fprintln(fs.Output(), `
Environment only:
  RAIDHO_ADMIN_PASSWORD_HASH       argon2id PHC string of the admin password (raidho hash-password)
  RAIDHO_ADMIN_PASSWORD_HASH_FILE  file containing the admin password hash (or $CREDENTIALS_DIRECTORY/admin_password_hash)
  RAIDHO_ADMIN_TOKEN_HASH          hex SHA-256 of the CLI's admin token
  RAIDHO_ADMIN_TOKEN_HASH_FILE     file containing the admin token hash (or $CREDENTIALS_DIRECTORY/admin_token_hash)
  RAIDHO_SCRUB_HMAC_KEY            64 hex chars overriding <state-dir>/scrub.key
  RAIDHO_SCRUB_HMAC_KEY_FILE       file with 32 raw bytes or 64 hex chars (or $CREDENTIALS_DIRECTORY/scrub_hmac_key)
  RAIDHO_CLAUDE_API_URL, RAIDHO_CLAUDE_AUTH_URL,
  RAIDHO_CODEX_API_URL, RAIDHO_CODEX_AUTH_URL,
  RAIDHO_GROK_API_URL, RAIDHO_GROK_AUTH_URL,
  RAIDHO_MODELS_DEV_URL            upstream overrides for tests`)
	}
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if c.retentionDays < 1 {
		return config{}, errors.New("retention must be at least one day")
	}
	if c.captureRetentionDays < 0 {
		return config{}, errors.New("capture-retention-days must be non-negative")
	}
	if c.captureMaxGB < 0 || math.IsNaN(c.captureMaxGB) || math.IsInf(c.captureMaxGB, 0) || c.captureMaxGB*(1<<30) >= float64(math.MaxInt64) {
		return config{}, errors.New("capture-max-gb must be non-negative")
	}
	var err error
	if c.tz, c.tzLoc, c.tzWarn, err = resolveTimezone(rawTZ, getenv("TZ"), os.Readlink, os.ReadFile); err != nil {
		return config{}, err
	}
	if c.adminPasswordHash, err = loadSecret(getenv, "RAIDHO_ADMIN_PASSWORD_HASH", "admin_password_hash"); err != nil {
		return config{}, err
	}
	if c.adminTokenHash, err = loadSecret(getenv, "RAIDHO_ADMIN_TOKEN_HASH", "admin_token_hash"); err != nil {
		return config{}, err
	}
	if c.scrubHMACKey, err = loadScrubHMACKey(getenv); err != nil {
		return config{}, err
	}
	c.claudeAPIURL = getenv("RAIDHO_CLAUDE_API_URL")
	c.claudeAuthURL = getenv("RAIDHO_CLAUDE_AUTH_URL")
	c.codexAPIURL = getenv("RAIDHO_CODEX_API_URL")
	c.codexAuthURL = getenv("RAIDHO_CODEX_AUTH_URL")
	c.grokAPIURL = getenv("RAIDHO_GROK_API_URL")
	c.grokAuthURL = getenv("RAIDHO_GROK_AUTH_URL")
	c.modelsDevURL = envOr("RAIDHO_MODELS_DEV_URL", prices.DefaultURL)
	return c, nil
}

// loadSecret resolves a secret from envName, else from the path in
// envName+"_FILE", else from $CREDENTIALS_DIRECTORY/credName (systemd
// LoadCredential).
func loadSecret(getenv func(string) string, envName, credName string) (string, error) {
	if v := strings.TrimSpace(getenv(envName)); v != "" {
		return v, nil
	}
	if path := strings.TrimSpace(getenv(envName + "_FILE")); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", envName+"_FILE", err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", fmt.Errorf("%s: empty file", envName+"_FILE")
		}
		return v, nil
	}
	if dir := strings.TrimSpace(getenv("CREDENTIALS_DIRECTORY")); dir != "" {
		b, err := os.ReadFile(filepath.Join(dir, credName))
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("credential %s: %w", credName, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", fmt.Errorf("credential %s: empty file", credName)
		}
		return v, nil
	}
	return "", nil
}

// loadScrubHMACKey requires 64 hex chars from RAIDHO_SCRUB_HMAC_KEY so a 32-char
// passphrase cannot be silently accepted; *_FILE and LoadCredential also accept
// 32 raw bytes.
func loadScrubHMACKey(getenv func(string) string) ([]byte, error) {
	if v := strings.TrimSpace(getenv("RAIDHO_SCRUB_HMAC_KEY")); v != "" {
		if len(v) != 64 {
			return nil, errors.New("RAIDHO_SCRUB_HMAC_KEY: want 64 hex chars (32 bytes)")
		}
		if _, err := hex.DecodeString(v); err != nil {
			return nil, fmt.Errorf("RAIDHO_SCRUB_HMAC_KEY: invalid hex: %w", err)
		}
		return []byte(v), nil
	}
	if path := strings.TrimSpace(getenv("RAIDHO_SCRUB_HMAC_KEY_FILE")); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("RAIDHO_SCRUB_HMAC_KEY_FILE: %w", err)
		}
		if len(b) == 0 {
			return nil, errors.New("RAIDHO_SCRUB_HMAC_KEY_FILE: empty file")
		}
		return b, nil
	}
	if dir := strings.TrimSpace(getenv("CREDENTIALS_DIRECTORY")); dir != "" {
		b, err := os.ReadFile(filepath.Join(dir, "scrub_hmac_key"))
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("credential scrub_hmac_key: %w", err)
		}
		if len(b) == 0 {
			return nil, errors.New("credential scrub_hmac_key: empty file")
		}
		return b, nil
	}
	return nil, nil
}

func defaultStateDir(getenv func(string) string) string {
	if dir := getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "raidho")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "raidho-state"
	}
	return filepath.Join(home, ".local", "state", "raidho")
}

func canonicalTZ(loc *time.Location) string {
	if loc == nil {
		return ""
	}
	name := loc.String()
	if name == "" || name == "Local" {
		return ""
	}
	return name
}

func zoneFromPath(p string) string {
	const marker = "zoneinfo/"
	idx := strings.LastIndex(p, marker)
	if idx < 0 {
		return ""
	}
	z := p[idx+len(marker):]
	z = strings.TrimPrefix(z, "posix/")
	z = strings.TrimPrefix(z, "right/")
	return strings.Trim(z, "/")
}

func resolveTimezone(
	explicit, envTZ string,
	readlink func(string) (string, error),
	readFile func(string) ([]byte, error),
) (string, *time.Location, string, error) {
	if raw := strings.TrimSpace(explicit); raw != "" {
		loc, err := time.LoadLocation(raw)
		if err != nil {
			return "", nil, "", fmt.Errorf("tz %q: %w", raw, err)
		}
		return canonicalTZ(loc), loc, "", nil
	}
	var warn string
	if raw := strings.TrimSpace(envTZ); raw != "" {
		cand := strings.TrimPrefix(raw, ":")
		if z := zoneFromPath(cand); z != "" {
			cand = z
		}
		if cand == "" {
			warn = fmt.Sprintf("ignoring invalid TZ=%q", raw)
		} else if cand != "Local" {
			if loc, err := time.LoadLocation(cand); err == nil {
				return canonicalTZ(loc), loc, "", nil
			} else {
				warn = fmt.Sprintf("ignoring invalid TZ=%q: %v", raw, err)
			}
		}
	}
	if readlink != nil {
		if link, err := readlink("/etc/localtime"); err == nil {
			if z := zoneFromPath(link); z != "" && z != "Local" {
				if loc, err := time.LoadLocation(z); err == nil {
					return canonicalTZ(loc), loc, warn, nil
				}
			}
		}
	}
	if readFile != nil {
		if b, err := readFile("/etc/timezone"); err == nil {
			if z := strings.TrimSpace(string(b)); z != "" && z != "Local" {
				if loc, err := time.LoadLocation(z); err == nil {
					return canonicalTZ(loc), loc, warn, nil
				}
			}
		}
	}
	return canonicalTZ(time.Local), time.Local, warn, nil
}

func serve(ctx context.Context, args []string) error {
	cfg, err := parseConfig(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	loc := cfg.tzLoc
	if loc == nil {
		loc = time.Local
	}
	time.Local = loc
	now := func() time.Time { return time.Now().In(loc) }
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if cfg.tzWarn != "" {
		log.Warn(cfg.tzWarn, "fallback_tz", cfg.tz)
	}
	if err := os.MkdirAll(cfg.stateDir, 0o700); err != nil {
		return fmt.Errorf("state dir: %w", err)
	}
	st, err := store.Open(ctx, filepath.Join(cfg.stateDir, "router.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	reg := metrics.New()
	capStore, err := capture.Open(ctx, filepath.Join(cfg.stateDir, "captures.db"), capture.Options{
		Log:    log,
		Now:    now,
		OnDrop: reg.CaptureDropped,
	})
	if err != nil {
		return err
	}
	defer capStore.Close()
	proxyClient := upstreamClient()
	ctrlClient := controlClient()
	env := upstream.Env{Client: ctrlClient, Now: now, Log: log, Drift: reg.Drift}
	pl, err := pool.New(ctx, st, reg, log, now,
		claude.New(env, cfg.claudeAPIURL, cfg.claudeAuthURL),
		codex.New(env, cfg.codexAPIURL, cfg.codexAuthURL),
		grok.New(env, cfg.grokAPIURL, cfg.grokAuthURL),
	)
	if err != nil {
		return err
	}
	statics, err := st.StaticUpstreams(ctx)
	if err != nil {
		return err
	}
	for _, s := range statics {
		c := static.Config{Name: s.Name, BaseURL: s.BaseURL, Auth: s.Auth, APIKey: s.APIKey, PriceProvider: s.PriceProvider}
		for _, f := range s.Formats {
			c.Formats = append(c.Formats, upstream.Format(f))
		}
		if err := c.Validate(); err != nil {
			log.Error("stored static upstream left out", "upstream", s.Name, "err", err)
			continue
		}
		pl.PutStatic(static.New(c, env))
	}
	pr, err := prices.New(ctx, st, ctrlClient, cfg.modelsDevURL, reg, now)
	if err != nil {
		return err
	}
	cat, err := catalog.New(ctx, st, pl, pr, reg, log, now)
	if err != nil {
		return err
	}
	ks, err := keys.New(ctx, st, now)
	if err != nil {
		return err
	}
	led := ledger.New(st.DB(), now)
	feed := live.New(now)
	seedLiveFeed(ctx, log, led, feed)
	var scrubCfg scrub.Config
	if cfg.scrubConfig != "" {
		scrubCfg, err = scrub.LoadConfig(cfg.scrubConfig)
		if err != nil {
			return err
		}
	}
	scrubKey, err := scrub.LoadOrCreateKey(filepath.Join(cfg.stateDir, "scrub.key"), cfg.scrubHMACKey)
	if err != nil {
		return err
	}
	scrubber, err := scrub.New(scrubKey, scrubCfg)
	if err != nil {
		return err
	}
	px := proxy.New(proxy.Deps{
		Pool: pl, Catalog: cat, Ledger: led, Live: feed, Keys: ks, Metrics: reg,
		Capture: capStore, Scrub: scrubber, Client: proxyClient, Log: log, Now: now,
	})
	site, err := web.New(web.Deps{
		Hostname: cfg.hostname, TZ: cfg.tz, AdminPasswordHash: cfg.adminPasswordHash, AdminTokenHash: cfg.adminTokenHash,
		Store: st, Capture: capStore, CaptureRetentionDays: cfg.captureRetentionDays, CaptureMaxGB: cfg.captureMaxGB,
		Keys: ks, Pool: pl, Catalog: cat, Prices: pr, Ledger: led, Live: feed, Metrics: reg, Scrub: scrubber,
		Proxy: px, Env: env, Log: log, Now: now,
	})
	if err != nil {
		return err
	}
	if cfg.adminPasswordHash == "" && cfg.adminTokenHash == "" {
		log.Warn("admin disabled: set RAIDHO_ADMIN_PASSWORD_HASH or RAIDHO_ADMIN_TOKEN_HASH")
	}

	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}

	var closeFeedOnce sync.Once
	closeFeed := func() { closeFeedOnce.Do(feed.Close) }

	loopCtx, stopLoops := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Go(func() { refreshLoop(loopCtx, log, cat, pr, led, px.Cost) })
	loops.Go(func() {
		upkeepLoop(loopCtx, log, st, capStore, pl, led, cfg.retentionDays, cfg.captureRetentionDays, cfg.captureMaxGB, now)
	})
	// The store must outlive active handlers, background loops, and pending
	// pool state writes (one may be committing a rotated refresh token).
	defer func() {
		closeFeed()
		stopLoops()
		loops.Wait()
		site.Close()
		pl.Wait()
	}()
	log.Info("listening", "addr", ln.Addr().String(), "hostname", cfg.hostname, "state_dir", cfg.stateDir, "tz", cfg.tz)

	err = runServer(ctx, log, ln, site.Handler(), func() {
		stopLoops()
		closeFeed()
	}, shutdownGrace)
	if err != nil {
		return err
	}
	log.Info("stopped")
	return nil
}

// runServer serves until ln fails or ctx ends. On ctx cancellation it runs
// onShutdown (to unblock long-lived SSE listeners) and drains active requests
// for up to grace without canceling their contexts; only if the drain times
// out does it cancel request contexts and force-close connections.
func runServer(ctx context.Context, log *slog.Logger, ln net.Listener, h http.Handler, onShutdown func(), grace time.Duration) error {
	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()

	var handlers sync.WaitGroup
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		h.ServeHTTP(w, r)
	})
	srv := &http.Server{
		Handler:           wrapped,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	if onShutdown != nil {
		onShutdown()
	}
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), grace)
	defer cancelDrain()
	if err := srv.Shutdown(drainCtx); err != nil {
		log.Warn("shutdown drain timed out; closing active requests", "err", err)
		cancelReqs()
		srv.Close()
		waitGroupTimeout(&handlers, 5*time.Second)
	} else {
		handlers.Wait()
	}
	<-errc
	return nil
}

func waitGroupTimeout(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// upstreamClient is used strictly for proxied LLM traffic: responses pass
// through exactly as sent, with no redirects and no transparent gzip.
func upstreamClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// controlClient is used for the router's own JSON fetches (models.dev, model
// lists, OAuth token and quota endpoints): compression and redirects stay on,
// with auth headers stripped on cross-host or cross-scheme redirects.
func controlClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       90 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if len(via) > 0 && (req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme) {
				req.Header.Del("Authorization")
				req.Header.Del("X-Api-Key")
			}
			return nil
		},
	}
}

func refreshLoop(ctx context.Context, log *slog.Logger, cat *catalog.Catalog, pr *prices.Prices, led *ledger.Ledger, cost ledger.CostFunc) {
	models := func() {
		if err := cat.Refresh(ctx); err != nil {
			log.Warn("model refresh", "err", err)
		}
	}
	pricing := func() {
		if err := pr.Refresh(ctx, cat.PriceProviders()); err != nil {
			log.Warn("price refresh", "err", err)
			return
		}
		if n, err := led.Reprice(ctx, cost); err != nil {
			log.Error("reprice ledger", "err", err)
		} else if n > 0 {
			log.Info("repriced ledger", "rows", n)
		}
	}
	models()
	if ctx.Err() != nil {
		return
	}
	pricing()
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	ticks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			ticks++
			models()
			if ctx.Err() != nil {
				return
			}
			if ticks%6 == 0 {
				pricing()
			}
		}
	}
}

func upkeepLoop(
	ctx context.Context,
	log *slog.Logger,
	st *store.Store,
	capStore *capture.Store,
	pl *pool.Pool,
	led *ledger.Ledger,
	retentionDays, capRetentionDays int,
	capMaxGB float64,
	now func() time.Time,
) {
	prune := func() {
		n, err := st.Prune(ctx, now().AddDate(0, 0, -retentionDays))
		if err != nil {
			log.Error("prune ledger", "err", err)
		} else if n > 0 {
			if led != nil {
				led.Invalidate()
			}
			log.Info("pruned ledger", "rows", n)
		}
		if capStore != nil && (capRetentionDays > 0 || capMaxGB > 0) {
			var olderThan time.Time
			if capRetentionDays > 0 {
				olderThan = now().AddDate(0, 0, -capRetentionDays)
			}
			var maxBytes int64
			if capMaxGB > 0 {
				maxBytes = int64(capMaxGB * (1 << 30))
			}
			res, err := capStore.Prune(ctx, olderThan, maxBytes)
			if err != nil {
				if ctx.Err() == nil {
					log.Error("prune captures", "err", err)
				}
			} else if res.CapturesDeleted > 0 || res.BlobsDeleted > 0 {
				log.Info("pruned captures",
					"captures", res.CapturesDeleted, "blobs", res.BlobsDeleted,
					"bytes_before", res.BytesBefore, "bytes_after", res.BytesAfter)
			}
		}
	}
	prune()
	if ctx.Err() != nil {
		return
	}
	pl.PollQuotas(ctx)
	lastPrune := now()
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-minute.C:
			pl.PollQuotas(ctx)
			pl.Sweep()
			if now().Sub(lastPrune) >= 24*time.Hour {
				prune()
				lastPrune = now()
			}
		}
	}
}

func seedLiveFeed(ctx context.Context, log *slog.Logger, led *ledger.Ledger, feed *live.Feed) {
	attempts, err := led.Attempts(ctx, ledger.Filter{Since: time.Unix(0, 0)}, 0, live.RecentSize)
	if err != nil {
		log.Warn("seed live feed", "err", err)
		return
	}
	if len(attempts) == 0 {
		return
	}
	slices.Reverse(attempts)
	entries := make([]live.Entry, 0, len(attempts))
	for _, a := range attempts {
		action := ""
		if a.ScrubHits > 0 {
			if a.ErrorCode == "secret_blocked" {
				action = "block"
			} else {
				action = "redact"
			}
		}
		entries = append(entries, live.Entry{
			RequestID:   a.RequestID,
			TS:          a.TS,
			Key:         a.Key,
			Route:       a.Route,
			Model:       a.Model,
			Upstream:    a.Upstream,
			Account:     a.Account,
			Sticky:      a.Sticky,
			TTFTMS:      a.TTFT,
			Status:      a.Status,
			Outcome:     a.Outcome,
			ErrorCode:   a.ErrorCode,
			DurationMS:  a.Duration,
			Tokens:      a.Tokens,
			CostMicros:  a.CostMicros,
			ScrubHits:   a.ScrubHits,
			ScrubAction: action,
		})
	}
	feed.Seed(entries)
}
