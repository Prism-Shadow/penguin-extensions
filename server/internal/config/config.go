package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultListenAddr             = "127.0.0.1:8787"
	DefaultIndexSourceURL         = "https://github.com/Prism-Shadow/penguin-harness-plugins/releases/download/nightly/index.json"
	DefaultDataDir                = "/srv/penguin"
	DefaultHotVersionsPerPkg      = 2
	DefaultHotMaxFileBytes        = 128 * 1024 * 1024       // 128 MiB per hot tarball
	DefaultHotDiskBudgetBytes     = 12 * 1024 * 1024 * 1024 // 12 GiB total hot blobs
	DefaultMaxColdConcurrency     = 6
	DefaultMaxColdPerIP           = 2
	DefaultColdRateBytesPerSec    = 2 * 1024 * 1024         // 2 MiB/s per cold stream
	DefaultDailyColdLimitBytes    = 40 * 1024 * 1024 * 1024 // 40 GiB/day cold egress cap
	DefaultGCGracePeriod          = 24 * time.Hour
	DefaultSyncTimeout            = 15 * time.Minute
	DefaultIndexSyncInterval      = 10 * time.Minute
	DefaultLandingSyncInterval    = 15 * time.Minute
	DefaultLandingKeepReleases    = 3
	DefaultLandingMaxTarballBytes = 256 * 1024 * 1024 // 256 MiB static site archive cap
	DefaultUpstreamHeaderWait     = 30 * time.Second
	DefaultMaxRedirects           = 10
	DefaultMaxIndexBytes          = 32 * 1024 * 1024 // 32 MiB index.json safety limit
	DefaultMaxAssetBytes          = 4 * 1024 * 1024  // 4 MiB icon/readme safety limit
	DefaultHotRedirectBase        = "/blob"
)

// Config holds runtime settings for `serve`, `sync`, and `sync-landing`.
type Config struct {
	ListenAddr string

	// Storage layout (defaults derived from DataDir).
	DataDir  string
	IndexDir string
	BlobsDir string
	StateDir string
	PIDFile  string

	// Index & hot-blob sync settings.
	IndexSourceURL      string
	IndexSyncInterval   time.Duration
	MirrorAssets        bool
	AssetsPublicBaseURL string
	HotVersionsPerPkg   int
	HotMaxFileBytes     int64
	HotDiskBudgetBytes  int64
	GCGracePeriod       time.Duration
	SyncTimeout         time.Duration
	MaxIndexBytes       int64
	MaxAssetBytes       int64

	// Static landing pages sync settings (goroutine inside `serve` or one-shot `sync-landing`).
	LandingRoot            string
	LandingTarballURL      string
	LandingSHA256URL       string
	LandingGitRepo         string
	LandingGitBranch       string
	LandingSyncInterval    time.Duration
	LandingKeepReleases    int
	LandingMaxTarballBytes int64

	// HTTP proxy / serving settings.
	HotRedirectBase       string
	ServeStatic           bool
	TrustProxyHeaders     bool
	AllowLoopbackUpstream bool
	MaxRedirects          int
	UpstreamHeaderTimeout time.Duration
	MaxColdConcurrency    int
	MaxColdPerIP          int
	ColdRateBytesPerSec   int64
	DailyColdLimitBytes   int64
	UserAgent             string
}

// FromEnv builds a Config from environment variables with safe production defaults.
func FromEnv() (Config, error) {
	dataDir := envString("PENGUIN_DATA_DIR", DefaultDataDir)
	cfg := Config{
		ListenAddr:             envString("PENGUIN_LISTEN_ADDR", DefaultListenAddr),
		DataDir:                dataDir,
		IndexDir:               envString("PENGUIN_INDEX_DIR", filepath.Join(dataDir, "index", "current")),
		BlobsDir:               envString("PENGUIN_BLOBS_DIR", filepath.Join(dataDir, "blob")),
		StateDir:               envString("PENGUIN_STATE_DIR", filepath.Join(dataDir, "state")),
		PIDFile:                envString("PENGUIN_PID_FILE", filepath.Join(dataDir, "state", "penguin-blob-server.pid")),
		IndexSourceURL:         envString("PENGUIN_INDEX_SOURCE_URL", DefaultIndexSourceURL),
		IndexSyncInterval:      DefaultIndexSyncInterval,
		MirrorAssets:           envBool("PENGUIN_MIRROR_ASSETS", true),
		AssetsPublicBaseURL:    strings.TrimRight(envString("PENGUIN_ASSETS_PUBLIC_BASE_URL", ""), "/"),
		HotVersionsPerPkg:      DefaultHotVersionsPerPkg,
		HotMaxFileBytes:        DefaultHotMaxFileBytes,
		HotDiskBudgetBytes:     DefaultHotDiskBudgetBytes,
		GCGracePeriod:          DefaultGCGracePeriod,
		SyncTimeout:            DefaultSyncTimeout,
		MaxIndexBytes:          DefaultMaxIndexBytes,
		MaxAssetBytes:          DefaultMaxAssetBytes,
		LandingRoot:            envString("PENGUIN_LANDING_ROOT", filepath.Join(dataDir, "landing")),
		LandingTarballURL:      envString("PENGUIN_LANDING_TARBALL_URL", ""),
		LandingSHA256URL:       envString("PENGUIN_LANDING_SHA256_URL", ""),
		LandingGitRepo:         envString("PENGUIN_LANDING_GIT_REPO", ""),
		LandingGitBranch:       envString("PENGUIN_LANDING_GIT_BRANCH", "gh-pages"),
		LandingSyncInterval:    DefaultLandingSyncInterval,
		LandingKeepReleases:    DefaultLandingKeepReleases,
		LandingMaxTarballBytes: DefaultLandingMaxTarballBytes,
		HotRedirectBase:        strings.TrimRight(envString("PENGUIN_HOT_REDIRECT_BASE", DefaultHotRedirectBase), "/"),
		ServeStatic:            envBool("PENGUIN_SERVE_STATIC", false),
		TrustProxyHeaders:      envBool("PENGUIN_TRUST_PROXY_HEADERS", true),
		AllowLoopbackUpstream:  envBool("PENGUIN_ALLOW_LOOPBACK_UPSTREAM", false),
		MaxRedirects:           DefaultMaxRedirects,
		UpstreamHeaderTimeout:  DefaultUpstreamHeaderWait,
		MaxColdConcurrency:     DefaultMaxColdConcurrency,
		MaxColdPerIP:           DefaultMaxColdPerIP,
		ColdRateBytesPerSec:    DefaultColdRateBytesPerSec,
		DailyColdLimitBytes:    DefaultDailyColdLimitBytes,
		UserAgent:              envString("PENGUIN_USER_AGENT", "penguin-blob-server/1.0 (+https://github.com/Prism-Shadow/penguin-harness-plugins)"),
	}

	var err error
	if cfg.IndexSyncInterval, err = envDuration("PENGUIN_INDEX_SYNC_INTERVAL", cfg.IndexSyncInterval); err != nil {
		return cfg, err
	}
	if cfg.HotVersionsPerPkg, err = envInt("PENGUIN_HOT_VERSIONS_PER_PKG", cfg.HotVersionsPerPkg, 0); err != nil {
		return cfg, err
	}
	if cfg.HotMaxFileBytes, err = envInt64("PENGUIN_HOT_MAX_FILE_BYTES", cfg.HotMaxFileBytes, 0); err != nil {
		return cfg, err
	}
	if cfg.HotDiskBudgetBytes, err = envInt64("PENGUIN_HOT_DISK_BUDGET_BYTES", cfg.HotDiskBudgetBytes, 0); err != nil {
		return cfg, err
	}
	if cfg.GCGracePeriod, err = envDuration("PENGUIN_GC_GRACE_PERIOD", cfg.GCGracePeriod); err != nil {
		return cfg, err
	}
	if cfg.SyncTimeout, err = envDuration("PENGUIN_SYNC_TIMEOUT", cfg.SyncTimeout); err != nil {
		return cfg, err
	}
	if cfg.LandingSyncInterval, err = envDuration("PENGUIN_LANDING_SYNC_INTERVAL", cfg.LandingSyncInterval); err != nil {
		return cfg, err
	}
	if cfg.LandingKeepReleases, err = envInt("PENGUIN_LANDING_KEEP_RELEASES", cfg.LandingKeepReleases, 1); err != nil {
		return cfg, err
	}
	if cfg.LandingMaxTarballBytes, err = envInt64("PENGUIN_LANDING_MAX_TARBALL_BYTES", cfg.LandingMaxTarballBytes, 0); err != nil {
		return cfg, err
	}
	if cfg.MaxRedirects, err = envInt("PENGUIN_MAX_REDIRECTS", cfg.MaxRedirects, 0); err != nil {
		return cfg, err
	}
	if cfg.UpstreamHeaderTimeout, err = envDuration("PENGUIN_UPSTREAM_HEADER_TIMEOUT", cfg.UpstreamHeaderTimeout); err != nil {
		return cfg, err
	}
	if cfg.MaxColdConcurrency, err = envInt("PENGUIN_MAX_COLD_CONCURRENCY", cfg.MaxColdConcurrency, 1); err != nil {
		return cfg, err
	}
	if cfg.MaxColdPerIP, err = envInt("PENGUIN_MAX_COLD_PER_IP", cfg.MaxColdPerIP, 1); err != nil {
		return cfg, err
	}
	if cfg.ColdRateBytesPerSec, err = envInt64("PENGUIN_COLD_RATE_BYTES_PER_SEC", cfg.ColdRateBytesPerSec, 0); err != nil {
		return cfg, err
	}
	if cfg.DailyColdLimitBytes, err = envInt64("PENGUIN_DAILY_COLD_LIMIT_BYTES", cfg.DailyColdLimitBytes, 0); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c Config) IndexFilePath() string {
	return filepath.Join(c.IndexDir, "index.json")
}

func envString(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func envInt(key string, fallback, minVal int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < minVal {
		return 0, fmt.Errorf("invalid %s=%q (must be integer >= %d)", key, v, minVal)
	}
	return n, nil
}

func envInt64(key string, fallback, minVal int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < minVal {
		return 0, fmt.Errorf("invalid %s=%q (must be integer >= %d)", key, v, minVal)
	}
	return n, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid %s=%q (must be non-negative Go duration)", key, v)
	}
	return d, nil
}
