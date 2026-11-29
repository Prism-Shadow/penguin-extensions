package registry

import (
	"crypto/sha256"
	"encoding/hex"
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
	IndexSourceURL     string   `json:"indexSourceUrl"`
	IndexSyncInterval  Duration `json:"indexSyncInterval"`
	IndexMaxAge        Duration `json:"indexMaxAge"`
	MaxIndexBytes      int64    `json:"maxIndexBytes"`
	MaxIndexEntries    int      `json:"maxIndexEntries"`
	HotVersionsPerPkg  int      `json:"hotVersionsPerPkg"`
	HotMaxFileBytes    int64    `json:"hotMaxFileBytes"`
	HotDiskBudgetBytes int64    `json:"hotDiskBudgetBytes"`
	MinFreeDiskBytes   int64    `json:"minFreeDiskBytes"`
	GCGracePeriod      Duration `json:"gcGracePeriod"`
	SyncTimeout        Duration `json:"syncTimeout"`

	// Static landing-page sync (immutable CI .tar.gz + pinned .sha256)
	LandingRoot             string   `json:"landingRoot,omitempty"`
	LandingTarballURL       string   `json:"landingTarballUrl,omitempty"`
	LandingSHA256URL        string   `json:"landingSha256Url,omitempty"`
	LandingSyncInterval     Duration `json:"landingSyncInterval"`
	LandingKeepReleases     int      `json:"landingKeepReleases"`
	LandingMaxTarballBytes  int64    `json:"landingMaxTarballBytes"`
	LandingMaxExpandedBytes int64    `json:"landingMaxExpandedBytes"`
	LandingMaxFiles         int      `json:"landingMaxFiles"`

	// HTTP routing, outbound transport & adaptive bandwidth policy
	TrustProxyHeaders        bool     `json:"trustProxyHeaders"`
	AllowLoopbackUpstream    bool     `json:"allowLoopbackUpstream"`
	MaxRedirects             int      `json:"maxRedirects"`
	UpstreamHeaderTimeout    Duration `json:"upstreamHeaderTimeout"`
	StreamStallTimeout       Duration `json:"streamStallTimeout"`
	MaxIndexConcurrency      int      `json:"maxIndexConcurrency"`
	MaxHotConcurrency        int      `json:"maxHotConcurrency"`
	MaxHotPerIP              int      `json:"maxHotPerIP"`
	MaxColdConcurrency       int      `json:"maxColdConcurrency"`
	MaxColdPerIP             int      `json:"maxColdPerIP"`
	HotHysteresis            Duration `json:"hotHysteresis"`
	ContendedColdBytesPerSec int64    `json:"contendedColdBytesPerSec"`
	ShutdownTimeout          Duration `json:"shutdownTimeout"`
	UserAgent                string   `json:"userAgent"`
}

func DefaultConfig() Config {
	return Config{
		ListenAddr:               "127.0.0.1:8787",
		DataDir:                  "/srv/penguin",
		IndexSourceURL:           "https://github.com/Prism-Shadow/penguin-harness-plugins/releases/download/nightly/index.json",
		IndexSyncInterval:        Duration(10 * time.Minute),
		IndexMaxAge:              Duration(2 * time.Hour),
		MaxIndexBytes:            8 * 1024 * 1024,
		MaxIndexEntries:          10000,
		HotVersionsPerPkg:        2,
		HotMaxFileBytes:          128 * 1024 * 1024,
		HotDiskBudgetBytes:       12 * 1024 * 1024 * 1024,
		MinFreeDiskBytes:         2 * 1024 * 1024 * 1024,
		GCGracePeriod:            Duration(24 * time.Hour),
		SyncTimeout:              Duration(15 * time.Minute),
		LandingSyncInterval:      Duration(15 * time.Minute),
		LandingKeepReleases:      3,
		LandingMaxTarballBytes:   128 * 1024 * 1024,
		LandingMaxExpandedBytes:  256 * 1024 * 1024,
		LandingMaxFiles:          10000,
		TrustProxyHeaders:        true,
		MaxRedirects:             10,
		UpstreamHeaderTimeout:    Duration(15 * time.Second),
		StreamStallTimeout:       Duration(25 * time.Second),
		MaxIndexConcurrency:      16,
		MaxHotConcurrency:        64,
		MaxHotPerIP:              8,
		MaxColdConcurrency:       16,
		MaxColdPerIP:             2,
		HotHysteresis:            Duration(3 * time.Second),
		ContendedColdBytesPerSec: 4 * 1024 * 1024, // 4 MiB/s while hot GET bytes actively move; unlimited when idle
		ShutdownTimeout:          Duration(30 * time.Second),
		UserAgent:                "penguin-registry/1.0 (+https://github.com/Prism-Shadow/penguin-harness-plugins)",
	}
}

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
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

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
	if abs, err := filepath.Abs(c.LandingRoot); err == nil {
		c.LandingRoot = abs
	}
}

func (c Config) Validate() error {
	if c.ListenAddr == "" {
		return fmt.Errorf("listenAddr is required")
	}
	if c.MaxIndexConcurrency < 1 || c.MaxHotConcurrency < 1 || c.MaxHotPerIP < 1 || c.MaxColdConcurrency < 1 || c.MaxColdPerIP < 1 {
		return fmt.Errorf("concurrency limits must be >= 1")
	}
	if c.MaxHotPerIP > c.MaxHotConcurrency {
		return fmt.Errorf("maxHotPerIP (%d) must be <= maxHotConcurrency (%d)", c.MaxHotPerIP, c.MaxHotConcurrency)
	}
	if c.MaxColdPerIP > c.MaxColdConcurrency {
		return fmt.Errorf("maxColdPerIP (%d) must be <= maxColdConcurrency (%d)", c.MaxColdPerIP, c.MaxColdConcurrency)
	}
	if c.MaxIndexBytes <= 0 || c.MaxIndexEntries <= 0 {
		return fmt.Errorf("maxIndexBytes and maxIndexEntries must be > 0")
	}
	if c.UpstreamHeaderTimeout.Std() <= 0 || c.StreamStallTimeout.Std() <= 0 {
		return fmt.Errorf("upstreamHeaderTimeout and streamStallTimeout must be > 0")
	}
	if c.MaxRedirects < 0 || c.MaxRedirects > 10 {
		return fmt.Errorf("maxRedirects must be in [0, 10]")
	}
	if c.HotVersionsPerPkg < 0 || c.HotMaxFileBytes < 0 || c.HotDiskBudgetBytes < 0 || c.MinFreeDiskBytes < 0 {
		return fmt.Errorf("hot disk settings must be non-negative")
	}
	if c.ContendedColdBytesPerSec < 0 {
		return fmt.Errorf("contendedColdBytesPerSec must be non-negative")
	}
	if c.LandingKeepReleases < 1 {
		return fmt.Errorf("landingKeepReleases must be >= 1")
	}
	if (c.LandingTarballURL == "") != (c.LandingSHA256URL == "") {
		return fmt.Errorf("landingTarballUrl and landingSha256Url must both be set or both empty")
	}
	return nil
}

// IndexFilePath scopes the persisted snapshot file to the configured IndexSourceURL so
// switching authorities (or rolling back a failed deploy with a different source) can never
// load another authority's cached allowlist.
func (c Config) IndexFilePath() string {
	if c.IndexSourceURL == "" {
		return filepath.Join(c.IndexDir, "index.json")
	}
	sum := sha256.Sum256([]byte(c.IndexSourceURL))
	return filepath.Join(c.IndexDir, "index-"+hex.EncodeToString(sum[:8])+".json")
}
