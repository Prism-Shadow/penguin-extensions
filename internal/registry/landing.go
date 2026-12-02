package registry

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// LandingSyncer fetches the latest static landing .tar.gz, extracts it into a fresh directory,
// atomically flips `<landingRoot>/current` to it, and deletes the previous release directory.
type LandingSyncer struct {
	cfg         Config
	upstream    *UpstreamClient
	logger      *slog.Logger
	mu          sync.Mutex
	lastETag    string
	lastFileKey string
}

func NewLandingSyncer(cfg Config, logger *slog.Logger) *LandingSyncer {
	if logger == nil {
		logger = slog.Default()
	}
	return &LandingSyncer{
		cfg:      cfg,
		upstream: NewUpstreamClient(cfg),
		logger:   logger,
	}
}

func (s *LandingSyncer) Enabled() bool {
	return s.cfg.LandingTarballURL != "" && s.cfg.LandingSyncInterval.Std() > 0
}

func (s *LandingSyncer) IsReady() bool {
	if !s.Enabled() {
		return true
	}
	info, err := os.Stat(filepath.Join(s.cfg.LandingRoot, "current", "index.html"))
	return err == nil && !info.IsDir() && info.Size() > 0
}

func (s *LandingSyncer) Run(ctx context.Context) (bool, error) {
	if !s.Enabled() {
		return false, errors.New("landing sync not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.cfg.LandingRoot, 0o755); err != nil {
		return false, err
	}

	body, cancel, newETag, newFileKey, notModified, err := s.openTarball(ctx)
	if err != nil {
		return false, err
	}
	if notModified {
		return false, nil
	}
	defer func() {
		if cancel != nil {
			cancel()
		}
		_ = body.Close()
	}()

	nextDir, err := os.MkdirTemp(s.cfg.LandingRoot, "site-*")
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(nextDir)
		}
	}()

	if err := extractTarGz(ctx, body, nextDir); err != nil {
		return false, err
	}
	if err := unwrapSingleTopDir(nextDir); err != nil {
		return false, err
	}
	if info, err := os.Stat(filepath.Join(nextDir, "index.html")); err != nil || info.IsDir() || info.Size() == 0 {
		return false, errors.New("refusing landing release: index.html missing or empty")
	}
	if err := os.Chmod(nextDir, 0o755); err != nil {
		return false, err
	}

	currentLink := filepath.Join(s.cfg.LandingRoot, "current")
	oldTarget, _ := filepath.EvalSymlinks(currentLink)

	tmpLink := filepath.Join(s.cfg.LandingRoot, fmt.Sprintf(".current.tmp.%d", time.Now().UnixNano()))
	if err := os.Symlink(filepath.Base(nextDir), tmpLink); err != nil {
		return false, err
	}
	if err := os.Rename(tmpLink, currentLink); err != nil {
		_ = os.Remove(tmpLink)
		return false, err
	}
	committed = true
	s.lastETag = newETag
	s.lastFileKey = newFileKey

	if oldTarget != "" && oldTarget != nextDir {
		_ = os.RemoveAll(oldTarget)
	}
	if des, err := os.ReadDir(s.cfg.LandingRoot); err == nil {
		activeName := filepath.Base(nextDir)
		for _, de := range des {
			if strings.HasPrefix(de.Name(), "site-") && de.Name() != activeName {
				_ = os.RemoveAll(filepath.Join(s.cfg.LandingRoot, de.Name()))
			}
		}
	}

	s.logger.Info("published landing release", "dir", filepath.Base(nextDir))
	return true, nil
}

func (s *LandingSyncer) openTarball(ctx context.Context) (body io.ReadCloser, cancel context.CancelFunc, etag, fileKey string, notModified bool, err error) {
	if p, isFile, ferr := localFilePath(s.cfg.LandingTarballURL); isFile {
		if ferr != nil {
			return nil, nil, "", "", false, ferr
		}
		info, serr := os.Stat(p)
		if serr != nil {
			return nil, nil, "", "", false, serr
		}
		key := fmt.Sprintf("%s:%d:%d", p, info.ModTime().UnixNano(), info.Size())
		if key == s.lastFileKey && s.IsReady() {
			return nil, nil, "", key, true, nil
		}
		f, oerr := os.Open(p)
		if oerr != nil {
			return nil, nil, "", "", false, oerr
		}
		return f, nil, "", key, false, nil
	}

	inm := ""
	if s.IsReady() {
		inm = s.lastETag
	}
	resp, c, derr := s.upstream.do(ctx, http.MethodGet, s.cfg.LandingTarballURL, time.Time{}, inm)
	if derr != nil {
		return nil, nil, "", "", false, derr
	}
	if resp.StatusCode == http.StatusNotModified {
		c()
		_ = resp.Body.Close()
		return nil, nil, s.lastETag, "", true, nil
	}
	if resp.StatusCode != http.StatusOK {
		c()
		_ = resp.Body.Close()
		return nil, nil, "", "", false, fmt.Errorf("landing tarball HTTP %d", resp.StatusCode)
	}
	return resp.Body, c, resp.Header.Get("ETag"), "", false, nil
}

func extractTarGz(ctx context.Context, r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("gunzip landing tarball: %w", err)
	}
	defer gz.Close()

	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()

	ensureDir := func(rel string) error {
		if rel == "." || rel == "" {
			return nil
		}
		parts := strings.Split(rel, "/")
		for i := range parts {
			sub := strings.Join(parts[:i+1], "/")
			if err := root.Mkdir(sub, 0o755); err != nil && !os.IsExist(err) {
				return err
			}
		}
		return nil
	}

	tr := tar.NewReader(gz)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read landing tar: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(strings.ReplaceAll(hdr.Name, "\\", "/"), "/"))
		if name == "." || name == "" {
			continue
		}
		if strings.HasPrefix(name, "../") || name == ".." {
			return fmt.Errorf("invalid tar path %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := ensureDir(name); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := ensureDir(path.Dir(name)); err != nil {
				return err
			}
			out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, cerr := io.Copy(out, tr)
			closeErr := out.Close()
			if cerr != nil {
				return cerr
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeXHeader, tar.TypeXGlobalHeader:
			continue
		default:
			return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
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
