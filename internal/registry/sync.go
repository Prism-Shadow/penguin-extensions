package registry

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
	"strings"
	"sync"
	"time"
)

type IndexSyncReport struct {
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

type IndexSyncer struct {
	cfg      Config
	upstream *UpstreamClient
	logger   *slog.Logger
	now      func() time.Time
	mu       sync.Mutex
}

func NewIndexSyncer(cfg Config, logger *slog.Logger) *IndexSyncer {
	if logger == nil {
		logger = slog.Default()
	}
	return &IndexSyncer{
		cfg:      cfg,
		upstream: NewUpstreamClient(cfg),
		logger:   logger,
		now:      func() time.Time { return time.Now().UTC() },
	}
}

func (s *IndexSyncer) Run(ctx context.Context) (IndexSyncReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var rep IndexSyncReport
	for _, dir := range []string{s.cfg.IndexDir, s.cfg.BlobsDir, filepath.Join(s.cfg.BlobsDir, ".tmp"), s.cfg.StateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return rep, err
		}
	}

	rawIndex, err := s.fetchBytes(ctx, s.cfg.IndexSourceURL, s.cfg.MaxIndexBytes)
	if err != nil {
		return rep, fmt.Errorf("fetch index: %w", err)
	}
	entries, err := ParseIndexDocument(rawIndex)
	if err != nil {
		return rep, err
	}
	if len(entries) == 0 {
		return rep, errors.New("refusing empty index.json")
	}
	rep.EntriesTotal = len(entries)

	finalIndex := rawIndex
	if s.cfg.MirrorAssets {
		if rewritten, cached, dl, aerr := s.syncAssets(ctx, rawIndex, entries); aerr == nil {
			rep.AssetsCached, rep.AssetsDownloaded = cached, dl
			if rewritten != nil {
				finalIndex = rewritten
			}
		}
	}
	if err := atomicWriteFile(s.cfg.IndexFilePath(), finalIndex, 0o644); err != nil {
		return rep, err
	}

	desired := planHotBlobs(entries, s.cfg.HotVersionsPerPkg)
	rep.HotDesired = len(desired)
	desiredKeys := make(map[string]struct{}, len(desired))
	for _, d := range desired {
		desiredKeys[d.key] = struct{}{}
	}

	var usedBytes int64
	existing := map[string]int64{}
	if des, err := os.ReadDir(s.cfg.BlobsDir); err == nil {
		for _, de := range des {
			if !de.IsDir() && strings.HasSuffix(de.Name(), ".tgz") {
				if info, err := de.Info(); err == nil && info.Mode().IsRegular() {
					existing[strings.TrimSuffix(de.Name(), ".tgz")] = info.Size()
					usedBytes += info.Size()
				}
			}
		}
	}

	for _, target := range desired {
		if _, ok := existing[target.key]; ok {
			rep.HotAlreadyCached++
			continue
		}
		if s.cfg.HotDiskBudgetBytes > 0 && usedBytes >= s.cfg.HotDiskBudgetBytes {
			rep.HotSkippedBudget++
			continue
		}
		sz, outcome, dlErr := s.downloadHotBlob(ctx, target, usedBytes)
		switch outcome {
		case dlOK:
			rep.HotDownloaded++
			usedBytes += sz
			existing[target.key] = sz
		case dlSkipSize:
			rep.HotSkippedSize++
		case dlSkipBudget:
			rep.HotSkippedBudget++
		default:
			rep.HotFailed++
			s.logger.Warn("hot blob sync failed; remains available via cold stream", "pkg", target.name, "version", target.version, "err", dlErr)
		}
	}

	deleted, reclaimed := s.gcBlobs(desiredKeys)
	rep.GCDeleted = deleted
	rep.HotTotalBytes = max(usedBytes-reclaimed, 0)
	return rep, nil
}

type hotTarget struct {
	name, version, integrity, key string
	channels                      []Channel
}

func planHotBlobs(entries []Entry, perPkg int) []hotTarget {
	if perPkg <= 0 {
		return nil
	}
	byPkg := map[string][]Entry{}
	var pkgs []string
	for _, e := range entries {
		if e.Integrity == "" || len(e.Channels) == 0 {
			continue
		}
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
			var chs []Channel
			for _, ch := range e.Channels {
				if ch.URL != "" && ch.Kind == "github" {
					chs = append(chs, ch)
				}
			}
			for _, ch := range e.Channels {
				if ch.URL != "" && ch.Kind != "github" {
					chs = append(chs, ch)
				}
			}
			out = append(out, hotTarget{e.Name, e.Version, e.Integrity, key, chs})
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
		resp, err := s.upstream.Do(ctx, http.MethodGet, ch.URL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("%s HTTP %d", ch.Kind, resp.StatusCode)
			continue
		}
		if enc := strings.TrimSpace(strings.ToLower(resp.Header.Get("Content-Encoding"))); enc != "" && enc != "identity" {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("unexpected Content-Encoding %q", enc)
			continue
		}
		if resp.ContentLength > 0 {
			if s.cfg.HotMaxFileBytes > 0 && resp.ContentLength > s.cfg.HotMaxFileBytes {
				_ = resp.Body.Close()
				return 0, dlSkipSize, nil
			}
			if s.cfg.HotDiskBudgetBytes > 0 && used+resp.ContentLength > s.cfg.HotDiskBudgetBytes {
				_ = resp.Body.Close()
				return 0, dlSkipBudget, nil
			}
		}

		f, err := os.CreateTemp(tmpDir, target.key+".*.tmp")
		if err != nil {
			_ = resp.Body.Close()
			return 0, dlFail, err
		}
		tmpPath := f.Name()

		h := sha512.New()
		buf := make([]byte, copyBufSize)
		var total int64
		outcome := dlOK
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				total += int64(n)
				if s.cfg.HotMaxFileBytes > 0 && total > s.cfg.HotMaxFileBytes {
					outcome = dlSkipSize
					break
				}
				if s.cfg.HotDiskBudgetBytes > 0 && used+total > s.cfg.HotDiskBudgetBytes {
					outcome = dlSkipBudget
					break
				}
				if _, werr := f.Write(buf[:n]); werr != nil {
					lastErr, outcome = werr, dlFail
					break
				}
				_, _ = h.Write(buf[:n])
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				lastErr, outcome = rerr, dlFail
				break
			}
		}
		_ = resp.Body.Close()
		if outcome != dlOK {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			if outcome == dlSkipSize || outcome == dlSkipBudget {
				return 0, outcome, nil
			}
			continue
		}

		var sum [sha512.Size]byte
		h.Sum(sum[:0])
		if got := IntegrityFromDigest(sum); got != target.integrity {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("sha512 mismatch: got %s want %s", got, target.integrity)
			continue
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return 0, dlFail, err
		}
		_ = f.Close()
		_ = os.Chmod(tmpPath, 0o644)
		if err := os.Rename(tmpPath, finalPath); err != nil {
			_ = os.Remove(tmpPath)
			return 0, dlFail, err
		}
		s.logger.Info("cached verified hot blob", "pkg", target.name, "version", target.version, "bytes", total)
		return total, dlOK, nil
	}
	return 0, dlFail, lastErr
}

func (s *IndexSyncer) syncAssets(ctx context.Context, rawIndex []byte, entries []Entry) ([]byte, int, int, error) {
	var rawRows []map[string]json.RawMessage
	if err := json.Unmarshal(rawIndex, &rawRows); err != nil || len(rawRows) != len(entries) {
		return nil, 0, 0, errors.New("raw index row mismatch")
	}
	assetsRoot := filepath.Join(s.cfg.IndexDir, "assets")
	cached, downloaded, rewrote := 0, 0, false
	for i, e := range entries {
		key, err := BlobKeyFromIntegrity(e.Integrity)
		if err != nil {
			continue
		}
		for _, item := range [2][3]string{{"icon", e.Icon, "icon.svg"}, {"readme", e.Readme, "README.md"}} {
			field, srcURL, file := item[0], item[1], item[2]
			if !strings.HasPrefix(srcURL, "https://") && !strings.HasPrefix(srcURL, "http://") {
				continue
			}
			dst := filepath.Join(assetsRoot, "by-key", key, file)
			if _, err := os.Stat(dst); err == nil {
				cached++
			} else {
				data, err := s.fetchBytes(ctx, srcURL, s.cfg.MaxAssetBytes)
				if err != nil {
					continue
				}
				if atomicWriteFile(dst, data, 0o644) == nil {
					downloaded++
				}
			}
			if s.cfg.AssetsPublicBaseURL != "" {
				if enc, err := json.Marshal(s.cfg.AssetsPublicBaseURL + "/assets/by-key/" + key + "/" + file); err == nil {
					rawRows[i][field] = enc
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

func (s *IndexSyncer) gcBlobs(desired map[string]struct{}) (deleted int, reclaimed int64) {
	now := s.now()
	if tmpEntries, err := os.ReadDir(filepath.Join(s.cfg.BlobsDir, ".tmp")); err == nil {
		for _, de := range tmpEntries {
			if info, err := de.Info(); err == nil && now.Sub(info.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(s.cfg.BlobsDir, ".tmp", de.Name()))
			}
		}
	}
	markPath := filepath.Join(s.cfg.StateDir, "gc-marked.json")
	marked := map[string]time.Time{}
	if raw, err := os.ReadFile(markPath); err == nil {
		_ = json.Unmarshal(raw, &marked)
	}
	next := map[string]time.Time{}
	if des, err := os.ReadDir(s.cfg.BlobsDir); err == nil {
		for _, de := range des {
			if de.IsDir() || !strings.HasSuffix(de.Name(), ".tgz") {
				continue
			}
			key := strings.TrimSuffix(de.Name(), ".tgz")
			if _, keep := desired[key]; keep {
				continue
			}
			since, ok := marked[key]
			if !ok {
				since = now
			}
			if now.Sub(since) >= s.cfg.GCGracePeriod.Std() {
				var sz int64
				if info, err := de.Info(); err == nil {
					sz = info.Size()
				}
				if os.Remove(filepath.Join(s.cfg.BlobsDir, de.Name())) == nil {
					deleted++
					reclaimed += sz
				}
			} else {
				next[key] = since
			}
		}
	}
	if raw, err := json.Marshal(next); err == nil {
		_ = atomicWriteFile(markPath, raw, 0o644)
	}
	return deleted, reclaimed
}

func (s *IndexSyncer) fetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	if strings.HasPrefix(rawURL, "file://") {
		return os.ReadFile(strings.TrimPrefix(rawURL, "file://"))
	}
	resp, err := s.upstream.Do(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	r := io.Reader(resp.Body)
	if maxBytes > 0 {
		if resp.ContentLength > maxBytes {
			return nil, fmt.Errorf("response %d exceeds limit %d", resp.ContentLength, maxBytes)
		}
		r = io.LimitReader(resp.Body, maxBytes+1)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("response exceeded %d bytes", maxBytes)
	}
	return data, nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	_ = f.Close()
	_ = os.Chmod(tmp, perm)
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
