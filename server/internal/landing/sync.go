package landing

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
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/config"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/proxy"
)

// Report summarizes one landing-page sync cycle.
type Report struct {
	Changed   bool   `json:"changed"`
	ReleaseID string `json:"releaseId,omitempty"`
	Source    string `json:"source"`
	Pruned    int    `json:"pruned"`
}

// Syncer pulls pre-built static landing pages (/, /docs/, /gallery/, sitemap.xml)
// from a CI release tarball (pure Go, ETag 304 + optional SHA-256) or git branch,
// unpacks into <root>/releases/<id>, and atomically swaps <root>/current.
type Syncer struct {
	cfg      config.Config
	upstream *proxy.UpstreamClient
	logger   *slog.Logger
	now      func() time.Time
	mu       sync.Mutex // prevents overlapping sync cycles
}

// New constructs a landing Syncer.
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

// Enabled reports whether a landing sync source is configured.
func (s *Syncer) Enabled() bool {
	return s.cfg.LandingTarballURL != "" || s.cfg.LandingGitRepo != ""
}

// Run executes one serialized landing-page sync pass.
func (s *Syncer) Run(ctx context.Context) (Report, error) {
	if !s.Enabled() {
		return Report{}, errors.New("no landing sync source configured (set PENGUIN_LANDING_TARBALL_URL or PENGUIN_LANDING_GIT_REPO)")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	root := s.cfg.LandingRoot
	releasesDir := filepath.Join(root, "releases")
	stateDir := filepath.Join(root, "state")
	for _, dir := range []string{releasesDir, stateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Report{}, fmt.Errorf("create landing dir %s: %w", dir, err)
		}
	}

	stagingRoot, err := os.MkdirTemp(releasesDir, ".staging-*")
	if err != nil {
		return Report{}, fmt.Errorf("create staging dir: %w", err)
	}
	defer os.RemoveAll(stagingRoot)

	siteDir := filepath.Join(stagingRoot, "site")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		return Report{}, err
	}

	var (
		releaseID string
		source    string
		newETag   string
		newGitSHA string
	)

	switch {
	case s.cfg.LandingTarballURL != "":
		source = "tarball"
		changed, id, etag, err := s.pullTarball(ctx, stagingRoot, siteDir, stateDir)
		if err != nil {
			return Report{Source: source}, err
		}
		if !changed {
			return Report{Changed: false, Source: source}, nil
		}
		releaseID = id
		newETag = etag

	case s.cfg.LandingGitRepo != "":
		source = "git"
		changed, id, sha, err := s.pullGitBranch(ctx, stagingRoot, siteDir, stateDir)
		if err != nil {
			return Report{Source: source}, err
		}
		if !changed {
			return Report{Changed: false, Source: source}, nil
		}
		releaseID = id
		newGitSHA = sha
	}

	// Validate built site before atomic cutover.
	indexInfo, err := os.Stat(filepath.Join(siteDir, "index.html"))
	if err != nil || indexInfo.IsDir() || indexInfo.Size() == 0 {
		return Report{Source: source}, errors.New("refusing to publish landing release: index.html missing or empty")
	}

	target := filepath.Join(releasesDir, releaseID)
	if _, statErr := os.Stat(target); statErr == nil {
		target = fmt.Sprintf("%s-%d", target, s.now().UnixNano()%100000)
		releaseID = filepath.Base(target)
	}
	if err := os.Chmod(siteDir, 0o755); err != nil {
		return Report{Source: source}, err
	}
	if err := os.Rename(siteDir, target); err != nil {
		return Report{Source: source}, fmt.Errorf("commit landing release dir: %w", err)
	}

	// Atomic symlink flip: create temp symlink and rename over `current`.
	currentLink := filepath.Join(root, "current")
	tmpLink := filepath.Join(root, fmt.Sprintf(".current.tmp.%d", s.now().UnixNano()))
	_ = os.Remove(tmpLink)
	if err := os.Symlink(target, tmpLink); err != nil {
		return Report{Source: source}, fmt.Errorf("create temp symlink: %w", err)
	}
	if err := os.Rename(tmpLink, currentLink); err != nil {
		_ = os.Remove(tmpLink)
		return Report{Source: source}, fmt.Errorf("swap current symlink: %w", err)
	}

	if newETag != "" {
		_ = atomicWriteState(filepath.Join(stateDir, "tarball.etag"), newETag+"\n")
	}
	if newGitSHA != "" {
		_ = atomicWriteState(filepath.Join(stateDir, "branch.sha"), newGitSHA+"\n")
	}

	pruned := s.pruneOldReleases(releasesDir, currentLink)
	s.logger.Info("published landing release", "source", source, "release", releaseID, "pruned", pruned)
	return Report{
		Changed:   true,
		ReleaseID: releaseID,
		Source:    source,
		Pruned:    pruned,
	}, nil
}

func (s *Syncer) pullTarball(ctx context.Context, stagingRoot, siteDir, stateDir string) (changed bool, releaseID, newETag string, err error) {
	etagPath := filepath.Join(stateDir, "tarball.etag")
	currentLink := filepath.Join(s.cfg.LandingRoot, "current")

	var oldETag string
	if _, lerr := os.Lstat(currentLink); lerr == nil {
		if raw, rerr := os.ReadFile(etagPath); rerr == nil {
			oldETag = strings.TrimSpace(string(raw))
		}
	}

	tmpTgz := filepath.Join(stagingRoot, "site.tar.gz")
	var gotSHA string

	if strings.HasPrefix(s.cfg.LandingTarballURL, "file://") {
		srcPath := strings.TrimPrefix(s.cfg.LandingTarballURL, "file://")
		sum, copyErr := copyFileAndHashSHA256(srcPath, tmpTgz, s.cfg.LandingMaxTarballBytes)
		if copyErr != nil {
			return false, "", "", copyErr
		}
		gotSHA = sum
	} else {
		extraHeaders := map[string]string{}
		if oldETag != "" {
			extraHeaders["If-None-Match"] = oldETag
		}
		resp, doErr := s.doWithHeaders(ctx, s.cfg.LandingTarballURL, extraHeaders)
		if doErr != nil {
			return false, "", "", fmt.Errorf("fetch landing tarball: %w", doErr)
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusNotModified {
			s.logger.Debug("landing tarball unchanged (HTTP 304)")
			return false, "", "", nil
		}
		if resp.StatusCode != http.StatusOK {
			return false, "", "", fmt.Errorf("landing tarball HTTP %d", resp.StatusCode)
		}
		if s.cfg.LandingMaxTarballBytes > 0 && resp.ContentLength > s.cfg.LandingMaxTarballBytes {
			return false, "", "", fmt.Errorf("landing tarball size %d exceeds limit %d", resp.ContentLength, s.cfg.LandingMaxTarballBytes)
		}

		sum, writeErr := streamToFileSHA256(resp.Body, tmpTgz, s.cfg.LandingMaxTarballBytes)
		if writeErr != nil {
			return false, "", "", writeErr
		}
		gotSHA = sum
		newETag = strings.TrimSpace(resp.Header.Get("ETag"))
	}

	if s.cfg.LandingSHA256URL != "" {
		wantSHA, shaErr := s.fetchSHA256(ctx, s.cfg.LandingSHA256URL)
		if shaErr != nil {
			return false, "", "", fmt.Errorf("fetch landing sha256: %w", shaErr)
		}
		if !strings.EqualFold(gotSHA, wantSHA) {
			return false, "", "", fmt.Errorf("landing tarball sha256 mismatch: got=%s want=%s", gotSHA, wantSHA)
		}
	}

	if err := extractTarGz(tmpTgz, siteDir, s.cfg.LandingMaxTarballBytes*4); err != nil {
		return false, "", "", fmt.Errorf("extract landing tarball: %w", err)
	}
	if err := unwrapSingleTopDir(siteDir); err != nil {
		return false, "", "", err
	}

	short := gotSHA
	if len(short) > 12 {
		short = short[:12]
	}
	releaseID = s.now().Format("20060102T150405Z") + "-" + short
	return true, releaseID, newETag, nil
}

func (s *Syncer) pullGitBranch(ctx context.Context, stagingRoot, siteDir, stateDir string) (changed bool, releaseID, remoteSHA string, err error) {
	branch := s.cfg.LandingGitBranch
	if branch == "" {
		branch = "gh-pages"
	}
	out, err := exec.CommandContext(ctx, "git", "ls-remote", "--heads", s.cfg.LandingGitRepo, "refs/heads/"+branch).Output()
	if err != nil {
		return false, "", "", fmt.Errorf("git ls-remote %s (%s): %w", s.cfg.LandingGitRepo, branch, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return false, "", "", fmt.Errorf("branch %q not found in %s", branch, s.cfg.LandingGitRepo)
	}
	remoteSHA = fields[0]

	shaPath := filepath.Join(stateDir, "branch.sha")
	currentLink := filepath.Join(s.cfg.LandingRoot, "current")
	if _, lerr := os.Lstat(currentLink); lerr == nil {
		if raw, rerr := os.ReadFile(shaPath); rerr == nil && strings.TrimSpace(string(raw)) == remoteSHA {
			s.logger.Debug("landing git branch unchanged", "branch", branch, "sha", remoteSHA)
			return false, "", "", nil
		}
	}

	cloneDir := filepath.Join(stagingRoot, "repo")
	cmd := exec.CommandContext(ctx, "git", "clone", "--depth", "1", "--single-branch", "--branch", branch, s.cfg.LandingGitRepo, cloneDir)
	if outBytes, cloneErr := cmd.CombinedOutput(); cloneErr != nil {
		return false, "", "", fmt.Errorf("git clone landing branch: %w (%s)", cloneErr, strings.TrimSpace(string(outBytes)))
	}
	if err := os.RemoveAll(filepath.Join(cloneDir, ".git")); err != nil {
		return false, "", "", err
	}
	entries, err := os.ReadDir(cloneDir)
	if err != nil {
		return false, "", "", err
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(cloneDir, e.Name()), filepath.Join(siteDir, e.Name())); err != nil {
			return false, "", "", err
		}
	}

	short := remoteSHA
	if len(short) > 12 {
		short = short[:12]
	}
	releaseID = s.now().Format("20060102T150405Z") + "-" + short
	return true, releaseID, remoteSHA, nil
}

func (s *Syncer) doWithHeaders(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	return s.upstream.DoWithHeaders(ctx, http.MethodGet, rawURL, headers)
}

func (s *Syncer) fetchSHA256(ctx context.Context, rawURL string) (string, error) {
	var raw []byte
	if strings.HasPrefix(rawURL, "file://") {
		var err error
		raw, err = os.ReadFile(strings.TrimPrefix(rawURL, "file://"))
		if err != nil {
			return "", err
		}
	} else {
		resp, err := s.upstream.Do(ctx, http.MethodGet, rawURL)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(resp.Body, 4096))
		if err != nil {
			return "", err
		}
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return "", fmt.Errorf("invalid sha256 sidecar content %q", strings.TrimSpace(string(raw)))
	}
	return fields[0], nil
}

func copyFileAndHashSHA256(src, dst string, maxBytes int64) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	return streamToFileSHA256(in, dst, maxBytes)
}

func streamToFileSHA256(r io.Reader, dstPath string, maxBytes int64) (string, error) {
	f, err := os.Create(dstPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, 64*1024)
	var total int64
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if maxBytes > 0 && total > maxBytes {
				return "", fmt.Errorf("landing tarball exceeded max size %d bytes", maxBytes)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return "", werr
			}
			_, _ = h.Write(buf[:n])
		}
		if readErr == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if readErr != nil {
			return "", readErr
		}
	}
}

func extractTarGz(tgzPath, dstDir string, maxUncompressed int64) error {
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

	tr := tar.NewReader(gz)
	cleanRoot := filepath.Clean(dstDir) + string(os.PathSeparator)
	var totalWritten int64
	buf := make([]byte, 64*1024)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		rel := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if rel == "." || rel == "" {
			continue
		}
		if filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || rel == ".." {
			return fmt.Errorf("unsafe tar entry path %q", hdr.Name)
		}
		target := filepath.Join(dstDir, rel)
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), cleanRoot) && filepath.Clean(target) != filepath.Clean(dstDir) {
			return fmt.Errorf("tar entry escapes destination: %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			var r io.Reader = tr
			if maxUncompressed > 0 {
				remaining := maxUncompressed - totalWritten
				if remaining < 0 {
					_ = out.Close()
					return errors.New("landing archive exceeds uncompressed size limit")
				}
				r = io.LimitReader(tr, remaining+1)
			}
			n, copyErr := io.CopyBuffer(out, r, buf)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			totalWritten += n
			if maxUncompressed > 0 && totalWritten > maxUncompressed {
				return errors.New("landing archive exceeds uncompressed size limit")
			}
		default:
			// Skip symlinks, hardlinks, devices, PAX headers safely.
			continue
		}
	}
}

func unwrapSingleTopDir(siteDir string) error {
	if _, err := os.Stat(filepath.Join(siteDir, "index.html")); err == nil {
		return nil
	}
	entries, err := os.ReadDir(siteDir)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return nil
	}
	sub := filepath.Join(siteDir, entries[0].Name())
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

func (s *Syncer) pruneOldReleases(releasesDir, currentLink string) int {
	keep := s.cfg.LandingKeepReleases
	if keep < 1 {
		keep = 1
	}
	activeReal, _ := filepath.EvalSymlinks(currentLink)
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		return 0
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".staging-") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	if len(names) <= keep {
		return 0
	}
	pruned := 0
	for _, name := range names[keep:] {
		full := filepath.Join(releasesDir, name)
		realPath, _ := filepath.EvalSymlinks(full)
		if activeReal != "" && realPath == activeReal {
			continue
		}
		if err := os.RemoveAll(full); err == nil {
			pruned++
		}
	}
	return pruned
}

func atomicWriteState(path, content string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
