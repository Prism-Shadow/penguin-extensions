package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Duration unmarshals human-readable Go duration strings (e.g. "10m", "24h") in config.json.
type Duration time.Duration

func (d Duration) Std() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if strings.TrimSpace(s) == "" || s == "0" {
			*d = 0
			return nil
		}
		v, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}
	var ns int64
	if err := json.Unmarshal(b, &ns); err == nil {
		*d = Duration(time.Duration(ns))
		return nil
	}
	return fmt.Errorf("duration must be a string (e.g. \"10m\") or integer nanoseconds")
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// Config is loaded from config.json via `--config`.
type Config struct {
	ListenAddr string `json:"listenAddr"`
	DataDir    string `json:"dataDir"`
	IndexDir   string `json:"indexDir,omitempty"`
	BlobsDir   string `json:"blobsDir,omitempty"`
	StateDir   string `json:"stateDir,omitempty"`

	// Index & hot-blob sync
	IndexSourceURL      string   `json:"indexSourceUrl"`
	IndexSyncInterval   Duration `json:"indexSyncInterval"`
	MirrorAssets        bool     `json:"mirrorAssets"`
	AssetsPublicBaseURL string   `json:"assetsPublicBaseUrl,omitempty"`
	HotVersionsPerPkg   int      `json:"hotVersionsPerPkg"`
	HotMaxFileBytes     int64    `json:"hotMaxFileBytes"`
	HotDiskBudgetBytes  int64    `json:"hotDiskBudgetBytes"`
	GCGracePeriod       Duration `json:"gcGracePeriod"`
	SyncTimeout         Duration `json:"syncTimeout"`
	MaxIndexBytes       int64    `json:"maxIndexBytes"`
	MaxAssetBytes       int64    `json:"maxAssetBytes"`

	// Static landing-page sync (goroutine inside `serve` or one-shot `sync-landing`)
	LandingRoot            string   `json:"landingRoot,omitempty"`
	LandingTarballURL      string   `json:"landingTarballUrl,omitempty"`
	LandingSHA256URL       string   `json:"landingSha256Url,omitempty"`
	LandingGitRepo         string   `json:"landingGitRepo,omitempty"`
	LandingGitBranch       string   `json:"landingGitBranch,omitempty"`
	LandingSyncInterval    Duration `json:"landingSyncInterval"`
	LandingKeepReleases    int      `json:"landingKeepReleases"`
	LandingMaxTarballBytes int64    `json:"landingMaxTarballBytes"`

	// HTTP routing & adaptive bandwidth policy
	HotRedirectBase          string   `json:"hotRedirectBase"`
	ServeStatic              bool     `json:"serveStatic"`
	TrustProxyHeaders        bool     `json:"trustProxyHeaders"`
	AllowLoopbackUpstream    bool     `json:"allowLoopbackUpstream"`
	MaxRedirects             int      `json:"maxRedirects"`
	UpstreamHeaderTimeout    Duration `json:"upstreamHeaderTimeout"`
	MaxColdConcurrency       int      `json:"maxColdConcurrency"`
	MaxColdPerIP             int      `json:"maxColdPerIP"`
	HotPriorityWindow        Duration `json:"hotPriorityWindow"`
	ContendedColdBytesPerSec int64    `json:"contendedColdBytesPerSec"`
	MultiColdBytesPerSec     int64    `json:"multiColdBytesPerSec"`
	DailyColdLimitBytes      int64    `json:"dailyColdLimitBytes"`
	UserAgent                string   `json:"userAgent"`
}

// DefaultConfig returns production defaults tuned for a 1 vCPU / 2 GB RAM / 24 GB disk node:
// unlimited speed for idle/solo large (e.g. 30 GB) downloads; yields to hot small packages when busy.
func DefaultConfig() Config {
	return Config{
		ListenAddr:               "127.0.0.1:8787",
		DataDir:                  "/srv/penguin",
		IndexSourceURL:           "https://github.com/Prism-Shadow/penguin-harness-plugins/releases/download/nightly/index.json",
		IndexSyncInterval:        Duration(10 * time.Minute),
		MirrorAssets:             true,
		HotVersionsPerPkg:        2,
		HotMaxFileBytes:          128 * 1024 * 1024,       // 128 MiB hot-disk cutoff (larger files stream cold at full speed)
		HotDiskBudgetBytes:       12 * 1024 * 1024 * 1024, // 12 GiB hot-disk budget
		GCGracePeriod:            Duration(24 * time.Hour),
		SyncTimeout:              Duration(15 * time.Minute),
		MaxIndexBytes:            32 * 1024 * 1024,
		MaxAssetBytes:            4 * 1024 * 1024,
		LandingGitBranch:         "gh-pages",
		LandingSyncInterval:      Duration(15 * time.Minute),
		LandingKeepReleases:      3,
		LandingMaxTarballBytes:   256 * 1024 * 1024,
		HotRedirectBase:          "/blob",
		TrustProxyHeaders:        true,
		MaxRedirects:             10,
		UpstreamHeaderTimeout:    Duration(30 * time.Second),
		MaxColdConcurrency:       16,
		MaxColdPerIP:             2,
		HotPriorityWindow:        Duration(5 * time.Second),
		ContendedColdBytesPerSec: 8 * 1024 * 1024, // 8 MiB/s when hot packages are active; unlimited when idle
		MultiColdBytesPerSec:     0,               // 0 = unlimited (let BBR/fq fairly share line speed)
		DailyColdLimitBytes:      0,               // 0 = unlimited (never blocks 30 GB model binaries)
		UserAgent:                "penguin-registry/1.0 (+https://github.com/Prism-Shadow/penguin-harness-plugins)",
	}
}

// LoadConfig reads a JSON config file over DefaultConfig and normalizes derived paths.
// If path is empty, DefaultConfig() is normalized and returned.
func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read config %s: %w", path, err)
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil {
			return cfg, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	cfg.Normalize()
	if cfg.MaxColdConcurrency < 1 || cfg.MaxColdPerIP < 1 {
		return cfg, fmt.Errorf("maxColdConcurrency and maxColdPerIP must be >= 1")
	}
	return cfg, nil
}

// Normalize fills in derived paths and trims trailing slashes.
func (c *Config) Normalize() {
	if c.DataDir == "" {
		c.DataDir = "/srv/penguin"
	}
	if c.IndexDir == "" {
		c.IndexDir = filepath.Join(c.DataDir, "index", "current")
	}
	if c.BlobsDir == "" {
		c.BlobsDir = filepath.Join(c.DataDir, "blob")
	}
	if c.StateDir == "" {
		c.StateDir = filepath.Join(c.DataDir, "state")
	}
	if c.LandingRoot == "" {
		c.LandingRoot = filepath.Join(c.DataDir, "landing")
	}
	c.AssetsPublicBaseURL = strings.TrimRight(c.AssetsPublicBaseURL, "/")
	c.HotRedirectBase = strings.TrimRight(c.HotRedirectBase, "/")
}

func (c Config) IndexFilePath() string {
	return filepath.Join(c.IndexDir, "index.json")
}
