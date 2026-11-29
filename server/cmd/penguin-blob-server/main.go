package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/config"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/index"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/landing"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/proxy"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/syncer"
)

var (
	version = "dev"
	commit  = "unknown"
)

type bgStatus struct {
	mu                   sync.RWMutex
	lastIndexSyncAt      time.Time
	lastIndexSyncErr     string
	lastLandingSyncAt    time.Time
	lastLandingRelease   string
	lastLandingSyncErr   string
}

func (b *bgStatus) snapshot() map[string]any {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := map[string]any{}
	if !b.lastIndexSyncAt.IsZero() {
		out["lastIndexSyncAt"] = b.lastIndexSyncAt.Format(time.RFC3339)
	}
	if b.lastIndexSyncErr != "" {
		out["lastIndexSyncError"] = b.lastIndexSyncErr
	}
	if !b.lastLandingSyncAt.IsZero() {
		out["lastLandingSyncAt"] = b.lastLandingSyncAt.Format(time.RFC3339)
	}
	if b.lastLandingRelease != "" {
		out["lastLandingRelease"] = b.lastLandingRelease
	}
	if b.lastLandingSyncErr != "" {
		out["lastLandingSyncError"] = b.lastLandingSyncErr
	}
	return out
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	switch sub {
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			slog.Error("serve failed", "err", err)
			os.Exit(1)
		}
	case "sync":
		if err := runSync(os.Args[2:]); err != nil {
			slog.Error("sync failed", "err", err)
			os.Exit(1)
		}
	case "sync-landing":
		if err := runSyncLanding(os.Args[2:]); err != nil {
			slog.Error("sync-landing failed", "err", err)
			os.Exit(1)
		}
	case "version", "-v", "--version":
		fmt.Printf("penguin-blob-server %s (%s)\n", version, commit)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", sub)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `penguin-blob-server - Lightweight allowlisted plugin index, blob & landing sync server

Usage:
  penguin-blob-server serve [flags]        Run HTTP blob router + background index & landing sync goroutines
  penguin-blob-server sync [flags]         Run one-shot index, asset, hot-blob sync & GC
  penguin-blob-server sync-landing [flags] Run one-shot static landing page pull & atomic symlink swap
  penguin-blob-server version              Print build version

Environment variables (PENGUIN_*):
  PENGUIN_DATA_DIR                  Base storage directory (default /srv/penguin)
  PENGUIN_LISTEN_ADDR               HTTP listen address (default 127.0.0.1:8787)
  PENGUIN_INDEX_SOURCE_URL          Upstream index.json URL
  PENGUIN_INDEX_SYNC_INTERVAL       Background index sync interval in serve (default 10m; 0 disables)
  PENGUIN_HOT_VERSIONS_PER_PKG      Hot versions cached per package (default 2)
  PENGUIN_HOT_MAX_FILE_BYTES        Max single tarball size for hot disk (default 128 MiB)
  PENGUIN_HOT_DISK_BUDGET_BYTES     Total hot blob disk budget (default 12 GiB)
  PENGUIN_LANDING_TARBALL_URL       CI static landing tarball URL (ETag 304 + optional SHA256)
  PENGUIN_LANDING_SHA256_URL        Optional SHA-256 sidecar URL for landing tarball
  PENGUIN_LANDING_GIT_REPO          Alternative: git repo URL for static branch pull
  PENGUIN_LANDING_GIT_BRANCH        Git branch for static landing pull (default gh-pages)
  PENGUIN_LANDING_SYNC_INTERVAL     Background landing sync interval in serve (default 15m; 0 disables)
  PENGUIN_LANDING_KEEP_RELEASES     Number of landing releases retained (default 3)
  PENGUIN_MAX_COLD_CONCURRENCY      Global cold-stream concurrency cap (default 6)
  PENGUIN_MAX_COLD_PER_IP           Per-IP cold-stream concurrency cap (default 2)
  PENGUIN_COLD_RATE_BYTES_PER_SEC   Per-stream rate cap in bytes/sec (default 2 MiB/s)
  PENGUIN_DAILY_COLD_LIMIT_BYTES    Daily cold egress breaker in bytes (default 40 GiB)
  PENGUIN_SERVE_STATIC              Serve /index.json, /assets/, /blobs/ directly (default false)
`)
}

func runServe(args []string) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address")
	fs.BoolVar(&cfg.ServeStatic, "serve-static", cfg.ServeStatic, "Serve /index.json, /assets/, /blobs/ directly (localhost/standalone mode)")
	fs.BoolVar(&cfg.AllowLoopbackUpstream, "allow-loopback-upstream", cfg.AllowLoopbackUpstream, "Allow http://127.0.0.1 upstreams (testing only)")
	fs.DurationVar(&cfg.IndexSyncInterval, "index-sync-interval", cfg.IndexSyncInterval, "Background index sync interval (0 disables)")
	fs.DurationVar(&cfg.LandingSyncInterval, "landing-sync-interval", cfg.LandingSyncInterval, "Background landing sync interval (0 disables)")
	_ = fs.Parse(args)

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	store := index.NewStore()
	status := &bgStatus{}

	if snap, loadErr := store.LoadFile(cfg.IndexFilePath()); loadErr != nil {
		logger.Warn("starting without loaded index.json; background sync or SIGHUP will populate it",
			"path", cfg.IndexFilePath(), "err", loadErr)
	} else {
		logger.Info("loaded plugin index allowlist",
			"path", snap.IndexPath, "entries", snap.TotalEntries, "allowedUrls", len(snap.ByURL), "uniqueBlobs", len(snap.ByKey))
	}

	if cfg.PIDFile != "" {
		if err := writePIDFile(cfg.PIDFile); err != nil {
			logger.Warn("failed to write pid file", "path", cfg.PIDFile, "err", err)
		} else {
			defer os.Remove(cfg.PIDFile)
		}
	}

	handler := proxy.NewServer(cfg, store, logger)
	handler.SetStatusProvider(status.snapshot)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
		// No WriteTimeout: multi-GB model plugins may stream for many minutes.
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	var bgWG sync.WaitGroup

	// 1. Background index & hot-blob sync goroutine
	if cfg.IndexSyncInterval > 0 && cfg.IndexSourceURL != "" {
		// In-process sync reloads store directly instead of signaling self via PIDFile.
		syncCfg := cfg
		syncCfg.PIDFile = ""
		idxSyncer := syncer.New(syncCfg, logger.With("worker", "index-sync"))
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			runPeriodic(bgCtx, cfg.IndexSyncInterval, "index-sync", logger, func(runCtx context.Context) {
				ctx, cancel := context.WithTimeout(runCtx, cfg.SyncTimeout)
				defer cancel()
				rep, syncErr := idxSyncer.Run(ctx)
				now := time.Now().UTC()
				if syncErr != nil {
					status.mu.Lock()
					status.lastIndexSyncAt = now
					status.lastIndexSyncErr = syncErr.Error()
					status.mu.Unlock()
					logger.Warn("background index sync failed", "err", syncErr)
					return
				}
				if snap, loadErr := store.LoadFile(cfg.IndexFilePath()); loadErr != nil {
					status.mu.Lock()
					status.lastIndexSyncAt = now
					status.lastIndexSyncErr = loadErr.Error()
					status.mu.Unlock()
					logger.Error("reload after background index sync failed", "err", loadErr)
					return
				} else {
					status.mu.Lock()
					status.lastIndexSyncAt = now
					status.lastIndexSyncErr = ""
					status.mu.Unlock()
					logger.Info("background index sync complete",
						"entries", snap.TotalEntries,
						"hotDownloaded", rep.HotDownloaded,
						"hotCached", rep.HotAlreadyCached,
						"gcDeleted", rep.GCDeleted)
				}
			})
		}()
	}

	// 2. Background landing pages sync goroutine
	landSyncer := landing.New(cfg, logger.With("worker", "landing-sync"))
	if cfg.LandingSyncInterval > 0 && landSyncer.Enabled() {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			runPeriodic(bgCtx, cfg.LandingSyncInterval, "landing-sync", logger, func(runCtx context.Context) {
				ctx, cancel := context.WithTimeout(runCtx, cfg.SyncTimeout)
				defer cancel()
				rep, syncErr := landSyncer.Run(ctx)
				now := time.Now().UTC()
				status.mu.Lock()
				status.lastLandingSyncAt = now
				if syncErr != nil {
					status.lastLandingSyncErr = syncErr.Error()
					status.mu.Unlock()
					logger.Warn("background landing sync failed", "err", syncErr)
					return
				}
				status.lastLandingSyncErr = ""
				if rep.ReleaseID != "" {
					status.lastLandingRelease = rep.ReleaseID
				}
				status.mu.Unlock()
				if rep.Changed {
					logger.Info("background landing sync updated", "release", rep.ReleaseID, "source", rep.Source, "pruned", rep.Pruned)
				}
			})
		}()
	}

	// SIGHUP reloads index.json from disk for manual/external sync runs.
	sighup := make(chan os.Signal, 2)
	signal.Notify(sighup, syscall.SIGHUP)
	defer signal.Stop(sighup)
	go func() {
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-sighup:
				snap, reloadErr := store.LoadFile(cfg.IndexFilePath())
				if reloadErr != nil {
					logger.Error("SIGHUP reload failed; keeping previous allowlist", "err", reloadErr)
					continue
				}
				logger.Info("reloaded plugin index allowlist via SIGHUP",
					"entries", snap.TotalEntries, "allowedUrls", len(snap.ByURL), "uniqueBlobs", len(snap.ByKey))
			}
		}
	}()

	stop := make(chan os.Signal, 2)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("penguin-blob-server listening",
			"addr", cfg.ListenAddr,
			"serveStatic", cfg.ServeStatic,
			"indexSyncInterval", cfg.IndexSyncInterval.String(),
			"landingSyncEnabled", cfg.LandingSyncInterval > 0 && landSyncer.Enabled(),
			"landingSyncInterval", cfg.LandingSyncInterval.String(),
			"maxColdGlobal", cfg.MaxColdConcurrency,
			"maxColdPerIP", cfg.MaxColdPerIP,
			"coldRateBytesPerSec", cfg.ColdRateBytesPerSec,
			"dailyColdLimitBytes", cfg.DailyColdLimitBytes)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	var serveErr error
	select {
	case serveErr = <-errCh:
	case sig := <-stop:
		logger.Info("shutting down gracefully", "signal", sig.String())
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		serveErr = httpSrv.Shutdown(shutdownCtx)
	}

	bgCancel()
	bgWG.Wait()
	return serveErr
}

func runPeriodic(ctx context.Context, interval time.Duration, name string, logger *slog.Logger, fn func(context.Context)) {
	logger.Info("started background goroutine", "worker", name, "interval", interval.String())
	// Run immediately on startup so fresh nodes become ready without waiting a full interval.
	fn(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fn(ctx)
		}
	}
}

func runSync(args []string) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	fs.StringVar(&cfg.IndexSourceURL, "index-url", cfg.IndexSourceURL, "Upstream index.json URL (https:// or file://)")
	fs.BoolVar(&cfg.AllowLoopbackUpstream, "allow-loopback-upstream", cfg.AllowLoopbackUpstream, "Allow http://127.0.0.1 upstreams (testing only)")
	_ = fs.Parse(args)

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, cancel := context.WithTimeout(context.Background(), cfg.SyncTimeout)
	defer cancel()

	s := syncer.New(cfg, logger)
	rep, err := s.Run(ctx)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

func runSyncLanding(args []string) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("sync-landing", flag.ExitOnError)
	fs.StringVar(&cfg.LandingTarballURL, "tarball-url", cfg.LandingTarballURL, "Landing static site .tar.gz URL")
	fs.StringVar(&cfg.LandingSHA256URL, "sha256-url", cfg.LandingSHA256URL, "Optional SHA-256 sidecar URL")
	fs.StringVar(&cfg.LandingGitRepo, "git-repo", cfg.LandingGitRepo, "Landing static git repository URL")
	fs.StringVar(&cfg.LandingGitBranch, "git-branch", cfg.LandingGitBranch, "Landing static git branch")
	fs.BoolVar(&cfg.AllowLoopbackUpstream, "allow-loopback-upstream", cfg.AllowLoopbackUpstream, "Allow http://127.0.0.1 upstreams (testing only)")
	_ = fs.Parse(args)

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, cancel := context.WithTimeout(context.Background(), cfg.SyncTimeout)
	defer cancel()

	s := landing.New(cfg, logger)
	rep, err := s.Run(ctx)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

func writePIDFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)
}
