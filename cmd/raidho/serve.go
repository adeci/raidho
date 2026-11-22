package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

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
	"github.com/adeci/raidho/internal/upstream/claude"
	"github.com/adeci/raidho/internal/upstream/codex"
	"github.com/adeci/raidho/internal/upstream/grok"
	"github.com/adeci/raidho/internal/upstream/static"
	"github.com/adeci/raidho/internal/web"
)

type config struct {
	listen        string
	hostname      string
	stateDir      string
	retentionDays int

	adminPasswordHash string
	adminTokenHash    string
	claudeAPIURL      string
	claudeAuthURL     string
	codexAPIURL       string
	codexAuthURL      string
	grokAPIURL        string
	grokAuthURL       string
	modelsDevURL      string
}

func parseConfig(args []string) (config, error) {
	retention := 730
	if v := os.Getenv("RAIDHO_RETENTION_DAYS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return config{}, fmt.Errorf("RAIDHO_RETENTION_DAYS=%q: want a number of days", v)
		}
		retention = n
	}
	var c config
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.StringVar(&c.listen, "listen", envOr("RAIDHO_LISTEN", "127.0.0.1:8484"),
		"address to listen on (env RAIDHO_LISTEN)")
	fs.StringVar(&c.hostname, "hostname", os.Getenv("RAIDHO_HOSTNAME"),
		"if set, refuse requests for any other host except localhost and 127.0.0.1; unset accepts any (env RAIDHO_HOSTNAME)")
	fs.StringVar(&c.stateDir, "state-dir", envOr("RAIDHO_STATE_DIR", defaultStateDir()),
		"directory holding router.db (env RAIDHO_STATE_DIR)")
	fs.IntVar(&c.retentionDays, "retention-days", retention,
		"days of ledger rows to keep (env RAIDHO_RETENTION_DAYS)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: raidho serve [flags]\n\nRuns the router. Flags:")
		fs.PrintDefaults()
		fmt.Fprintln(fs.Output(), `
Environment only:
  RAIDHO_ADMIN_PASSWORD_HASH  argon2id PHC string of the admin password (raidho hash-password)
  RAIDHO_ADMIN_TOKEN_HASH     hex SHA-256 of the CLI's admin token
  RAIDHO_CLAUDE_API_URL, RAIDHO_CLAUDE_AUTH_URL,
  RAIDHO_CODEX_API_URL, RAIDHO_CODEX_AUTH_URL,
  RAIDHO_GROK_API_URL, RAIDHO_GROK_AUTH_URL,
  RAIDHO_MODELS_DEV_URL       upstream overrides for tests`)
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
	c.adminPasswordHash = os.Getenv("RAIDHO_ADMIN_PASSWORD_HASH")
	c.adminTokenHash = os.Getenv("RAIDHO_ADMIN_TOKEN_HASH")
	c.claudeAPIURL = os.Getenv("RAIDHO_CLAUDE_API_URL")
	c.claudeAuthURL = os.Getenv("RAIDHO_CLAUDE_AUTH_URL")
	c.codexAPIURL = os.Getenv("RAIDHO_CODEX_API_URL")
	c.codexAuthURL = os.Getenv("RAIDHO_CODEX_AUTH_URL")
	c.grokAPIURL = os.Getenv("RAIDHO_GROK_API_URL")
	c.grokAuthURL = os.Getenv("RAIDHO_GROK_AUTH_URL")
	c.modelsDevURL = envOr("RAIDHO_MODELS_DEV_URL", prices.DefaultURL)
	return c, nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func defaultStateDir() string {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "raidho")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "raidho-state"
	}
	return filepath.Join(home, ".local", "state", "raidho")
}

func serve(ctx context.Context, args []string) error {
	cfg, err := parseConfig(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := os.MkdirAll(cfg.stateDir, 0o700); err != nil {
		return fmt.Errorf("state dir: %w", err)
	}
	st, err := store.Open(ctx, filepath.Join(cfg.stateDir, "router.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	now := time.Now
	reg := metrics.New()
	env := upstream.Env{Client: upstreamClient(), Now: now, Log: log, Drift: reg.Drift}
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
	pr, err := prices.New(ctx, st, env.Client, cfg.modelsDevURL, reg, log, now)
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
	px := proxy.New(proxy.Deps{
		Pool: pl, Catalog: cat, Ledger: led, Live: feed, Keys: ks, Metrics: reg,
		Client: env.Client, Log: log, Now: now,
	})
	site, err := web.New(web.Deps{
		Hostname: cfg.hostname, AdminPasswordHash: cfg.adminPasswordHash, AdminTokenHash: cfg.adminTokenHash,
		Store: st, Keys: ks, Pool: pl, Catalog: cat, Prices: pr, Ledger: led, Live: feed, Metrics: reg,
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
	srv := &http.Server{
		Handler:           site.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		// Streams end with the process and are recorded as client_closed.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	loopCtx, stopLoops := context.WithCancel(ctx)
	var loops sync.WaitGroup
	loops.Go(func() { refreshLoop(loopCtx, log, cat, site) })
	loops.Go(func() { upkeepLoop(loopCtx, log, st, pl, cfg.retentionDays) })
	// The store must outlive pending state writes: one may be committing a
	// rotated refresh token, the only valid one.
	defer func() {
		stopLoops()
		loops.Wait()
		pl.Wait()
	}()
	log.Info("listening", "addr", ln.Addr().String(), "hostname", cfg.hostname, "state_dir", cfg.stateDir)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		srv.Close()
	}
	log.Info("stopped")
	return nil
}

// Responses pass through exactly as sent: no redirects, no transparent gzip.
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

func refreshLoop(ctx context.Context, log *slog.Logger, cat *catalog.Catalog, site *web.Server) {
	models := func() {
		if err := cat.Refresh(ctx); err != nil {
			log.Warn("model refresh", "err", err)
		}
	}
	pricing := func() {
		if _, err := site.RefreshPrices(ctx); err != nil {
			log.Warn("price refresh", "err", err)
		}
	}
	// Enrolling an account or adding an upstream brings models that need
	// prices now, not at the next tick.
	changed := make(chan struct{}, 1)
	cat.OnPriceKeys(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	models()
	pricing()
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	ticks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			pricing()
		case <-tick.C:
			ticks++
			models()
			if ticks%6 == 0 {
				pricing()
			}
		}
	}
}

func upkeepLoop(ctx context.Context, log *slog.Logger, st *store.Store, pl *pool.Pool, retentionDays int) {
	prune := func() {
		n, err := st.Prune(ctx, time.Now().AddDate(0, 0, -retentionDays))
		if err != nil {
			log.Error("prune ledger", "err", err)
		} else if n > 0 {
			log.Info("pruned ledger", "rows", n)
		}
	}
	prune()
	lastPrune := time.Now()
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-minute.C:
			pl.PollQuotas(ctx)
			pl.Sweep()
			if time.Since(lastPrune) >= 24*time.Hour {
				prune()
				lastPrune = time.Now()
			}
		}
	}
}
