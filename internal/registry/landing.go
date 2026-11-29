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
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type LandingSyncReport struct {
	Changed   bool   `json:"changed"`
	ReleaseID string `json:"releaseId,omitempty"`
	Source    string `json:"source"`
	Pruned    int    `json:"pruned"`
}

// LandingSyncer pulls pre-built static landing pages via CI tarball (ETag 304 + optional SHA-256 + os.OpenRoot)
// or static git branch (git ls-remote SHA check), and atomically flips <landingRoot>/current.
type LandingSyncer struct {
	cfg      Config
	upstream *UpstreamClient
	logger   *slog.Logger
	now      func() time.Time
	mu       sync.Mutex
}

func NewLandingSyncer(cfg Config, logger *slog.Logger) *LandingSyncer {
	if logger == nil {
		logger = slog.Default()
	}
	return &LandingSyncer{
		cfg:      cfg,
		upstream: NewUpstreamClient(cfg),
		logger:   logger,
		now:      func() time.Time { return time.Now().UTC() },
	}
}

func (s *LandingSyncer) Enabled() bool {
	return s.cfg.LandingTarballURL != "" || s.cfg.LandingGitRepo != ""
}

func (s *LandingSyncer) Run(ctx context.Context) (LandingSyncReport, error) {
	if !s.Enabled() {
		return LandingSyncReport{}, errors.New("no landing sync source configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	releasesDir := filepath.Join(s.cfg.LandingRoot, "releases")
	stateDir := filepath.Join(s.cfg.LandingRoot, "state")
	for _, d := range []string{releasesDir, stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return LandingSyncReport{}, err
		}
	}
	staging, err := os.MkdirTemp(releasesDir, ".staging-*")
	if err != nil {
		return LandingSyncReport{}, err
	}
	defer os.RemoveAll(staging)

	siteDir := filepath.Join(staging, "site")
	if err := os.MkdirAll(siteDir, 0o755); err != nil {
		return LandingSyncReport{}, err
	}

	var releaseID, source, newETag, newSHA string
	var changed bool
	if s.cfg.LandingTarballURL != "" {
		source = "tarball"
		changed, releaseID, newETag, err = s.pullTarball(ctx, staging, siteDir, stateDir)
	} else {
		source = "git"
		changed, releaseID, newSHA, err = s.pullGit(ctx, staging, siteDir, stateDir)
	}
	if err != nil || !changed {
		return LandingSyncReport{Changed: changed, Source: source}, err
	}

	if info, err := os.Stat(filepath.Join(siteDir, "index.html")); err != nil || info.IsDir() || info.Size() == 0 {
		return LandingSyncReport{Source: source}, errors.New("refusing landing release: index.html missing or empty")
	}

	target := filepath.Join(releasesDir, releaseID)
	if _, err := os.Stat(target); err == nil {
		target = fmt.Sprintf("%s-%d", target, s.now().UnixNano()%100000)
		releaseID = filepath.Base(target)
	}
	_ = os.Chmod(siteDir, 0o755)
	if err := os.Rename(siteDir, target); err != nil {
		return LandingSyncReport{Source: source}, err
	}

	currentLink := filepath.Join(s.cfg.LandingRoot, "current")
	tmpLink := filepath.Join(s.cfg.LandingRoot, fmt.Sprintf(".current.tmp.%d", s.now().UnixNano()))
	if err := os.Symlink(target, tmpLink); err != nil {
		return LandingSyncReport{Source: source}, err
	}
	if err := os.Rename(tmpLink, currentLink); err != nil {
		_ = os.Remove(tmpLink)
		return LandingSyncReport{Source: source}, err
	}

	if newETag != "" {
		_ = atomicWriteFile(filepath.Join(stateDir, "tarball.etag"), []byte(newETag+"\n"), 0o644)
	}
	if newSHA != "" {
		_ = atomicWriteFile(filepath.Join(stateDir, "branch.sha"), []byte(newSHA+"\n"), 0o644)
	}

	pruned := s.prune(releasesDir, currentLink)
	s.logger.Info("published landing release", "source", source, "release", releaseID, "pruned", pruned)
	return LandingSyncReport{Changed: true, ReleaseID: releaseID, Source: source, Pruned: pruned}, nil
}

func (s *LandingSyncer) pullTarball(ctx context.Context, staging, siteDir, stateDir string) (bool, string, string, error) {
	tmpTgz := filepath.Join(staging, "site.tar.gz")
	var gotSHA, newETag string

	if strings.HasPrefix(s.cfg.LandingTarballURL, "file://") {
		f, err := os.Open(strings.TrimPrefix(s.cfg.LandingTarballURL, "file://"))
		if err != nil {
			return false, "", "", err
		}
		gotSHA, err = copyToFileSHA256(f, tmpTgz, s.cfg.LandingMaxTarballBytes)
		_ = f.Close()
		if err != nil {
			return false, "", "", err
		}
	} else {
		hdrs := map[string]string{}
		if _, err := os.Lstat(filepath.Join(s.cfg.LandingRoot, "current")); err == nil {
			if raw, err := os.ReadFile(filepath.Join(stateDir, "tarball.etag")); err == nil {
				if etag := strings.TrimSpace(string(raw)); etag != "" {
					hdrs["If-None-Match"] = etag
				}
			}
		}
		resp, err := s.upstream.Do(ctx, http.MethodGet, s.cfg.LandingTarballURL, hdrs)
		if err != nil {
			return false, "", "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotModified {
			return false, "", "", nil
		}
		if resp.StatusCode != http.StatusOK {
			return false, "", "", fmt.Errorf("landing tarball HTTP %d", resp.StatusCode)
		}
		gotSHA, err = copyToFileSHA256(resp.Body, tmpTgz, s.cfg.LandingMaxTarballBytes)
		if err != nil {
			return false, "", "", err
		}
		newETag = strings.TrimSpace(resp.Header.Get("ETag"))
	}

	if s.cfg.LandingSHA256URL != "" {
		want, err := s.fetchSHA256(ctx, s.cfg.LandingSHA256URL)
		if err != nil {
			return false, "", "", err
		}
		if !strings.EqualFold(gotSHA, want) {
			return false, "", "", fmt.Errorf("landing sha256 mismatch: got=%s want=%s", gotSHA, want)
		}
	}

	if err := extractTarGzSafe(tmpTgz, siteDir, s.cfg.LandingMaxTarballBytes*4); err != nil {
		return false, "", "", err
	}
	if err := unwrapSingleTopDir(siteDir); err != nil {
		return false, "", "", err
	}
	return true, s.now().Format("20060102T150405Z") + "-" + gotSHA[:min(12, len(gotSHA))], newETag, nil
}

func (s *LandingSyncer) pullGit(ctx context.Context, staging, siteDir, stateDir string) (bool, string, string, error) {
	branch := s.cfg.LandingGitBranch
	if branch == "" {
		branch = "gh-pages"
	}
	out, err := exec.CommandContext(ctx, "git", "ls-remote", "--heads", s.cfg.LandingGitRepo, "refs/heads/"+branch).Output()
	if err != nil {
		return false, "", "", err
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return false, "", "", fmt.Errorf("branch %q not found", branch)
	}
	sha := fields[0]
	if _, err := os.Lstat(filepath.Join(s.cfg.LandingRoot, "current")); err == nil {
		if raw, err := os.ReadFile(filepath.Join(stateDir, "branch.sha")); err == nil && strings.TrimSpace(string(raw)) == sha {
			return false, "", "", nil
		}
	}
	cloneDir := filepath.Join(staging, "repo")
	if out, err := exec.CommandContext(ctx, "git", "clone", "--depth", "1", "--single-branch", "--branch", branch, s.cfg.LandingGitRepo, cloneDir).CombinedOutput(); err != nil {
		return false, "", "", fmt.Errorf("git clone: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	_ = os.RemoveAll(filepath.Join(cloneDir, ".git"))
	des, err := os.ReadDir(cloneDir)
	if err != nil {
		return false, "", "", err
	}
	for _, de := range des {
		if err := os.Rename(filepath.Join(cloneDir, de.Name()), filepath.Join(siteDir, de.Name())); err != nil {
			return false, "", "", err
		}
	}
	return true, s.now().Format("20060102T150405Z") + "-" + sha[:min(12, len(sha))], sha, nil
}

func (s *LandingSyncer) fetchSHA256(ctx context.Context, rawURL string) (string, error) {
	var raw []byte
	var err error
	if strings.HasPrefix(rawURL, "file://") {
		raw, err = os.ReadFile(strings.TrimPrefix(rawURL, "file://"))
	} else {
		resp, doErr := s.upstream.Do(ctx, http.MethodGet, rawURL, nil)
		if doErr != nil {
			return "", doErr
		}
		defer resp.Body.Close()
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
		return "", fmt.Errorf("invalid sha256 sidecar")
	}
	return fields[0], nil
}

func copyToFileSHA256(r io.Reader, dst string, maxBytes int64) (string, error) {
	f, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	src := r
	if maxBytes > 0 {
		src = io.LimitReader(r, maxBytes+1)
	}
	n, err := io.Copy(io.MultiWriter(f, h), src)
	if err != nil {
		return "", err
	}
	if maxBytes > 0 && n > maxBytes {
		return "", fmt.Errorf("landing tarball exceeded %d bytes", maxBytes)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractTarGzSafe uses Go stdlib os.OpenRoot for kernel-enforced directory containment.
func extractTarGzSafe(tgzPath, dstDir string, maxUncompressed int64) error {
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

	tr := tar.NewReader(gz)
	var written int64
	buf := make([]byte, copyBufSize)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if name == "." || name == "" {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if dir := filepath.Dir(name); dir != "." {
				if err := root.MkdirAll(dir, 0o755); err != nil {
					return err
				}
			}
			out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			src := io.Reader(tr)
			if maxUncompressed > 0 {
				src = io.LimitReader(tr, max(maxUncompressed-written, 0)+1)
			}
			n, cerr := io.CopyBuffer(out, src, buf)
			_ = out.Close()
			if cerr != nil {
				return cerr
			}
			written += n
			if maxUncompressed > 0 && written > maxUncompressed {
				return errors.New("landing archive exceeds uncompressed size limit")
			}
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

func (s *LandingSyncer) prune(releasesDir, currentLink string) int {
	keep := max(s.cfg.LandingKeepReleases, 1)
	active, _ := filepath.EvalSymlinks(currentLink)
	des, err := os.ReadDir(releasesDir)
	if err != nil {
		return 0
	}
	var names []string
	for _, de := range des {
		if de.IsDir() && !strings.HasPrefix(de.Name(), ".staging-") {
			names = append(names, de.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	pruned := 0
	for _, name := range names[min(keep, len(names)):] {
		full := filepath.Join(releasesDir, name)
		if real, _ := filepath.EvalSymlinks(full); active != "" && real == active {
			continue
		}
		if os.RemoveAll(full) == nil {
			pruned++
		}
	}
	return pruned
}
