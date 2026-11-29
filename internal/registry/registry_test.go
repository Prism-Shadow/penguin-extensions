package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testCfg(t *testing.T) Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.IndexDir, cfg.BlobsDir, cfg.StateDir, cfg.LandingRoot = "", "", "", ""
	cfg.AllowLoopbackUpstream = true
	cfg.Normalize()
	return cfg
}

func makeStore(t *testing.T, entries []Entry) *Store {
	t.Helper()
	raw, _ := json.Marshal(entries)
	snap, err := BuildSnapshot(raw)
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{}
	s.Set(snap)
	return s
}

func TestConfigJSON_LoadAndRejectUnknown(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	_ = os.WriteFile(p, []byte(`{"listenAddr":"127.0.0.1:9999","indexSyncInterval":"5m","hotVersionsPerPkg":3,"dailyColdLimitBytes":0}`), 0o644)
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:9999" || cfg.IndexSyncInterval.Std() != 5*time.Minute || cfg.HotVersionsPerPkg != 3 {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}

	bad := filepath.Join(t.TempDir(), "bad.json")
	_ = os.WriteFile(bad, []byte(`{"unknownField":true}`), 0o644)
	if _, err := LoadConfig(bad); err == nil {
		t.Fatal("expected unknown field error")
	}
}

func TestIndex_IntegrityVectorAndSemver(t *testing.T) {
	got, err := BlobKeyFromIntegrity("sha512-ebOnRwgf6QllvZzzerP5NmvyrqSWN9YUIlxzIGrF//ny2YR/KeliZ1Y0vKjyWBuUefxQVff/u+5wG8jzzfVDnA==")
	want := "ebOnRwgf6QllvZzzerP5NmvyrqSWN9YUIlxzIGrF__ny2YR_KeliZ1Y0vKjyWBuUefxQVff_u-5wG8jzzfVDnA"
	if err != nil || got != want {
		t.Fatalf("key mismatch: got=%q want=%q err=%v", got, want, err)
	}
	if CompareSemver("0.2.19-rc.2", "0.2.19") >= 0 || CompareSemver("0.0.10", "0.0.2") <= 0 {
		t.Fatal("semver ordering failed")
	}
}

func TestServer_Allowlist_HotRedirect_ColdStream_AndAdaptiveRate(t *testing.T) {
	hotBytes := []byte("verified-hot-blob")
	hotSum := sha512.Sum512(hotBytes)
	hotInteg := IntegrityFromDigest(hotSum)
	hotKey, _ := BlobKeyFromIntegrity(hotInteg)

	coldBytes := bytes.Repeat([]byte("M"), 512*1024) // 512 KiB
	coldSum := sha512.Sum512(coldBytes)

	var up *httptest.Server
	up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cold-redirect.tgz":
			http.Redirect(w, r, up.URL+"/cold-final.tgz", http.StatusFound)
		case "/cold-final.tgz":
			if r.Header.Get("Accept-Encoding") != "identity" {
				t.Errorf("want Accept-Encoding: identity, got %q", r.Header.Get("Accept-Encoding"))
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(coldBytes)))
			_, _ = w.Write(coldBytes)
		case "/bad-gzip.tgz":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write([]byte("gz"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	cfg := testCfg(t)
	cfg.ContendedColdBytesPerSec = 512 * 1024 // 512 KiB/s when hot active
	cfg.HotPriorityWindow = Duration(2 * time.Second)
	_ = os.MkdirAll(cfg.BlobsDir, 0o755)
	hp, _ := HotBlobPath(cfg.BlobsDir, hotKey)
	_ = os.WriteFile(hp, hotBytes, 0o644)

	hotURL := "https://github.com/Prism-Shadow/a/releases/download/v2/a.tgz"
	coldURL := up.URL + "/cold-redirect.tgz"
	gzURL := up.URL + "/bad-gzip.tgz"
	store := makeStore(t, []Entry{
		{Name: "@p/a", Version: "2.0.0", Integrity: hotInteg, Channels: []Channel{{Kind: "github", URL: hotURL}}},
		{Name: "@p/cold", Version: "1.0.0", Integrity: IntegrityFromDigest(coldSum), Channels: []Channel{{Kind: "github", URL: coldURL}}},
		{Name: "@p/gz", Version: "1.0.0", Integrity: IntegrityFromDigest(sha512.Sum512([]byte("x"))), Channels: []Channel{{Kind: "github", URL: gzURL}}},
	})
	srv := NewServer(cfg, store, discardLogger())

	// 1. Unlisted URL -> 403
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/blob/gh/evil/repo/x.tgz", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unlisted status = %d, want 403", rec.Code)
	}

	// 2. Idle cold stream -> mode is unlimited (full speed, follows 302 internally, exact Content-Length, no Content-Encoding)
	t0 := time.Now()
	recCold := httptest.NewRecorder()
	srv.ServeHTTP(recCold, httptest.NewRequest(http.MethodGet, "/blob/mirror/"+coldURL, nil))
	if recCold.Code != http.StatusOK || recCold.Header().Get("Content-Encoding") != "" || recCold.Header().Get("Content-Length") != strconv.Itoa(len(coldBytes)) {
		t.Fatalf("cold stream headers wrong: code=%d ce=%q cl=%q", recCold.Code, recCold.Header().Get("Content-Encoding"), recCold.Header().Get("Content-Length"))
	}
	if elapsed := time.Since(t0); elapsed > 200*time.Millisecond {
		t.Fatalf("idle cold stream should be unlimited, took %v", elapsed)
	}

	// 3. Hot hit returns same-origin 302 /blob/<key>.tgz AND switches cold limiter to contended-hot mode
	recHot := httptest.NewRecorder()
	srv.ServeHTTP(recHot, httptest.NewRequest(http.MethodGet, "/blob/gh/Prism-Shadow/a/releases/download/v2/a.tgz", nil))
	if recHot.Code != http.StatusFound || recHot.Header().Get("Location") != "/blob/"+hotKey+".tgz" {
		t.Fatalf("hot redirect wrong: code=%d loc=%q", recHot.Code, recHot.Header().Get("Location"))
	}
	if _, _, _, mode := srv.Limiter().Stats(); mode != "contended-hot" {
		t.Fatalf("expected contended-hot mode after hot hit, got %q", mode)
	}

	// 4. Cold stream during hot priority window is paced by x/time/rate (~512 KiB/s -> >300ms for 512 KiB over 256 KiB burst)
	t1 := time.Now()
	recPaced := httptest.NewRecorder()
	srv.ServeHTTP(recPaced, httptest.NewRequest(http.MethodGet, "/blob/mirror/"+coldURL, nil))
	if recPaced.Code != http.StatusOK || time.Since(t1) < 250*time.Millisecond {
		t.Fatalf("expected contended pacing >= 250ms, code=%d took=%v", recPaced.Code, time.Since(t1))
	}

	// 5. Upstream compressed response rejected with 502
	recGz := httptest.NewRecorder()
	srv.ServeHTTP(recGz, httptest.NewRequest(http.MethodGet, "/blob/mirror/"+gzURL, nil))
	if recGz.Code != http.StatusBadGateway {
		t.Fatalf("compressed upstream status = %d, want 502", recGz.Code)
	}
}

func TestServer_Concurrency429(t *testing.T) {
	unblock := make(chan struct{})
	started := make(chan struct{}, 1)
	payload := []byte("slow-bytes")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-unblock
		_, _ = w.Write(payload)
	}))
	defer up.Close()

	cfg := testCfg(t)
	cfg.MaxColdConcurrency, cfg.MaxColdPerIP = 1, 1
	u := up.URL + "/slow.tgz"
	store := makeStore(t, []Entry{{Name: "@p/s", Version: "1.0.0", Integrity: IntegrityFromDigest(sha512.Sum512(payload)), Channels: []Channel{{Kind: "github", URL: u}}}})
	srv := NewServer(cfg, store, discardLogger())

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/blob/mirror/"+u, nil))
	}()
	<-started
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/blob/mirror/"+u, nil))
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rec2.Code)
	}
	close(unblock)
	wg.Wait()
}

func TestIndexSyncer_HotN_SHA512_SizeSkip_GC(t *testing.T) {
	v1, v2, big := []byte("v1"), []byte("v2-hot"), bytes.Repeat([]byte("B"), 4096)
	var up *httptest.Server
	up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			_ = json.NewEncoder(w).Encode([]Entry{
				{Name: "@p/a", Version: "1.0.0", Integrity: IntegrityFromDigest(sha512.Sum512(v1)), Channels: []Channel{{Kind: "github", URL: up.URL + "/v1.tgz"}}},
				{Name: "@p/a", Version: "2.0.0", Icon: up.URL + "/icon.svg", Integrity: IntegrityFromDigest(sha512.Sum512(v2)), Channels: []Channel{{Kind: "github", URL: up.URL + "/v2.tgz"}}},
				{Name: "@p/big", Version: "1.0.0", Integrity: IntegrityFromDigest(sha512.Sum512(big)), Channels: []Channel{{Kind: "github", URL: up.URL + "/big.tgz"}}},
				{Name: "@p/bad", Version: "1.0.0", Integrity: IntegrityFromDigest(sha512.Sum512([]byte("want"))), Channels: []Channel{{Kind: "github", URL: up.URL + "/bad.tgz"}}},
			})
		case "/v1.tgz":
			_, _ = w.Write(v1)
		case "/v2.tgz":
			_, _ = w.Write(v2)
		case "/big.tgz":
			_, _ = w.Write(big)
		case "/bad.tgz":
			_, _ = w.Write([]byte("corrupt"))
		case "/icon.svg":
			_, _ = w.Write([]byte("<svg/>"))
		}
	}))
	defer up.Close()

	cfg := testCfg(t)
	cfg.IndexSourceURL = up.URL + "/index.json"
	cfg.AssetsPublicBaseURL = "https://plugins.penguin.ooo/index"
	cfg.HotVersionsPerPkg = 1
	cfg.HotMaxFileBytes = 2048

	_ = os.MkdirAll(cfg.BlobsDir, 0o755)
	staleKey, _ := BlobKeyFromIntegrity(IntegrityFromDigest(sha512.Sum512([]byte("stale"))))
	stalePath, _ := HotBlobPath(cfg.BlobsDir, staleKey)
	_ = os.WriteFile(stalePath, []byte("old"), 0o644)

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	s := NewIndexSyncer(cfg, discardLogger())
	s.now = func() time.Time { return now }

	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.HotDownloaded != 1 || rep.HotSkippedSize != 1 || rep.HotFailed != 1 || rep.AssetsDownloaded != 1 || rep.GCDeleted != 0 {
		t.Fatalf("unexpected sync report: %+v", rep)
	}
	rawIdx, _ := os.ReadFile(cfg.IndexFilePath())
	if !strings.Contains(string(rawIdx), "https://plugins.penguin.ooo/index/assets/by-key/") {
		t.Fatalf("expected rewritten asset URL in index.json: %s", string(rawIdx))
	}

	now = now.Add(25 * time.Hour)
	rep2, err := s.Run(context.Background())
	if err != nil || rep2.HotAlreadyCached != 1 || rep2.GCDeleted != 1 {
		t.Fatalf("unexpected second sync report: %+v err=%v", rep2, err)
	}
}

func buildTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(content))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestLandingSyncer_Tarball_Traversal_AndGit(t *testing.T) {
	v1 := buildTarGz(t, map[string]string{"dist/index.html": "<html>v1</html>"})
	v2 := buildTarGz(t, map[string]string{"dist/index.html": "<html>v2</html>"})
	var cur atomic.Value
	cur.Store(v1)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := cur.Load().([]byte)
		sum := sha256.Sum256(body)
		hexSum := hex.EncodeToString(sum[:])
		etag := `"` + hexSum[:16] + `"`
		if r.URL.Path == "/site.tgz" {
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_, _ = w.Write(body)
			return
		}
		_, _ = w.Write([]byte(hexSum + "  site.tgz\n"))
	}))
	defer up.Close()

	cfg := testCfg(t)
	cfg.LandingTarballURL = up.URL + "/site.tgz"
	cfg.LandingSHA256URL = up.URL + "/site.tgz.sha256"
	cfg.LandingKeepReleases = 1

	s := NewLandingSyncer(cfg, discardLogger())
	if rep, err := s.Run(context.Background()); err != nil || !rep.Changed {
		t.Fatalf("v1 pull failed: %+v %v", rep, err)
	}
	if rep, err := s.Run(context.Background()); err != nil || rep.Changed {
		t.Fatalf("expected 304 unchanged: %+v %v", rep, err)
	}
	cur.Store(v2)
	if rep, err := s.Run(context.Background()); err != nil || !rep.Changed || rep.Pruned != 1 {
		t.Fatalf("v2 pull/prune failed: %+v %v", rep, err)
	}

	// Path traversal rejected by os.OpenRoot
	evilPath := filepath.Join(t.TempDir(), "evil.tgz")
	_ = os.WriteFile(evilPath, buildTarGz(t, map[string]string{"../../escape.txt": "bad", "index.html": "ok"}), 0o644)
	badCfg := testCfg(t)
	badCfg.LandingTarballURL = "file://" + evilPath
	if _, err := NewLandingSyncer(badCfg, discardLogger()).Run(context.Background()); err == nil {
		t.Fatal("expected os.OpenRoot to reject path traversal")
	}

	// Git branch pull + SHA short-circuit
	if _, err := exec.LookPath("git"); err == nil {
		repo := t.TempDir()
		runGit := func(args ...string) {
			if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v (%s)", args, err, string(out))
			}
		}
		runGit("init", "-b", "gh-pages")
		_ = os.WriteFile(filepath.Join(repo, "index.html"), []byte("<html>git</html>"), 0o644)
		runGit("add", ".")
		runGit("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "v1")

		gitCfg := testCfg(t)
		gitCfg.LandingGitRepo = repo
		gitCfg.LandingGitBranch = "gh-pages"
		gs := NewLandingSyncer(gitCfg, discardLogger())
		if rep, err := gs.Run(context.Background()); err != nil || !rep.Changed {
			t.Fatalf("git pull failed: %+v %v", rep, err)
		}
		if rep, err := gs.Run(context.Background()); err != nil || rep.Changed {
			t.Fatalf("expected git SHA short-circuit: %+v %v", rep, err)
		}
	}
}
