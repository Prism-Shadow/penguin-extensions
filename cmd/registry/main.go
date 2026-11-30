package main

import (
	"context"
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
	lastIndexSyncOK    bool
	lastLandingSyncAt  time.Time
	lastLandingRelease string
	lastLandingSyncOK  bool
}

func (t *syncTelemetry) snapshot() registry.SyncStatus {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := registry.SyncStatus{
		LastLandingRelease: t.lastLandingRelease,
	}
	if !t.lastIndexSyncAt.IsZero() {
		ts := t.lastIndexSyncAt.Format(time.RFC3339)
		ok := t.lastIndexSyncOK
		out.LastIndexSyncAt = ts
		out.LastIndexSyncOK = &ok
	}
	if !t.lastLandingSyncAt.IsZero() {
		ts := t.lastLandingSyncAt.Format(time.RFC3339)
		ok := t.lastLandingSyncOK
		out.LastLandingSyncAt = ts
		out.LastLandingSyncOK = &ok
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
	case "check-config":
		_, err = loadFlagConfig("check-config", os.Args[2:])
		if err == nil {
			fmt.Println("config OK")
		}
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
  registry serve [--config config.json]        Run HTTP server + decoupled index/warm/landing goroutines
  registry check-config [--config config.json] Validate config.json and exit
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
	stateDB, err := registry.OpenStateDB(cfg.StateDBPath())
	if err != nil {
		return fmt.Errorf("open state db: %w", err)
	}
	defer stateDB.Close()

	store := &registry.Store{}
	tel := &syncTelemetry{}

	if snap, err := store.LoadFromDB(context.Background(), stateDB, cfg.IndexSourceURL, cfg.MaxIndexBytes, cfg.MaxIndexEntries, cfg.AllowLoopbackUpstream); err == nil {
		logger.Info("loaded cached plugin index from sqlite", "entries", len(snap.Entries), "allowedUrls", len(snap.ByURL))
	} else {
		logger.Info("no cached source-matched index snapshot on startup; waiting for initial background sync")
	}

	landSyncer := registry.NewLandingSyncer(cfg, stateDB, logger.With("worker", "landing-sync"))
	srv := registry.NewServer(cfg, store, logger)
	srv.SetStatusProvider(tel.snapshot)
	srv.SetLandingReadiness(landSyncer.IsReady)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       90 * time.Second,
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	var wg sync.WaitGroup

	if interval := cfg.IndexSyncInterval.Std(); interval > 0 && cfg.IndexSourceURL != "" {
		idxSyncer := registry.NewIndexSyncer(cfg, stateDB, logger.With("worker", "index-sync"))
		warmTrigger := make(chan struct{}, 1)

		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-bgCtx.Done():
					return
				case <-warmTrigger:
					snap := store.Get()
					if snap == nil {
						continue
					}
					warmCtx, cancel := context.WithTimeout(bgCtx, cfg.SyncTimeout.Std())
					rep, werr := idxSyncer.WarmAndGC(warmCtx, snap)
					cancel()
					if werr != nil {
						logger.Warn("hot blob warming failed", "err", werr)
						continue
					}
					srv.SetHotBlobCount(rep.HotBlobCount)
					logger.Info("hot blob warming complete",
						"hotDownloaded", rep.HotDownloaded,
						"hotCached", rep.HotAlreadyCached,
						"hotTotal", rep.HotBlobCount,
						"gcDeleted", rep.GCDeleted)
				}
			}
		}()

		wg.Add(1)
		go runLoop(bgCtx, &wg, interval, func(ctx context.Context) {
			pubCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			snap, perr := idxSyncer.PublishIndex(pubCtx)
			now := time.Now().UTC()
			tel.mu.Lock()
			tel.lastIndexSyncAt = now
			tel.lastIndexSyncOK = perr == nil
			tel.mu.Unlock()
			if perr != nil {
				logger.Warn("index publication failed", "err", perr)
				return
			}
			store.Set(snap)
			logger.Info("published plugin index generation", "entries", len(snap.Entries), "etag", snap.ETag)
			select {
			case warmTrigger <- struct{}{}:
			default:
			}
		})
	}

	if interval := cfg.LandingSyncInterval.Std(); interval > 0 && landSyncer.Enabled() {
		wg.Add(1)
		go runLoop(bgCtx, &wg, interval, func(ctx context.Context) {
			runCtx, cancel := context.WithTimeout(ctx, cfg.SyncTimeout.Std())
			defer cancel()
			rep, serr := landSyncer.Run(runCtx)
			now := time.Now().UTC()
			tel.mu.Lock()
			tel.lastLandingSyncAt = now
			tel.lastLandingSyncOK = serr == nil
			if rep.ReleaseID != "" {
				tel.lastLandingRelease = rep.ReleaseID
			}
			tel.mu.Unlock()
			if serr != nil {
				logger.Warn("landing sync failed", "err", serr)
			}
		})
	}

	stop := make(chan os.Signal, 2)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("penguin-registry listening", "addr", cfg.ListenAddr)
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
		drain := cfg.ShutdownTimeout.Std()
		if drain <= 0 {
			drain = 30 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), drain)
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
