package registry

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

type LandingSyncReport struct {
	Changed   bool   `json:"changed"`
	ReleaseID string `json:"releaseId,omitempty"`
	Pruned    int    `json:"pruned"`
}

// LandingSyncer pulls one immutable CI .tar.gz verified against a .sha256 sidecar,
// extracts into content-addressed releases/<sha256>/ via os.OpenRoot with strict decompressed,
// logical-file-size (anti-sparse-bomb), and entry-count bounds, fsyncs and records completion in SQLite,
// updates `previous` -> old `current` (so Caddy `try_files` serves in-flight hashed assets
// across swaps without transitive hardlinks), and atomically flips `current`.
type LandingSyncer struct {
	cfg      Config
	state    *StateDB
	upstream *UpstreamClient
	logger   *slog.Logger
	now      func() time.Time
	mu       sync.Mutex
}

func NewLandingSyncer(cfg Config, state *StateDB, logger *slog.Logger) *LandingSyncer {
	if logger == nil {
		logger = slog.Default()
	}
	return &LandingSyncer{
		cfg:      cfg,
		state:    state,
		upstream: NewUpstreamClient(cfg),
		logger:   logger,
		now:      func() time.Time { return time.Now().UTC() },
	}
}

func (s *LandingSyncer) Enabled() bool {
	return s.cfg.LandingTarballURL != "" && s.cfg.LandingSHA256URL != "" && s.cfg.LandingSyncInterval.Std() > 0
}

// IsReady returns true when landing is disabled, or when `current` resolves to a complete release.
func (s *LandingSyncer) IsReady() bool {
	if !s.Enabled() {
		return true
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(s.cfg.LandingRoot, "current"))
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return s.isCompleteRelease(ctx, resolved)
}

func (s *LandingSyncer) Run(ctx context.Context) (LandingSyncReport, error) {
	if !s.Enabled() {
		return LandingSyncReport{}, errors.New("landing sync not configured")
	}
	if s.state == nil {
		return LandingSyncReport{}, errors.New("state db is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	releasesDir := filepath.Join(s.cfg.LandingRoot, "releases")
	if err := os.MkdirAll(releasesDir, 0o755); err != nil {
		return LandingSyncReport{}, err
	}

	if des, err := os.ReadDir(releasesDir); err == nil {
		for _, de := range des {
			if strings.HasPrefix(de.Name(), ".staging-") {
				_ = os.RemoveAll(filepath.Join(releasesDir, de.Name()))
			}
		}
	}

	wantSHA, err := s.fetchSHA256(ctx, s.cfg.LandingSHA256URL)
	if err != nil {
		return LandingSyncReport{}, fmt.Errorf("fetch landing sha256: %w", err)
	}

	target := filepath.Join(releasesDir, wantSHA)
	currentLink := filepath.Join(s.cfg.LandingRoot, "current")
	previousLink := filepath.Join(s.cfg.LandingRoot, "previous")

	if resolved, err := filepath.EvalSymlinks(currentLink); err == nil {
		if wantReal, err := filepath.EvalSymlinks(target); err == nil && resolved == wantReal && s.isCompleteRelease(ctx, target) {
			return LandingSyncReport{Changed: false, ReleaseID: wantSHA[:12]}, nil
		}
	}

	if !s.isCompleteRelease(ctx, target) {
		_ = os.RemoveAll(target)
		_ = s.state.DeleteLandingRelease(ctx, wantSHA)

		needBytes := s.cfg.MinFreeDiskBytes + s.cfg.LandingMaxTarballBytes + s.cfg.LandingMaxExpandedBytes
		if !hasFreeDiskSpace(releasesDir, needBytes) {
			return LandingSyncReport{}, errors.New("insufficient free disk space for landing staging")
		}

		staging, err := os.MkdirTemp(releasesDir, ".staging-*")
		if err != nil {
			return LandingSyncReport{}, err
		}
		defer os.RemoveAll(staging)

		tmpTgz := filepath.Join(staging, "site.tar.gz")
		gotSHA, err := s.downloadTarball(ctx, tmpTgz)
		if err != nil {
			return LandingSyncReport{}, err
		}
		if !strings.EqualFold(gotSHA, wantSHA) {
			return LandingSyncReport{}, fmt.Errorf("landing tarball sha256 mismatch: got=%s want=%s", gotSHA, wantSHA)
		}

		siteDir := filepath.Join(staging, "site")
		if err := os.MkdirAll(siteDir, 0o755); err != nil {
			return LandingSyncReport{}, err
		}
		if err := s.extractTarGz(ctx, tmpTgz, siteDir); err != nil {
			return LandingSyncReport{}, err
		}
		if err := unwrapSingleTopDir(siteDir); err != nil {
			return LandingSyncReport{}, err
		}
		if info, err := os.Stat(filepath.Join(siteDir, "index.html")); err != nil || info.IsDir() || info.Size() == 0 {
			return LandingSyncReport{}, errors.New("refusing landing release: index.html missing or empty")
		}
		syncTreeDirs(siteDir)
		if err := os.Chmod(siteDir, 0o755); err != nil {
			return LandingSyncReport{}, err
		}
		if err := os.Rename(siteDir, target); err != nil {
			return LandingSyncReport{}, err
		}
		syncDir(releasesDir)
		if err := s.state.MarkLandingRelease(ctx, wantSHA, s.now()); err != nil {
			return LandingSyncReport{}, fmt.Errorf("record landing release: %w", err)
		}
	}

	// Preserve the immediately preceding release via `previous` symlink (when LandingKeepReleases >= 2)
	// so Caddy can serve in-flight hashed assets across atomic swaps with bounded disk retention.
	if s.cfg.LandingKeepReleases >= 2 {
		if oldCurrent, err := filepath.EvalSymlinks(currentLink); err == nil && s.isCompleteRelease(ctx, oldCurrent) {
			if newReal, rerr := filepath.EvalSymlinks(target); rerr == nil && oldCurrent != newReal {
				if err := atomicSwapSymlink(s.cfg.LandingRoot, previousLink, oldCurrent, s.now().UnixNano()); err != nil {
					return LandingSyncReport{}, fmt.Errorf("update previous symlink: %w", err)
				}
			}
		}
	} else {
		_ = os.Remove(previousLink)
	}

	if err := atomicSwapSymlink(s.cfg.LandingRoot, currentLink, target, s.now().UnixNano()); err != nil {
		return LandingSyncReport{}, err
	}

	pruned := s.prune(ctx, releasesDir, currentLink, previousLink)
	releaseID := wantSHA[:12]
	s.logger.Info("published landing release", "release", releaseID, "pruned", pruned)
	return LandingSyncReport{Changed: true, ReleaseID: releaseID, Pruned: pruned}, nil
}

func atomicSwapSymlink(parentDir, linkPath, target string, nonce int64) error {
	tmpLink := filepath.Join(parentDir, fmt.Sprintf(".%s.tmp.%d", filepath.Base(linkPath), nonce))
	if err := os.Symlink(target, tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, linkPath); err != nil {
		_ = os.Remove(tmpLink)
		return err
	}
	syncDir(parentDir)
	return nil
}

func (s *LandingSyncer) isCompleteRelease(ctx context.Context, dir string) bool {
	if s.state == nil {
		return false
	}
	if info, err := os.Stat(filepath.Join(dir, "index.html")); err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}
	ok, err := s.state.HasLandingRelease(ctx, filepath.Base(dir))
	return err == nil && ok
}

func syncTreeDirs(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			syncDir(p)
		}
		return nil
	})
}

func (s *LandingSyncer) downloadTarball(ctx context.Context, dst string) (string, error) {
	var (
		body   io.ReadCloser
		cancel context.CancelFunc
	)
	if p, isFile, err := localFilePath(s.cfg.LandingTarballURL); isFile {
		if err != nil {
			return "", err
		}
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		body = f
	} else {
		resp, c, err := s.upstream.Do(ctx, http.MethodGet, s.cfg.LandingTarballURL, time.Time{})
		if err != nil {
			return "", err
		}
		if resp.StatusCode != http.StatusOK {
			c()
			_ = resp.Body.Close()
			return "", fmt.Errorf("landing tarball HTTP %d", resp.StatusCode)
		}
		if s.cfg.LandingMaxTarballBytes > 0 && resp.ContentLength > s.cfg.LandingMaxTarballBytes {
			c()
			_ = resp.Body.Close()
			return "", fmt.Errorf("landing tarball %d exceeds max %d", resp.ContentLength, s.cfg.LandingMaxTarballBytes)
		}
		body, cancel = resp.Body, c
	}
	defer func() {
		if cancel != nil {
			cancel()
		}
		_ = body.Close()
	}()

	out, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer out.Close()

	h := sha256.New()
	src := io.Reader(body)
	if s.cfg.LandingMaxTarballBytes > 0 {
		src = io.LimitReader(body, s.cfg.LandingMaxTarballBytes+1)
	}
	n, err := io.Copy(io.MultiWriter(out, h), src)
	if err != nil {
		return "", err
	}
	if s.cfg.LandingMaxTarballBytes > 0 && n > s.cfg.LandingMaxTarballBytes {
		return "", fmt.Errorf("landing tarball exceeded %d bytes", s.cfg.LandingMaxTarballBytes)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *LandingSyncer) fetchSHA256(ctx context.Context, rawURL string) (string, error) {
	var raw []byte
	var err error
	if p, isFile, ferr := localFilePath(rawURL); isFile {
		if ferr != nil {
			return "", ferr
		}
		raw, err = os.ReadFile(p)
	} else {
		resp, cancel, doErr := s.upstream.Do(ctx, http.MethodGet, rawURL, time.Time{})
		if doErr != nil {
			return "", doErr
		}
		defer func() {
			cancel()
			_ = resp.Body.Close()
		}()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("sha256 HTTP %d", resp.StatusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(resp.Body, 4096))
	}
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return "", errors.New("invalid sha256 sidecar")
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", errors.New("invalid hex in sha256 sidecar")
	}
	return strings.ToLower(fields[0]), nil
}

func isSparseTarHeader(hdr *tar.Header) bool {
	if hdr.Typeflag == tar.TypeGNUSparse {
		return true
	}
	for k := range hdr.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return true
		}
	}
	return false
}

// extractTarGz enforces BOTH:
//  1. Decompressed gzip stream limit (covering tar headers/padding + payloads)
//  2. Cumulative logical file-size budget + sparse-entry rejection (prevents PAX/GNU sparse bombs)
//  3. Entry-count budget (including implicit directories) + os.OpenRoot containment + fsync per file.
func (s *LandingSyncer) extractTarGz(ctx context.Context, tgzPath, dstDir string) error {
	root, err := os.OpenRoot(dstDir)
	if err != nil {
		return err
	}
	defer root.Close()

	f, err := os.Open(tgzPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	maxBytes := s.cfg.LandingMaxExpandedBytes
	maxFiles := s.cfg.LandingMaxFiles
	decompressed := io.Reader(gz)
	var limited *io.LimitedReader
	if maxBytes > 0 {
		limited = &io.LimitedReader{R: gz, N: maxBytes + 1}
		decompressed = limited
	}

	tr := tar.NewReader(decompressed)
	seenDirs := map[string]struct{}{".": {}}
	entries := 0
	var logicalWritten int64

	ensureDir := func(dir string) error {
		if dir == "." || dir == "" {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(dir), "/")
		cur := ""
		for _, part := range parts {
			if cur == "" {
				cur = part
			} else {
				cur += "/" + part
			}
			if _, ok := seenDirs[cur]; ok {
				continue
			}
			entries++
			if maxFiles > 0 && entries > maxFiles {
				return fmt.Errorf("landing archive exceeded max entries (%d)", maxFiles)
			}
			if err := root.MkdirAll(cur, 0o755); err != nil {
				return err
			}
			seenDirs[cur] = struct{}{}
		}
		return nil
	}

	buf := make([]byte, copyBufSize)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			// Drain remaining gzip bytes through the same bounded reader so gzip CRC/ISIZE trailers
			// and any trailing decompressed bytes after the tar EOF marker are strictly verified.
			if _, derr := io.Copy(io.Discard, decompressed); derr != nil {
				return fmt.Errorf("validate landing gzip trailer: %w", derr)
			}
			if limited != nil && limited.N == 0 {
				return errors.New("landing archive exceeds decompressed size limit")
			}
			return nil
		}
		if err != nil {
			if limited != nil && limited.N == 0 {
				return errors.New("landing archive exceeds decompressed size limit")
			}
			return err
		}
		if isSparseTarHeader(hdr) {
			return fmt.Errorf("refusing sparse tar entry %q", hdr.Name)
		}
		name := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if name == "." || name == "" {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureDir(name); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 {
				return fmt.Errorf("invalid negative tar entry size for %q", hdr.Name)
			}
			if maxBytes > 0 && (hdr.Size > maxBytes || logicalWritten+hdr.Size > maxBytes) {
				return fmt.Errorf("landing archive exceeds logical expanded size limit (%d bytes)", maxBytes)
			}
			if err := ensureDir(filepath.Dir(name)); err != nil {
				return err
			}
			entries++
			if maxFiles > 0 && entries > maxFiles {
				return fmt.Errorf("landing archive exceeded max entries (%d)", maxFiles)
			}
			out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			copied, cerr := io.CopyBuffer(out, io.LimitReader(tr, hdr.Size+1), buf)
			syncErr := out.Sync()
			closeErr := out.Close()
			if cerr != nil {
				return cerr
			}
			if copied != hdr.Size {
				return fmt.Errorf("tar entry %q size mismatch (%d != %d)", hdr.Name, copied, hdr.Size)
			}
			if syncErr != nil {
				return syncErr
			}
			if closeErr != nil {
				return closeErr
			}
			logicalWritten += copied
			if maxBytes > 0 && logicalWritten > maxBytes {
				return fmt.Errorf("landing archive exceeds logical expanded size limit (%d bytes)", maxBytes)
			}
			if limited != nil && limited.N == 0 {
				return errors.New("landing archive exceeds decompressed size limit")
			}
		default:
			return fmt.Errorf("refusing unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}
}

func unwrapSingleTopDir(siteDir string) error {
	if _, err := os.Stat(filepath.Join(siteDir, "index.html")); err == nil {
		return nil
	}
	des, err := os.ReadDir(siteDir)
	if err != nil || len(des) != 1 || !des[0].IsDir() {
		return nil
	}
	sub := filepath.Join(siteDir, des[0].Name())
	if _, err := os.Stat(filepath.Join(sub, "index.html")); err != nil {
		return nil
	}
	subEntries, err := os.ReadDir(sub)
	if err != nil {
		return err
	}
	for _, se := range subEntries {
		if err := os.Rename(filepath.Join(sub, se.Name()), filepath.Join(siteDir, se.Name())); err != nil {
			return err
		}
	}
	return os.Remove(sub)
}

func (s *LandingSyncer) prune(ctx context.Context, releasesDir, currentLink, previousLink string) int {
	pinned := map[string]struct{}{}
	if active, err := filepath.EvalSymlinks(currentLink); err == nil && active != "" {
		pinned[active] = struct{}{}
	}
	if s.cfg.LandingKeepReleases >= 2 {
		if prev, err := filepath.EvalSymlinks(previousLink); err == nil && prev != "" {
			pinned[prev] = struct{}{}
		}
	}
	keepOthers := max(s.cfg.LandingKeepReleases-len(pinned), 0)

	des, err := os.ReadDir(releasesDir)
	if err != nil {
		return 0
	}
	type relDir struct {
		name  string
		mtime time.Time
	}
	var others []relDir
	for _, de := range des {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".staging-") {
			continue
		}
		full := filepath.Join(releasesDir, de.Name())
		if real, _ := filepath.EvalSymlinks(full); real != "" {
			if _, ok := pinned[real]; ok {
				continue
			}
		}
		var mt time.Time
		if info, err := de.Info(); err == nil {
			mt = info.ModTime()
		}
		others = append(others, relDir{de.Name(), mt})
	}
	sort.Slice(others, func(i, j int) bool { return others[i].mtime.After(others[j].mtime) })
	pruned := 0
	for _, o := range others[min(keepOthers, len(others)):] {
		if os.RemoveAll(filepath.Join(releasesDir, o.name)) == nil {
			_ = s.state.DeleteLandingRelease(ctx, o.name)
			pruned++
		}
	}
	return pruned
}
