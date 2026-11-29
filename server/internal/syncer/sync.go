package syncer

import (
	"context"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/config"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/index"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/proxy"
)

// Report summarizes one sync run.
type Report struct {
	EntriesTotal     int   `json:"entriesTotal"`
	HotDesired       int   `json:"hotDesired"`
	HotAlreadyCached int   `json:"hotAlreadyCached"`
	HotDownloaded    int   `json:"hotDownloaded"`
	HotSkippedSize   int   `json:"hotSkippedSize"`
	HotSkippedBudget int   `json:"hotSkippedBudget"`
	HotFailed        int   `json:"hotFailed"`
	AssetsCached     int   `json:"assetsCached"`
	AssetsDownloaded int   `json:"assetsDownloaded"`
	GCDeleted        int   `json:"gcDeleted"`
	HotTotalBytes    int64 `json:"hotTotalBytes"`
}

// Syncer updates index.json, optional card assets, and verified hot blobs.
type Syncer struct {
	cfg      config.Config
	upstream *proxy.UpstreamClient
	logger   *slog.Logger
	now      func() time.Time
	mu       sync.Mutex
}

// New creates a Syncer with the provided configuration.
func New(cfg config.Config, logger *slog.Logger) *Syncer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Syncer{
		cfg: cfg,
		upstream: proxy.NewUpstreamClient(
			cfg.UpstreamHeaderTimeout,
			cfg.MaxRedirects,
			cfg.AllowLoopbackUpstream,
			cfg.UserAgent,
		),
		logger: logger,
		now:    func() time.Time { return time.Now().UTC() },
	}
}

// Run executes a full atomic index + asset + hot-blob sync and GC pass.
func (s *Syncer) Run(ctx context.Context) (Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rep Report
	for _, dir := range []string{s.cfg.IndexDir, s.cfg.BlobsDir, filepath.Join(s.cfg.BlobsDir, ".tmp"), s.cfg.StateDir} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return rep, fmt.Errorf("create dir %s: %w", dir, err)
		}
	}

	rawIndex, err := s.fetchBytes(ctx, s.cfg.IndexSourceURL, s.cfg.MaxIndexBytes)
	if err != nil {
		return rep, fmt.Errorf("fetch index from %s: %w", s.cfg.IndexSourceURL, err)
	}
	entries, err := index.ParseDocument(rawIndex)
	if err != nil {
		return rep, fmt.Errorf("validate upstream index.json: %w", err)
	}
	if len(entries) == 0 {
		return rep, errors.New("refusing to publish empty upstream index.json")
	}
	rep.EntriesTotal = len(entries)

	finalIndexBytes := rawIndex
	if s.cfg.MirrorAssets {
		rewritten, cached, downloaded, assetErr := s.syncAssets(ctx, rawIndex, entries)
		if assetErr != nil {
			s.logger.Warn("asset sync encountered errors; keeping original asset urls", "err", assetErr)
		} else {
			rep.AssetsCached = cached
			rep.AssetsDownloaded = downloaded
			if rewritten != nil {
				finalIndexBytes = rewritten
			}
		}
	}

	if err := atomicWriteFile(s.cfg.IndexFilePath(), finalIndexBytes, 0o644); err != nil {
		return rep, fmt.Errorf("write index.json: %w", err)
	}

	// Plan desired hot set: top N versions per package, deduplicated by sha512 key.
	desired := planHotBlobs(entries, s.cfg.HotVersionsPerPkg)
	rep.HotDesired = len(desired)

	desiredKeys := make(map[string]struct{}, len(desired))
	for _, d := range desired {
		desiredKeys[d.Key] = struct{}{}
	}

	// Measure existing hot blobs currently on disk.
	var usedBytes int64
	existingSizes := make(map[string]int64)
	if dirEntries, err := os.ReadDir(s.cfg.BlobsDir); err == nil {
		for _, de := range dirEntries {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".tgz") {
				continue
			}
			info, statErr := de.Info()
			if statErr != nil || !info.Mode().IsRegular() {
				continue
			}
			key := strings.TrimSuffix(de.Name(), ".tgz")
			existingSizes[key] = info.Size()
			usedBytes += info.Size()
		}
	}

	for _, target := range desired {
		if _, ok := existingSizes[target.Key]; ok {
			rep.HotAlreadyCached++
			continue
		}
		if s.cfg.HotDiskBudgetBytes > 0 && usedBytes >= s.cfg.HotDiskBudgetBytes {
			rep.HotSkippedBudget++
			s.logger.Info("skipping hot blob (disk budget full)", "pkg", target.Name, "version", target.Version, "usedBytes", usedBytes)
			continue
		}

		size, outcome, dlErr := s.downloadHotBlob(ctx, target, usedBytes)
		switch outcome {
		case outcomeDownloaded:
			rep.HotDownloaded++
			usedBytes += size
			existingSizes[target.Key] = size
		case outcomeSkippedSize:
			rep.HotSkippedSize++
		case outcomeSkippedBudget:
			rep.HotSkippedBudget++
		default:
			rep.HotFailed++
			s.logger.Warn("failed to cache hot blob; entry remains available via cold stream",
				"pkg", target.Name, "version", target.Version, "err", dlErr)
		}
	}

	deleted, reclaimed := s.gcBlobs(desiredKeys)
	rep.GCDeleted = deleted
	rep.HotTotalBytes = usedBytes - reclaimed
	if rep.HotTotalBytes < 0 {
		rep.HotTotalBytes = 0
	}

	s.signalReload()
	return rep, nil
}

type hotTarget struct {
	Name      string
	Version   string
	Integrity string
	Key       string
	Channels  []index.Channel
}

func planHotBlobs(entries []index.Entry, versionsPerPkg int) []hotTarget {
	if versionsPerPkg <= 0 {
		return nil
	}
	byPkg := make(map[string][]index.Entry)
	pkgNames := make([]string, 0)
	for _, e := range entries {
		if e.Integrity == "" || len(e.Channels) == 0 {
			continue
		}
		if _, ok := byPkg[e.Name]; !ok {
			pkgNames = append(pkgNames, e.Name)
		}
		byPkg[e.Name] = append(byPkg[e.Name], e)
	}
	sort.Strings(pkgNames)

	seenKeys := make(map[string]struct{})
	var targets []hotTarget
	for _, pkg := range pkgNames {
		list := byPkg[pkg]
		sort.Slice(list, func(i, j int) bool {
			if cmp := index.CompareSemver(list[i].Version, list[j].Version); cmp != 0 {
				return cmp > 0 // newest first
			}
			return list[i].Integrity < list[j].Integrity
		})
		limit := versionsPerPkg
		if limit > len(list) {
			limit = len(list)
		}
		for _, e := range list[:limit] {
			key, err := index.BlobKeyFromIntegrity(e.Integrity)
			if err != nil {
				continue
			}
			if _, dup := seenKeys[key]; dup {
				continue
			}
			seenKeys[key] = struct{}{}
			targets = append(targets, hotTarget{
				Name:      e.Name,
				Version:   e.Version,
				Integrity: e.Integrity,
				Key:       key,
				Channels:  prioritizeChannels(e.Channels),
			})
		}
	}
	return targets
}

// prioritizeChannels tries github/direct channels first, then npm, preserving relative order otherwise.
func prioritizeChannels(channels []index.Channel) []index.Channel {
	out := make([]index.Channel, 0, len(channels))
	for _, ch := range channels {
		if ch.URL != "" && ch.Kind == "github" {
			out = append(out, ch)
		}
	}
	for _, ch := range channels {
		if ch.URL != "" && ch.Kind != "github" {
			out = append(out, ch)
		}
	}
	return out
}

type downloadOutcome int

const (
	outcomeFailed downloadOutcome = iota
	outcomeDownloaded
	outcomeSkippedSize
	outcomeSkippedBudget
)

func (s *Syncer) downloadHotBlob(ctx context.Context, target hotTarget, usedBytes int64) (int64, downloadOutcome, error) {
	finalPath, err := index.HotBlobPath(s.cfg.BlobsDir, target.Key)
	if err != nil {
		return 0, outcomeFailed, err
	}
	tmpDir := filepath.Join(s.cfg.BlobsDir, ".tmp")

	var lastErr error
	for _, ch := range target.Channels {
		resp, err := s.upstream.Do(ctx, http.MethodGet, ch.URL)
		if err != nil {
			lastErr = fmt.Errorf("%s (%s): %w", ch.Kind, ch.URL, err)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("%s (%s): HTTP %d", ch.Kind, ch.URL, resp.StatusCode)
			continue
		}
		if enc := strings.TrimSpace(strings.ToLower(resp.Header.Get("Content-Encoding"))); enc != "" && enc != "identity" {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("%s (%s): unexpected Content-Encoding %q", ch.Kind, ch.URL, enc)
			continue
		}
		if resp.ContentLength > 0 {
			if s.cfg.HotMaxFileBytes > 0 && resp.ContentLength > s.cfg.HotMaxFileBytes {
				_ = resp.Body.Close()
				s.logger.Info("skipping hot blob (exceeds per-file hot threshold)",
					"pkg", target.Name, "version", target.Version, "bytes", resp.ContentLength, "limit", s.cfg.HotMaxFileBytes)
				return 0, outcomeSkippedSize, nil
			}
			if s.cfg.HotDiskBudgetBytes > 0 && usedBytes+resp.ContentLength > s.cfg.HotDiskBudgetBytes {
				_ = resp.Body.Close()
				s.logger.Info("skipping hot blob (exceeds hot disk budget)",
					"pkg", target.Name, "version", target.Version, "bytes", resp.ContentLength, "used", usedBytes, "budget", s.cfg.HotDiskBudgetBytes)
				return 0, outcomeSkippedBudget, nil
			}
		}

		tmpFile, err := os.CreateTemp(tmpDir, target.Key+".*.tmp")
		if err != nil {
			_ = resp.Body.Close()
			return 0, outcomeFailed, fmt.Errorf("create temp file: %w", err)
		}
		tmpPath := tmpFile.Name()

		written, sum, streamOutcome, streamErr := s.streamToFileAndHash(resp.Body, tmpFile, usedBytes)
		_ = resp.Body.Close()
		if streamErr != nil || streamOutcome != outcomeDownloaded {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			if streamOutcome == outcomeSkippedSize || streamOutcome == outcomeSkippedBudget {
				return 0, streamOutcome, nil
			}
			lastErr = fmt.Errorf("%s (%s): %w", ch.Kind, ch.URL, streamErr)
			continue
		}

		gotIntegrity := index.IntegrityFromDigest(sum)
		if gotIntegrity != target.Integrity {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("%s (%s): sha512 mismatch (got %s, want %s)", ch.Kind, ch.URL, gotIntegrity, target.Integrity)
			continue
		}
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return 0, outcomeFailed, fmt.Errorf("fsync temp blob: %w", err)
		}
		if err := tmpFile.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return 0, outcomeFailed, fmt.Errorf("close temp blob: %w", err)
		}
		if err := os.Chmod(tmpPath, 0o644); err != nil {
			_ = os.Remove(tmpPath)
			return 0, outcomeFailed, fmt.Errorf("chmod temp blob: %w", err)
		}
		if err := os.Rename(tmpPath, finalPath); err != nil {
			_ = os.Remove(tmpPath)
			return 0, outcomeFailed, fmt.Errorf("rename verified blob: %w", err)
		}
		s.logger.Info("cached verified hot blob", "pkg", target.Name, "version", target.Version, "bytes", written, "channel", ch.Kind)
		return written, outcomeDownloaded, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no usable channels")
	}
	return 0, outcomeFailed, lastErr
}

func (s *Syncer) streamToFileAndHash(body io.Reader, dst *os.File, usedBytes int64) (int64, [sha512.Size]byte, downloadOutcome, error) {
	h := sha512.New()
	buf := make([]byte, 64*1024)
	var total int64
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			total += int64(n)
			if s.cfg.HotMaxFileBytes > 0 && total > s.cfg.HotMaxFileBytes {
				return total, [sha512.Size]byte{}, outcomeSkippedSize, nil
			}
			if s.cfg.HotDiskBudgetBytes > 0 && usedBytes+total > s.cfg.HotDiskBudgetBytes {
				return total, [sha512.Size]byte{}, outcomeSkippedBudget, nil
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return total, [sha512.Size]byte{}, outcomeFailed, err
			}
			_, _ = h.Write(buf[:n])
		}
		if readErr == io.EOF {
			var sum [sha512.Size]byte
			h.Sum(sum[:0])
			return total, sum, outcomeDownloaded, nil
		}
		if readErr != nil {
			return total, [sha512.Size]byte{}, outcomeFailed, readErr
		}
	}
}

func (s *Syncer) syncAssets(ctx context.Context, rawIndex []byte, entries []index.Entry) ([]byte, int, int, error) {
	var rawRows []map[string]json.RawMessage
	if err := json.Unmarshal(rawIndex, &rawRows); err != nil {
		return nil, 0, 0, err
	}
	if len(rawRows) != len(entries) {
		return nil, 0, 0, errors.New("raw index row count mismatch")
	}

	assetsRoot := filepath.Join(s.cfg.IndexDir, "assets")
	if err := os.MkdirAll(assetsRoot, 0o755); err != nil {
		return nil, 0, 0, err
	}

	cached := 0
	downloaded := 0
	rewrote := false

	for i, e := range entries {
		if e.Integrity == "" {
			continue
		}
		key, err := index.BlobKeyFromIntegrity(e.Integrity)
		if err != nil {
			continue
		}
		for _, pair := range []struct {
			field    string
			srcURL   string
			filename string
		}{
			{"icon", e.Icon, "icon.svg"},
			{"readme", e.Readme, "README.md"},
		} {
			if pair.srcURL == "" || (!strings.HasPrefix(pair.srcURL, "https://") && !strings.HasPrefix(pair.srcURL, "http://")) {
				continue
			}
			relPath := filepath.Join("by-key", key, pair.filename)
			dstPath := filepath.Join(assetsRoot, relPath)
			if _, statErr := os.Stat(dstPath); statErr == nil {
				cached++
			} else {
				data, fetchErr := s.fetchBytes(ctx, pair.srcURL, s.cfg.MaxAssetBytes)
				if fetchErr != nil {
					s.logger.Warn("failed to mirror entry asset", "pkg", e.Name, "field", pair.field, "url", pair.srcURL, "err", fetchErr)
					continue
				}
				if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
					continue
				}
				if err := atomicWriteFile(dstPath, data, 0o644); err != nil {
					continue
				}
				downloaded++
			}

			if s.cfg.AssetsPublicBaseURL != "" {
				publicURL := s.cfg.AssetsPublicBaseURL + "/assets/by-key/" + key + "/" + pair.filename
				encoded, err := json.Marshal(publicURL)
				if err == nil {
					rawRows[i][pair.field] = encoded
					rewrote = true
				}
			}
		}
	}

	if !rewrote {
		return nil, cached, downloaded, nil
	}
	out, err := json.Marshal(rawRows)
	return out, cached, downloaded, err
}

func (s *Syncer) gcBlobs(desiredKeys map[string]struct{}) (deleted int, reclaimed int64) {
	now := s.now()
	// 1. Clean stale .tmp files older than 1 hour.
	tmpDir := filepath.Join(s.cfg.BlobsDir, ".tmp")
	if tmpEntries, err := os.ReadDir(tmpDir); err == nil {
		for _, de := range tmpEntries {
			if info, err := de.Info(); err == nil && now.Sub(info.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(tmpDir, de.Name()))
			}
		}
	}

	// 2. Track and expire non-hot blobs after GCGracePeriod.
	markPath := filepath.Join(s.cfg.StateDir, "gc-marked.json")
	marked := make(map[string]time.Time)
	if raw, err := os.ReadFile(markPath); err == nil {
		_ = json.Unmarshal(raw, &marked)
	}

	nextMarked := make(map[string]time.Time)
	dirEntries, err := os.ReadDir(s.cfg.BlobsDir)
	if err != nil {
		return 0, 0
	}
	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".tgz") {
			continue
		}
		key := strings.TrimSuffix(de.Name(), ".tgz")
		if _, keep := desiredKeys[key]; keep {
			continue
		}
		firstUnwanted, ok := marked[key]
		if !ok {
			firstUnwanted = now
		}
		if now.Sub(firstUnwanted) >= s.cfg.GCGracePeriod {
			fullPath := filepath.Join(s.cfg.BlobsDir, de.Name())
			var sz int64
			if info, err := de.Info(); err == nil {
				sz = info.Size()
			}
			if err := os.Remove(fullPath); err == nil {
				deleted++
				reclaimed += sz
				s.logger.Info("gc removed expired blob", "key", key, "bytes", sz)
			}
		} else {
			nextMarked[key] = firstUnwanted
		}
	}
	if data, err := json.Marshal(nextMarked); err == nil {
		_ = atomicWriteFile(markPath, data, 0o644)
	}
	return deleted, reclaimed
}

func (s *Syncer) fetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	if strings.HasPrefix(rawURL, "file://") {
		p := strings.TrimPrefix(rawURL, "file://")
		return os.ReadFile(p)
	}
	resp, err := s.upstream.Do(ctx, http.MethodGet, rawURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("response size %d exceeds limit %d", resp.ContentLength, maxBytes)
	}
	var r io.Reader = resp.Body
	if maxBytes > 0 {
		r = io.LimitReader(resp.Body, maxBytes+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response exceeded limit %d bytes", maxBytes)
	}
	return data, nil
}

func (s *Syncer) signalReload() {
	if s.cfg.PIDFile == "" {
		return
	}
	raw, err := os.ReadFile(s.cfg.PIDFile)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return
	}
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		s.logger.Debug("could not signal running server for reload", "pid", pid, "err", err)
	} else {
		s.logger.Info("sent SIGHUP to reload active index", "pid", pid)
	}
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
