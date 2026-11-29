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
	"sync"
	"syscall"
	"time"

	"github.com/Prism-Shadow/penguin-harness-plugins/internal/registry"
)

var (
	version = "dev"
	commit  = "unknown"
)

type syncTelemetry struct {
	mu                 sync.RWMutex
	lastIndexSyncAt    time.Time
	lastIndexSyncErr   string
	lastLandingSyncAt  time.Time
	lastLandingRelease string
	lastLandingSyncErr string
}

func (t *syncTelemetry) snapshot() map[string]any {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := map[string]any{}
	if !t.lastIndexSyncAt.IsZero() {
		out["lastIndexSyncAt"] = t.lastIndexSyncAt.Format(time.RFC3339)
	}
	if t.lastIndexSyncErr != "" {
		out["lastIndexSyncError"] = t.lastIndexSyncErr
	}
	if !t.lastLandingSyncAt.IsZero() {
		out["lastLandingSyncAt"] = t.lastLandingSyncAt.Format(time.RFC3339)
	}
	if t.lastLandingRelease != "" {
		out["lastLandingRelease"] = t.lastLandingRelease
	}
	if t.lastLandingSyncErr != "" {
		out["lastLandingSyncError"] = t.lastLandingSyncErr
	}
	return out
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe(os.Args[2:])
	case "sync":
		err = runSync(os.Args[2:])
	case "sync-landing":
		err = runSyncLanding(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Printf("penguin-registry %s (%s)\n", version, commit)
		return
	case "help", "-h", "--help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		slog.Error("command failed", "cmd", os.Args[1], "err", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `penguin-registry - PenguinHarness plugin index, blob router, and landing sync server

Usage:
  registry serve [--config config.json]        Run HTTP server + background index & landing sync goroutines
  registry sync [--config config.json]         One-shot index, asset, hot-blob sync & GC
  registry sync-landing [--config config.json] One-shot static landing pull & atomic symlink swap
  registry version                             Print build version
`)
}

func loadFlagConfig(name string, args []string) (registry.Config, error) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	cfgPath := fs.String("config", "", "Path to config.json (uses defaults when omitted)")
	_ = fs.Parse(args)
	return registry.LoadConfig(*cfgPath)
}

func runServe(args []string) error {
	cfg, err := loadFlagConfig("serve", args)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	store := &registry.Store{}
	tel := &syncTelemetry{}

	if snap, err := store.LoadFile(cfg.IndexFilePath()); err == nil {
		logger.Info("loaded plugin index", "entries", len(snap.Entries), "allowedUrls", len(snap.ByURL))
	} else {
		logger.Warn("starting without cached index.json; waiting for initial sync", "path", cfg.IndexFilePath(), "err", err)
	}

	srv := registry.NewServer(cfg, store, logger)
	srv.SetStatusProvider(tel.snapshot)
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
		// No WriteTimeout: multi-GB model plugins may stream for extended durations.
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	var wg sync.WaitGroup

	if interval := cfg.IndexSyncInterval.Std(); interval > 0 && cfg.IndexSourceURL != "" {
		idxSyncer := registry.NewIndexSyncer(cfg, logger.With("worker", "index-sync"))
		wg.Add(1)
		go runLoop(bgCtx, &wg, interval, func(ctx context.Context) {
			runCtx, cancel := context.WithTimeout(ctx, cfg.SyncTimeout.Std())
			defer cancel()
			rep, serr := idxSyncer.Run(runCtx)
			now := time.Now().UTC()
			if serr != nil {
				tel.mu.Lock()
				tel.lastIndexSyncAt, tel.lastIndexSyncErr = now, serr.Error()
				tel.mu.Unlock()
				logger.Warn("index sync failed", "err", serr)
				return
			}
			if snap, lerr := store.LoadFile(cfg.IndexFilePath()); lerr != nil {
				tel.mu.Lock()
				tel.lastIndexSyncAt, tel.lastIndexSyncErr = now, lerr.Error()
				tel.mu.Unlock()
				logger.Error("reload after index sync failed", "err", lerr)
			} else {
				tel.mu.Lock()
				tel.lastIndexSyncAt, tel.lastIndexSyncErr = now, ""
				tel.mu.Unlock()
				logger.Info("index sync complete", "entries", len(snap.Entries), "hotDownloaded", rep.HotDownloaded, "hotCached", rep.HotAlreadyCached)
			}
		})
	}

	landSyncer := registry.NewLandingSyncer(cfg, logger.With("worker", "landing-sync"))
	if interval := cfg.LandingSyncInterval.Std(); interval > 0 && landSyncer.Enabled() {
		wg.Add(1)
		go runLoop(bgCtx, &wg, interval, func(ctx context.Context) {
			runCtx, cancel := context.WithTimeout(ctx, cfg.SyncTimeout.Std())
			defer cancel()
			rep, serr := landSyncer.Run(runCtx)
			now := time.Now().UTC()
			tel.mu.Lock()
			tel.lastLandingSyncAt = now
			if serr != nil {
				tel.lastLandingSyncErr = serr.Error()
				tel.mu.Unlock()
				logger.Warn("landing sync failed", "err", serr)
				return
			}
			tel.lastLandingSyncErr = ""
			if rep.ReleaseID != "" {
				tel.lastLandingRelease = rep.ReleaseID
			}
			tel.mu.Unlock()
		})
	}

	sighup := make(chan os.Signal, 2)
	signal.Notify(sighup, syscall.SIGHUP)
	defer signal.Stop(sighup)
	go func() {
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-sighup:
				if snap, err := store.LoadFile(cfg.IndexFilePath()); err != nil {
					logger.Error("SIGHUP reload failed", "err", err)
				} else {
					logger.Info("reloaded index via SIGHUP", "entries", len(snap.Entries))
				}
			}
		}
	}()

	stop := make(chan os.Signal, 2)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("penguin-registry listening", "addr", cfg.ListenAddr, "serveStatic", cfg.ServeStatic)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	var serveErr error
	select {
	case serveErr = <-errCh:
	case sig := <-stop:
		logger.Info("shutting down", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		serveErr = httpSrv.Shutdown(ctx)
	}
	bgCancel()
	wg.Wait()
	return serveErr
}

func runLoop(ctx context.Context, wg *sync.WaitGroup, interval time.Duration, fn func(context.Context)) {
	defer wg.Done()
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
	cfg, err := loadFlagConfig("sync", args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.SyncTimeout.Std())
	defer cancel()
	rep, err := registry.NewIndexSyncer(cfg, slog.Default()).Run(ctx)
	if err != nil {
		return err
	}
	return writeJSON(rep)
}

func runSyncLanding(args []string) error {
	cfg, err := loadFlagConfig("sync-landing", args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.SyncTimeout.Std())
	defer cancel()
	rep, err := registry.NewLandingSyncer(cfg, slog.Default()).Run(ctx)
	if err != nil {
		return err
	}
	return writeJSON(rep)
}

func writeJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
