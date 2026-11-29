package proxy

import (
	"bytes"
	"crypto/sha512"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/config"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/index"
)

func makeTestStore(t *testing.T, entries []index.Entry) *index.Store {
	t.Helper()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := index.BuildSnapshot(raw, "test-index.json")
	if err != nil {
		t.Fatal(err)
	}
	store := index.NewStore()
	store.Set(snap)
	return store
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	return config.Config{
		DataDir:               dir,
		IndexDir:              filepath.Join(dir, "index"),
		BlobsDir:              filepath.Join(dir, "blobs"),
		StateDir:              filepath.Join(dir, "state"),
		HotRedirectBase:       "/blob",
		ServeStatic:           false,
		TrustProxyHeaders:     true,
		AllowLoopbackUpstream: true,
		MaxRedirects:          10,
		UpstreamHeaderTimeout: 10 * time.Second,
		MaxColdConcurrency:    4,
		MaxColdPerIP:          2,
		ColdRateBytesPerSec:   0, // unthrottled unless testing pacing
		DailyColdLimitBytes:   10 * 1024 * 1024,
	}
}

func TestAllowlistRejectsUnlistedURLs(t *testing.T) {
	cfg := testConfig(t)
	sum := sha512.Sum512([]byte("hello"))
	store := makeTestStore(t, []index.Entry{{
		Name: "@penguinharness/a", Version: "1.0.0", Description: "a", License: "MIT",
		Integrity: index.IntegrityFromDigest(sum),
		Channels:  []index.Channel{{Kind: "github", URL: "https://github.com/Prism-Shadow/a/releases/download/v1.0.0/a.tgz"}},
	}})
	srv := NewServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))

	for _, path := range []string{
		"/blob/gh/other/repo/releases/download/v1/x.tgz",
		"/blob/npm/@evil/pkg/-/pkg-1.0.0.tgz",
		"/blob/mirror/https://github.com/other/repo/releases/download/v1/x.tgz",
		"/blob/mirror/https://example.com/secret",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", path, rec.Code)
		}
	}
}

func TestHotHitSameOriginRedirectAndDirectServe(t *testing.T) {
	cfg := testConfig(t)
	payload := []byte("verified-tarball-payload-bytes")
	sum := sha512.Sum512(payload)
	integrity := index.IntegrityFromDigest(sum)
	key, err := index.BlobKeyFromIntegrity(integrity)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.BlobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	blobPath, _ := index.HotBlobPath(cfg.BlobsDir, key)
	if err := os.WriteFile(blobPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	urlStr := "https://github.com/Prism-Shadow/a/releases/download/v1.0.0/a.tgz"
	store := makeTestStore(t, []index.Entry{{
		Name: "@penguinharness/a", Version: "1.0.0", Description: "a", License: "MIT",
		Integrity: integrity,
		Channels:  []index.Channel{{Kind: "github", URL: urlStr}},
	}})
	srv := NewServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// 1. Behind Caddy (ServeStatic=false): /gh/... returns same-origin 302 to /blobs/<key>.tgz
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/blob/gh/Prism-Shadow/a/releases/download/v1.0.0/a.tgz", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("hot /gh status = %d, want 302", rec.Code)
	}
	wantLoc := "/blob/" + key + ".tgz"
	if got := rec.Header().Get("Location"); got != wantLoc {
		t.Fatalf("Location = %q, want %q", got, wantLoc)
	}

	// 2. Also handles reverse-proxy collapsed double slash on /mirror/https:/...
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/blob/mirror/https:/github.com/Prism-Shadow/a/releases/download/v1.0.0/a.tgz", nil))
	if rec2.Code != http.StatusFound || rec2.Header().Get("Location") != wantLoc {
		t.Fatalf("collapsed /mirror status=%d loc=%q", rec2.Code, rec2.Header().Get("Location"))
	}

	// 3. Direct /blobs/<key>.tgz returns exact raw bytes, Content-Length, Accept-Ranges, no Content-Encoding
	rec3 := httptest.NewRecorder()
	srv.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, wantLoc, nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", wantLoc, rec3.Code)
	}
	if rec3.Header().Get("Content-Encoding") != "" {
		t.Fatalf("unexpected Content-Encoding: %q", rec3.Header().Get("Content-Encoding"))
	}
	if rec3.Header().Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("Content-Length = %q, want %d", rec3.Header().Get("Content-Length"), len(payload))
	}
	if rec3.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", rec3.Header().Get("Accept-Ranges"))
	}
	if !bytes.Equal(rec3.Body.Bytes(), payload) {
		t.Fatalf("body mismatch")
	}
}

func TestColdStreamFollowsRedirectInternallyAndPreservesHeaders(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256 KiB
	sum := sha512.Sum512(payload)
	integrity := index.IntegrityFromDigest(sum)

	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/release/v1.tgz" {
			http.Redirect(w, r, upstream.URL+"/cdn/final.tgz", http.StatusFound)
			return
		}
		if r.URL.Path == "/cdn/final.tgz" {
			if ae := r.Header.Get("Accept-Encoding"); ae != "identity" {
				t.Errorf("upstream Accept-Encoding = %q, want identity", ae)
			}
			w.Header().Set("Content-Type", "application/gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(payload)
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	cfg := testConfig(t)
	releaseURL := upstream.URL + "/release/v1.tgz"
	store := makeTestStore(t, []index.Entry{{
		Name: "@penguinharness/cold", Version: "0.1.0", Description: "cold", License: "MIT",
		Integrity: integrity,
		Channels:  []index.Channel{{Kind: "github", URL: releaseURL}},
	}})
	srv := NewServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/blob/mirror/"+releaseURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("cold stream status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding must be empty, got %q", rec.Header().Get("Content-Encoding"))
	}
	if rec.Header().Get("Content-Length") != strconv.Itoa(len(payload)) {
		t.Fatalf("Content-Length = %q, want %d", rec.Header().Get("Content-Length"), len(payload))
	}
	if rec.Header().Get("X-Penguin-Cache") != "MISS" {
		t.Fatalf("X-Penguin-Cache = %q, want MISS", rec.Header().Get("X-Penguin-Cache"))
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("cold stream bytes mismatch: got %d bytes, want %d", rec.Body.Len(), len(payload))
	}
}

func TestColdStreamConcurrencyAndDailyLimit(t *testing.T) {
	unblock := make(chan struct{})
	started := make(chan struct{}, 2)
	payload := bytes.Repeat([]byte("A"), 2048)
	sum := sha512.Sum512(payload)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-unblock
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer upstream.Close()

	cfg := testConfig(t)
	cfg.MaxColdConcurrency = 1
	cfg.MaxColdPerIP = 1
	cfg.DailyColdLimitBytes = int64(len(payload)) // 1 download exhausts daily budget

	releaseURL := upstream.URL + "/slow.tgz"
	store := makeTestStore(t, []index.Entry{{
		Name: "@penguinharness/slow", Version: "0.1.0", Description: "slow", License: "MIT",
		Integrity: index.IntegrityFromDigest(sum),
		Channels:  []index.Channel{{Kind: "github", URL: releaseURL}},
	}})
	srv := NewServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/blob/mirror/"+releaseURL, nil)
		req.RemoteAddr = "1.2.3.4:1111"
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("first request status = %d, want 200", rec.Code)
		}
	}()

	<-started
	// Second concurrent request must get 429 Too Many Requests
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/blob/mirror/"+releaseURL, nil)
	req2.RemoteAddr = "5.6.7.8:2222"
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("concurrent request status = %d, want 429", rec2.Code)
	}

	close(unblock)
	wg.Wait()

	// After first download completes, daily limit (2048 bytes) is reached -> 503
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodGet, "/blob/mirror/"+releaseURL, nil)
	req3.RemoteAddr = "9.9.9.9:3333"
	srv.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusServiceUnavailable {
		t.Fatalf("post-limit request status = %d, want 503", rec3.Code)
	}
}

func TestFetchableURL_EnforcesHTTPS(t *testing.T) {
	if _, err := FetchableURL("https://github.com/a/b.tgz", false); err != nil {
		t.Fatalf("expected https allowed: %v", err)
	}
	if _, err := FetchableURL("http://github.com/a/b.tgz", true); err == nil {
		t.Fatal("expected non-loopback http rejected")
	}
	if _, err := FetchableURL("https://user:pass@github.com/a/b.tgz", false); err == nil {
		t.Fatal("expected credentials rejected")
	}
	if _, err := FetchableURL("http://127.0.0.1:8080/a.tgz", false); err == nil {
		t.Fatal("expected loopback http rejected when AllowLoopbackHTTP=false")
	}
	if _, err := FetchableURL("http://127.0.0.1:8080/a.tgz", true); err != nil {
		t.Fatalf("expected loopback http allowed when enabled: %v", err)
	}
}

func TestColdStreamRejectsUpstreamCompressionAndRateLimits(t *testing.T) {
	// 1. Upstream returning Content-Encoding: gzip despite Accept-Encoding: identity must be rejected with 502.
	compressed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("fake-gzip"))
	}))
	defer compressed.Close()

	cfg := testConfig(t)
	u := compressed.URL + "/bad.tgz"
	sum := sha512.Sum512([]byte("x"))
	store := makeTestStore(t, []index.Entry{{
		Name: "@penguinharness/gz", Version: "1.0.0", Description: "gz", License: "MIT",
		Integrity: index.IntegrityFromDigest(sum),
		Channels:  []index.Channel{{Kind: "github", URL: u}},
	}})
	srv := NewServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/blob/mirror/"+u, nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("compressed upstream status = %d, want 502", rec.Code)
	}

	// 2. PacedReader throttles reads above burst cleanly.
	data := bytes.Repeat([]byte("z"), 256*1024) // 256 KiB (128 KiB above 128 KiB burst)
	pr := NewPacedReader(t.Context(), bytes.NewReader(data), 512*1024, nil) // 512 KiB/s -> ~125ms for extra 64 KiB
	t0 := time.Now()
	got, err := io.ReadAll(pr)
	if err != nil {
		t.Fatalf("paced read failed: %v", err)
	}
	if len(got) != len(data) {
		t.Fatalf("paced read len = %d, want %d", len(got), len(data))
	}
	if elapsed := time.Since(t0); elapsed < 80*time.Millisecond {
		t.Fatalf("expected pacing delay >= 80ms, got %v", elapsed)
	}
}
