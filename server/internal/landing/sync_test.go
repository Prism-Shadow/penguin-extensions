package landing

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/config"
)

func buildTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestLandingSync_Tarball_ETag304_SHA256_AndPrune(t *testing.T) {
	v1 := buildTarGz(t, map[string]string{
		"dist/index.html":      "<html>v1</html>",
		"dist/docs/index.html": "<html>docs-v1</html>",
	})
	v2 := buildTarGz(t, map[string]string{
		"dist/index.html": "<html>v2</html>",
	})
	v3 := buildTarGz(t, map[string]string{
		"dist/index.html": "<html>v3</html>",
	})

	var currentBody atomic.Value
	currentBody.Store(v1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := currentBody.Load().([]byte)
		sum := sha256Hex(body)
		etag := `"` + sum[:16] + `"`
		switch r.URL.Path {
		case "/site-dist.tar.gz":
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		case "/site-dist.tar.gz.sha256":
			_, _ = w.Write([]byte(sum + "  site-dist.tar.gz\n"))
		case "/bad.sha256":
			_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  site-dist.tar.gz\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	cfg := config.Config{
		LandingRoot:            root,
		LandingTarballURL:      srv.URL + "/site-dist.tar.gz",
		LandingSHA256URL:       srv.URL + "/site-dist.tar.gz.sha256",
		LandingKeepReleases:    2,
		LandingMaxTarballBytes: 10 * 1024 * 1024,
		MaxRedirects:           5,
		UpstreamHeaderTimeout:  10 * time.Second,
		AllowLoopbackUpstream:  true,
	}

	now := time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC)
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.now = func() time.Time { return now }

	// 1. Initial pull v1
	rep, err := s.Run(context.Background())
	if err != nil || !rep.Changed {
		t.Fatalf("v1 pull failed: rep=%+v err=%v", rep, err)
	}
	got, err := os.ReadFile(filepath.Join(root, "current", "index.html"))
	if err != nil || string(got) != "<html>v1</html>" {
		t.Fatalf("v1 index.html mismatch: %q err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(root, "current", "docs", "index.html")); err != nil {
		t.Fatalf("expected docs/index.html after dist/ unwrap: %v", err)
	}

	// 2. Unchanged ETag -> 304 no-op
	rep304, err := s.Run(context.Background())
	if err != nil || rep304.Changed {
		t.Fatalf("expected 304 unchanged, got rep=%+v err=%v", rep304, err)
	}

	// 3. Publish v2 and v3 -> keep=2 prunes v1
	now = now.Add(time.Minute)
	currentBody.Store(v2)
	if rep2, err := s.Run(context.Background()); err != nil || !rep2.Changed {
		t.Fatalf("v2 pull failed: rep=%+v err=%v", rep2, err)
	}
	now = now.Add(time.Minute)
	currentBody.Store(v3)
	rep3, err := s.Run(context.Background())
	if err != nil || !rep3.Changed {
		t.Fatalf("v3 pull failed: rep=%+v err=%v", rep3, err)
	}
	if rep3.Pruned != 1 {
		t.Fatalf("expected 1 pruned release (keep=2), got %d", rep3.Pruned)
	}
	got3, _ := os.ReadFile(filepath.Join(root, "current", "index.html"))
	if string(got3) != "<html>v3</html>" {
		t.Fatalf("expected current -> v3, got %q", string(got3))
	}

	// 4. SHA-256 mismatch refuses cutover and leaves v3 intact
	badCfg := cfg
	badCfg.LandingSHA256URL = srv.URL + "/bad.sha256"
	currentBody.Store(v1) // new ETag so it attempts download
	sBad := New(badCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := sBad.Run(context.Background()); err == nil {
		t.Fatal("expected sha256 mismatch error, got nil")
	}
	gotStill3, _ := os.ReadFile(filepath.Join(root, "current", "index.html"))
	if string(gotStill3) != "<html>v3</html>" {
		t.Fatalf("failed sha256 must not disturb current release, got %q", string(gotStill3))
	}
}

func TestLandingSync_RejectsTarPathTraversal(t *testing.T) {
	evil := buildTarGz(t, map[string]string{
		"../../escape.txt": "pwned",
		"index.html":       "<html>ok</html>",
	})
	tgzPath := filepath.Join(t.TempDir(), "evil.tgz")
	if err := os.WriteFile(tgzPath, evil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		LandingRoot:            t.TempDir(),
		LandingTarballURL:      "file://" + tgzPath,
		LandingKeepReleases:    2,
		LandingMaxTarballBytes: 1024 * 1024,
	}
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := s.Run(context.Background()); err == nil {
		t.Fatal("expected path traversal rejection, got nil")
	}
}

func TestLandingSync_GitBranchPullAndShortCircuit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	runGit("init", "-b", "gh-pages")
	if err := os.WriteFile(filepath.Join(repo, "index.html"), []byte("<html>git-v1</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "v1")

	root := t.TempDir()
	cfg := config.Config{
		LandingRoot:         root,
		LandingGitRepo:      repo,
		LandingGitBranch:    "gh-pages",
		LandingKeepReleases: 2,
	}
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rep, err := s.Run(context.Background())
	if err != nil || !rep.Changed {
		t.Fatalf("git pull failed: rep=%+v err=%v", rep, err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "current", "index.html"))
	if string(got) != "<html>git-v1</html>" {
		t.Fatalf("git index.html = %q", string(got))
	}

	// Second run must short-circuit via git ls-remote SHA match.
	rep2, err := s.Run(context.Background())
	if err != nil || rep2.Changed {
		t.Fatalf("expected unchanged git skip, got rep=%+v err=%v", rep2, err)
	}
}
