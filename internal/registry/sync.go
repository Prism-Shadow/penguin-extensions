package registry

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const perBlobWarmTimeout = 2 * time.Minute

type IndexSyncReport struct {
	EntriesTotal     int   `json:"entriesTotal"`
	HotDesired       int   `json:"hotDesired"`
	HotAlreadyCached int   `json:"hotAlreadyCached"`
	HotDownloaded    int   `json:"hotDownloaded"`
	HotSkippedSize   int   `json:"hotSkippedSize"`
	HotSkippedBudget int   `json:"hotSkippedBudget"`
	HotFailed        int   `json:"hotFailed"`
	GCDeleted        int   `json:"gcDeleted"`
	HotBlobCount     int   `json:"hotBlobCount"`
	HotTotalBytes    int64 `json:"hotTotalBytes"`
}

type IndexSyncer struct {
	cfg      Config
	state    *StateDB
	upstream *UpstreamClient
	logger   *slog.Logger
	now      func() time.Time
	pubMu    sync.Mutex
	warmMu   sync.Mutex
}

func NewIndexSyncer(cfg Config, state *StateDB, logger *slog.Logger) *IndexSyncer {
	if logger == nil {
		logger = slog.Default()
	}
	return &IndexSyncer{
		cfg:      cfg,
		state:    state,
		upstream: NewUpstreamClient(cfg),
		logger:   logger,
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// PublishIndex fetches, validates, and durably persists
// index.json into SQLite scoped to IndexSourceURL, returning the new Snapshot independently of blob warming.
func (s *IndexSyncer) PublishIndex(ctx context.Context) (*Snapshot, error) {
	if s.state == nil {
		return nil, errors.New("state db is required")
	}
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	snap, err := s.fetchAndBuildSnapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch index: %w", err)
	}
	if err := s.state.SaveIndexSnapshot(ctx, s.cfg.IndexSourceURL, snap.RawJSON, snap.UpdatedAt); err != nil {
		return nil, fmt.Errorf("save index snapshot: %w", err)
	}
	return snap, nil
}

// WarmAndGC runs GC, enforces the hot-disk budget + free-space reserve, and caches verified hot blobs.
func (s *IndexSyncer) WarmAndGC(ctx context.Context, snap *Snapshot) (IndexSyncReport, error) {
	s.warmMu.Lock()
	defer s.warmMu.Unlock()

	var rep IndexSyncReport
	if snap == nil {
		return rep, nil
	}
	rep.EntriesTotal = len(snap.Entries)
	if s.state == nil {
		return rep, errors.New("state db is required")
	}
	for _, dir := range []string{s.cfg.BlobsDir, filepath.Join(s.cfg.BlobsDir, ".tmp")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return rep, err
		}
	}

	desired := planHotBlobs(snap.Entries, s.cfg.HotVersionsPerPkg)
	rep.HotDesired = len(desired)
	desiredRank := make(map[string]int, len(desired))
	for i, d := range desired {
		desiredRank[d.key] = i
	}

	deleted, existing, usedBytes, err := s.gcAndEnforceBudget(ctx, desiredRank)
	if err != nil {
		return rep, err
	}
	rep.GCDeleted = deleted

	for _, target := range desired {
		if ctx.Err() != nil {
			break
		}
		if _, ok := existing[target.key]; ok {
			rep.HotAlreadyCached++
			if target.hasAssets {
				if aerr := EnsureAssetsFromHotBlob(s.cfg.BlobsDir, s.cfg.AssetsDir, target.key); aerr != nil {
					s.logger.Warn("asset extraction from cached blob failed", "pkg", target.name, "version", target.version, "err", aerr)
				}
			}
			continue
		}
		if s.cfg.HotDiskBudgetBytes > 0 && usedBytes >= s.cfg.HotDiskBudgetBytes {
			rep.HotSkippedBudget++
			continue
		}
		if !hasFreeDiskSpace(s.cfg.BlobsDir, s.cfg.MinFreeDiskBytes) {
			rep.HotSkippedBudget++
			s.logger.Warn("skipping hot warming: filesystem free space below reserve", "reserve", s.cfg.MinFreeDiskBytes)
			break
		}

		// Bound each individual blob warm attempt so one stalled target cannot starve later packages.
		blobCtx, cancelBlob := context.WithTimeout(ctx, perBlobWarmTimeout)
		sz, outcome, dlErr := s.downloadHotBlob(blobCtx, target, usedBytes)
		cancelBlob()
		switch outcome {
		case dlOK:
			rep.HotDownloaded++
			usedBytes += sz
			existing[target.key] = sz
			if target.hasAssets {
				if aerr := EnsureAssetsFromHotBlob(s.cfg.BlobsDir, s.cfg.AssetsDir, target.key); aerr != nil {
					s.logger.Warn("asset extraction from downloaded blob failed", "pkg", target.name, "version", target.version, "err", aerr)
				}
			}
		case dlSkipSize:
			rep.HotSkippedSize++
		case dlSkipBudget:
			rep.HotSkippedBudget++
		default:
			rep.HotFailed++
			s.logger.Warn("hot blob warming failed; remains available via cold stream",
				"pkg", target.name, "version", target.version, "err", dlErr)
		}
	}

	pruneOrphanAssetDirs(s.cfg.AssetsDir, snap.ByKey)
	rep.HotBlobCount = len(existing)
	rep.HotTotalBytes = usedBytes
	return rep, nil
}

type hotTarget struct {
	name, version, integrity, key string
	channels                      []Channel
	hasAssets                     bool
}

func planHotBlobs(entries []Entry, perPkg int) []hotTarget {
	if perPkg <= 0 {
		return nil
	}
	byPkg := map[string][]Entry{}
	var pkgs []string
	for _, e := range entries {
		if _, ok := byPkg[e.Name]; !ok {
			pkgs = append(pkgs, e.Name)
		}
		byPkg[e.Name] = append(byPkg[e.Name], e)
	}
	sort.Strings(pkgs)
	seen := map[string]struct{}{}
	var out []hotTarget
	for _, pkg := range pkgs {
		list := byPkg[pkg]
		sort.Slice(list, func(i, j int) bool {
			if cmp := CompareSemver(list[i].Version, list[j].Version); cmp != 0 {
				return cmp > 0
			}
			return list[i].Integrity < list[j].Integrity
		})
		for _, e := range list[:min(perPkg, len(list))] {
			key, err := BlobKeyFromIntegrity(e.Integrity)
			if err != nil {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, hotTarget{e.Name, e.Version, e.Integrity, key, prioritizeChannels(e.Channels), e.Icon != "" || e.Readme != ""})
		}
	}
	return out
}

type dlOutcome int

const (
	dlFail dlOutcome = iota
	dlOK
	dlSkipSize
	dlSkipBudget
)

func (s *IndexSyncer) downloadHotBlob(ctx context.Context, target hotTarget, used int64) (int64, dlOutcome, error) {
	finalPath, err := HotBlobPath(s.cfg.BlobsDir, target.key)
	if err != nil {
		return 0, dlFail, err
	}
	tmpDir := filepath.Join(s.cfg.BlobsDir, ".tmp")
	var lastErr error

	for _, ch := range target.channels {
		resp, cancel, err := s.upstream.Do(ctx, http.MethodGet, ch.URL, time.Time{})
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			cancel()
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("%s HTTP %d", ch.Kind, resp.StatusCode)
			continue
		}
		if !hasNoTransferCompression(resp.Header) {
			cancel()
			_ = resp.Body.Close()
			lastErr = errors.New("upstream returned non-identity content-encoding")
			continue
		}
		if resp.ContentLength <= 0 {
			cancel()
			_ = resp.Body.Close()
			return 0, dlSkipSize, nil
		}
		if s.cfg.HotMaxFileBytes > 0 && resp.ContentLength > s.cfg.HotMaxFileBytes {
			cancel()
			_ = resp.Body.Close()
			return 0, dlSkipSize, nil
		}
		if s.cfg.HotDiskBudgetBytes > 0 && used+resp.ContentLength > s.cfg.HotDiskBudgetBytes {
			cancel()
			_ = resp.Body.Close()
			return 0, dlSkipBudget, nil
		}
		if !hasFreeDiskSpace(s.cfg.BlobsDir, s.cfg.MinFreeDiskBytes+resp.ContentLength) {
			cancel()
			_ = resp.Body.Close()
			return 0, dlSkipBudget, nil
		}

		f, err := os.CreateTemp(tmpDir, target.key+".*.tmp")
		if err != nil {
			cancel()
			_ = resp.Body.Close()
			return 0, dlFail, err
		}
		tmpPath := f.Name()

		h := sha512.New()
		limit := resp.ContentLength
		n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, limit+1))
		cancel()
		_ = resp.Body.Close()
		if copyErr != nil || n != limit {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("download truncated (%d vs %d): %v", n, limit, copyErr)
			continue
		}
		var sum [sha512.Size]byte
		h.Sum(sum[:0])
		if got := IntegrityFromDigest(sum); got != target.integrity {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			lastErr = errors.New("sha512 mismatch")
			continue
		}
		if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return 0, dlFail, err
		}
		if err := commitStagedFile(f, tmpPath, finalPath, 0o644); err != nil {
			return 0, dlFail, err
		}
		s.logger.Info("cached verified hot blob", "pkg", target.name, "version", target.version, "bytes", n)
		return n, dlOK, nil
	}
	return 0, dlFail, lastErr
}

func (s *IndexSyncer) gcAndEnforceBudget(ctx context.Context, desiredRank map[string]int) (deleted int, existing map[string]int64, usedBytes int64, err error) {
	now := s.now()
	existing = map[string]int64{}

	if tmpEntries, err := os.ReadDir(filepath.Join(s.cfg.BlobsDir, ".tmp")); err == nil {
		for _, de := range tmpEntries {
			_ = os.Remove(filepath.Join(s.cfg.BlobsDir, ".tmp", de.Name()))
		}
	}

	marked, err := s.state.LoadGCMarks(ctx)
	if err != nil {
		return 0, existing, 0, fmt.Errorf("load gc marks: %w", err)
	}
	nextMarked := map[string]time.Time{}

	existingPaths := map[string]string{}
	_ = filepath.WalkDir(s.cfg.BlobsDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if path != s.cfg.BlobsDir && d.Name() == ".tmp" {
				return filepath.SkipDir
			}
			return nil
		}
		key, ok := strings.CutSuffix(d.Name(), ".tgz")
		if !ok {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || !info.Mode().IsRegular() {
			return nil
		}
		// Remove any misplaced/legacy unsharded .tgz that does not match the canonical sharded path.
		expectedPath, perr := HotBlobPath(s.cfg.BlobsDir, key)
		if perr != nil || filepath.Clean(path) != expectedPath {
			if rmErr := os.Remove(path); rmErr == nil || os.IsNotExist(rmErr) {
				pruneEmptyShardDirs(s.cfg.BlobsDir, filepath.Dir(path))
				deleted++
			}
			return nil
		}
		if _, wanted := desiredRank[key]; wanted {
			existing[key] = info.Size()
			existingPaths[key] = path
			usedBytes += info.Size()
			return nil
		}
		since, seen := marked[key]
		if !seen {
			since = now
		}
		if now.Sub(since) >= s.cfg.GCGracePeriod.Std() {
			rmErr := os.Remove(path)
			if rmErr == nil || os.IsNotExist(rmErr) {
				pruneEmptyShardDirs(s.cfg.BlobsDir, filepath.Dir(path))
				deleted++
			} else {
				// Keep failed deletions counted in budget & marked for retry.
				nextMarked[key] = since
				existing[key] = info.Size()
				existingPaths[key] = path
				usedBytes += info.Size()
			}
		} else {
			nextMarked[key] = since
			existing[key] = info.Size()
			existingPaths[key] = path
			usedBytes += info.Size()
		}
		return nil
	})

	if s.cfg.HotDiskBudgetBytes > 0 && usedBytes > s.cfg.HotDiskBudgetBytes {
		type victim struct {
			key  string
			path string
			rank int
			size int64
		}
		var victims []victim
		for k, sz := range existing {
			rank, ok := desiredRank[k]
			if !ok {
				rank = 1 << 30
			}
			victims = append(victims, victim{k, existingPaths[k], rank, sz})
		}
		sort.Slice(victims, func(i, j int) bool { return victims[i].rank > victims[j].rank })
		for _, v := range victims {
			if usedBytes <= s.cfg.HotDiskBudgetBytes {
				break
			}
			rmErr := os.Remove(v.path)
			if rmErr == nil || os.IsNotExist(rmErr) {
				pruneEmptyShardDirs(s.cfg.BlobsDir, filepath.Dir(v.path))
				delete(existing, v.key)
				delete(nextMarked, v.key)
				usedBytes -= v.size
				deleted++
			}
		}
	}

	if err := s.state.ReplaceGCMarks(ctx, nextMarked); err != nil {
		return deleted, existing, usedBytes, fmt.Errorf("save gc marks: %w", err)
	}
	return deleted, existing, usedBytes, nil
}

func (s *IndexSyncer) fetchAndBuildSnapshot(ctx context.Context) (*Snapshot, error) {
	if p, isFile, err := localFilePath(s.cfg.IndexSourceURL); isFile {
		if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		return BuildSnapshotWithBase(raw, s.cfg.AllowLoopbackUpstream, s.cfg.PublicBaseURL)
	}
	resp, cancel, err := s.upstream.Do(ctx, http.MethodGet, s.cfg.IndexSourceURL, time.Time{})
	if err != nil {
		return nil, err
	}
	defer func() {
		cancel()
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return BuildSnapshotWithBase(raw, s.cfg.AllowLoopbackUpstream, s.cfg.PublicBaseURL)
}

func hasFreeDiskSpace(dir string, required int64) bool {
	if required <= 0 {
		return true
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return false // fail closed when free-space check fails
	}
	return uint64(st.Bavail)*uint64(st.Bsize) >= uint64(required)
}

func commitStagedFile(f *os.File, tmpPath, finalPath string, perm os.FileMode) error {
	if err := f.Chmod(perm); err != nil {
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
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	syncDir(filepath.Dir(finalPath))
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func pruneEmptyShardDirs(blobsDir, dir string) {
	root := filepath.Clean(blobsDir)
	for cur := filepath.Clean(dir); cur != root && strings.HasPrefix(cur, root+string(filepath.Separator)); cur = filepath.Dir(cur) {
		if os.Remove(cur) != nil {
			break
		}
	}
}
