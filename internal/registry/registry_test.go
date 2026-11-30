package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeBlobFixture(payload []byte) (integrity, key string) {
	sum := sha512.Sum512(payload)
	integrity = IntegrityFromDigest(sum)
	k, err := BlobKeyFromIntegrity(integrity)
	if err != nil {
		panic(err)
	}
	return integrity, k
}

func makeIndexJSON(entries []Entry) []byte {
	b, err := jsonv2.Marshal(entries)
	if err != nil {
		panic(err)
	}
	return b
}

func TestConfigJSON_ValidateAndRejectUnknown(t *testing.T) {
	dir := t.TempDir()
	goodPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(goodPath, []byte(`{
		"listenAddr": "127.0.0.1:9999",
		"dataDir": "/tmp/penguin-test",
		"hotVersionsPerPkg": 3,
		"maxIndexConcurrency": 12,
		"maxHotConcurrency": 32,
		"maxHotPerIP": 4,
		"maxColdConcurrency": 8,
		"maxColdPerIP": 2,
		"contendedColdBytesPerSec": 1048576
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(goodPath)
	if err != nil {
		t.Fatalf("LoadConfig valid: %v", err)
	}
	if cfg.HotVersionsPerPkg != 3 || cfg.MaxHotPerIP != 4 || cfg.MaxIndexConcurrency != 12 {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if cfg.StateDBPath() != filepath.Join(cfg.StateDir, "registry.db") {
		t.Fatalf("unexpected StateDBPath=%s", cfg.StateDBPath())
	}

	badPath := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(badPath, []byte(`{"unknownOption": true}`), 0o644)
	if _, err := LoadConfig(badPath); err == nil {
		t.Fatal("expected error for unknown config.json field")
	}
}

func TestIndex_StrictStreaming_Duplicates_Limits_AndSSRFIP(t *testing.T) {
	// Explicit empty [] is valid deny-all generation.
	snapEmpty, err := BuildSnapshot([]byte(`[]`), false)
	if err != nil || len(snapEmpty.Entries) != 0 || len(snapEmpty.ByKey) != 0 {
		t.Fatalf("empty [] must build valid deny-all snapshot: err=%v", err)
	}

	integ, _ := makeBlobFixture([]byte("hello"))

	// encoding/json/v2: exact-case matching never lets "Channels"/"URL" override "channels"/"url",
	// rejects wrong-case-only required fields, and rejects duplicate keys by default.
	extraCase := fmt.Sprintf(`[{"name":"a","version":"1.0.0","description":"d","authors":["x"],"license":"MIT","integrity":"%s","channels":[{"kind":"github","url":"https://github.com/a/b/c.tgz","URL":"https://github.com/evil/x.tgz"}],"Channels":[{"kind":"github","url":"https://github.com/evil/repo/x.tgz"}]}]`, integ)
	snapExact, err := BuildSnapshot([]byte(extraCase), false)
	if err != nil {
		t.Fatalf("expected json/v2 to ignore unknown case-variant fields: %v", err)
	}
	if _, ok := snapExact.ByURL["https://github.com/evil/repo/x.tgz"]; ok {
		t.Fatal("case-variant Channels field must NEVER be authorized")
	}
	if _, ok := snapExact.ByURL["https://github.com/evil/x.tgz"]; ok {
		t.Fatal("case-variant nested URL field must NEVER be authorized")
	}
	if _, ok := snapExact.ByURL["https://github.com/a/b/c.tgz"]; !ok {
		t.Fatal("exact lowercase channel URL must be authorized")
	}
	wrongCaseOnly := fmt.Sprintf(`[{"name":"a","version":"1.0.0","description":"d","authors":["x"],"license":"MIT","integrity":"%s","Channels":[{"kind":"github","url":"https://github.com/a/b/c.tgz"}]}]`, integ)
	if _, err := BuildSnapshot([]byte(wrongCaseOnly), false); err == nil {
		t.Fatal("expected wrong-case-only Channels field to be rejected")
	}
	dupExact := fmt.Sprintf(`[{"name":"a","version":"1.0.0","description":"d","authors":["x"],"license":"MIT","integrity":"%s","channels":[{"kind":"github","url":"https://github.com/a/b/c.tgz"}],"channels":[{"kind":"github","url":"https://github.com/evil/x.tgz"}]}]`, integ)
	if _, err := BuildSnapshot([]byte(dupExact), false); err == nil {
		t.Fatal("expected duplicate exact channels key to be rejected by json/v2")
	}

	// Null / empty author elements rejected.
	nullAuthor := fmt.Sprintf(`[{"name":"a","version":"1.0.0","description":"d","authors":[null],"license":"MIT","integrity":"%s","channels":[{"kind":"github","url":"https://github.com/a/b/c.tgz"}]}]`, integ)
	if _, err := BuildSnapshot([]byte(nullAuthor), false); err == nil {
		t.Fatal("expected null author entry to be rejected")
	}

	// Conflicting digests for the same URL rejected.
	integ2, _ := makeBlobFixture([]byte("world"))
	conflict := makeIndexJSON([]Entry{
		{Name: "a", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integ, Channels: []Channel{{Kind: "github", URL: "https://github.com/a/b/same.tgz"}}},
		{Name: "b", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integ2, Channels: []Channel{{Kind: "github", URL: "https://github.com/a/b/same.tgz"}}},
	})
	if _, err := BuildSnapshot(conflict, false); err == nil {
		t.Fatal("expected conflicting digests for same URL to be rejected")
	}

	// SSRF IP filter blocks private/loopback/link-local/CGNAT.
	for _, blocked := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "fe80::1"} {
		if isAllowedRemoteIP(netip.MustParseAddr(blocked), false) {
			t.Fatalf("expected %s to be blocked", blocked)
		}
	}
	if !isAllowedRemoteIP(netip.MustParseAddr("1.1.1.1"), false) {
		t.Fatal("expected public IP 1.1.1.1 to be allowed")
	}
}

func TestServer_RequestGuards_MutableETag_PoolIsolation_AndProgressLimiter(t *testing.T) {
	payloadA := bytes.Repeat([]byte("A"), 32*1024)
	payloadB := bytes.Repeat([]byte("B"), 32*1024)
	integA, keyA := makeBlobFixture(payloadA)
	integB, keyB := makeBlobFixture(payloadB)
	coldPayload := bytes.Repeat([]byte("C"), 16*1024)
	integCold, keyCold := makeBlobFixture(coldPayload)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(coldPayload)))
		_, _ = w.Write(coldPayload)
	}))
	defer up.Close()

	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = dir
	cfg.AllowLoopbackUpstream = true
	cfg.IndexMaxAge = Duration(10 * time.Minute)
	cfg.MaxHotConcurrency = 1
	cfg.MaxHotPerIP = 1
	cfg.MaxIndexConcurrency = 2
	cfg.HotHysteresis = Duration(250 * time.Millisecond)
	cfg.ContendedColdBytesPerSec = 512 * 1024
	cfg.Normalize()
	_ = os.MkdirAll(cfg.BlobsDir, 0o755)

	pA, _ := HotBlobPath(cfg.BlobsDir, keyA)
	pB, _ := HotBlobPath(cfg.BlobsDir, keyB)
	_ = os.MkdirAll(filepath.Dir(pA), 0o755)
	_ = os.MkdirAll(filepath.Dir(pB), 0o755)
	_ = os.WriteFile(pA, payloadA, 0o644)
	_ = os.WriteFile(pB, payloadB, 0o644)
	// Give B an OLDER mtime than A to test mutable URL alias If-Modified-Since revalidation!
	oldT := time.Now().Add(-2 * time.Hour)
	newT := time.Now().Add(-1 * time.Hour)
	_ = os.Chtimes(pA, newT, newT)
	_ = os.Chtimes(pB, oldT, oldT)

	store := &Store{}
	aliasURL := "https://github.com/Prism-Shadow/demo/releases/download/v1/pkg.tgz"
	snap1, err := BuildSnapshot(makeIndexJSON([]Entry{
		{Name: "pkg", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integA, Channels: []Channel{{Kind: "github", URL: aliasURL}}},
		{Name: "cold", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integCold, Channels: []Channel{{Kind: "mirror", URL: up.URL + "/cold.tgz"}}},
	}), true)
	if err != nil {
		t.Fatal(err)
	}
	store.Set(snap1)

	srv := NewServer(cfg, store, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Unknown-length chunked GET (ContentLength == -1) MUST be rejected with 413 BEFORE slot admission.
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("streaming-upload"))
		_ = pw.Close()
	}()
	reqChunked, _ := http.NewRequest(http.MethodGet, ts.URL+"/index/index.json", pr)
	reqChunked.ContentLength = -1
	respChunked, err := http.DefaultClient.Do(reqChunked)
	if err != nil {
		t.Fatalf("chunked req: %v", err)
	}
	respChunked.Body.Close()
	if respChunked.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked GET status=%d, want 413", respChunked.StatusCode)
	}

	// 2. Mutable URL alias moves from digest A -> digest B (with older mtime):
	//    If-Modified-Since MUST NOT return 304; ETag of A MUST return 200 with B's bytes!
	snap2, err := BuildSnapshot(makeIndexJSON([]Entry{
		{Name: "pkg", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integB, Channels: []Channel{{Kind: "github", URL: aliasURL}}},
		{Name: "cold", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integCold, Channels: []Channel{{Kind: "mirror", URL: up.URL + "/cold.tgz"}}},
	}), true)
	if err != nil {
		t.Fatal(err)
	}
	store.Set(snap2)

	reqIMS, _ := http.NewRequest(http.MethodGet, ts.URL+"/blob/gh/Prism-Shadow/demo/releases/download/v1/pkg.tgz", nil)
	reqIMS.Header.Set("If-Modified-Since", time.Now().UTC().Format(http.TimeFormat))
	respIMS, err := http.DefaultClient.Do(reqIMS)
	if err != nil {
		t.Fatal(err)
	}
	bodyIMS, _ := io.ReadAll(respIMS.Body)
	respIMS.Body.Close()
	if respIMS.StatusCode != http.StatusOK || !bytes.Equal(bodyIMS, payloadB) {
		t.Fatalf("mutable alias If-Modified-Since got status=%d len=%d, want 200 payloadB", respIMS.StatusCode, len(bodyIMS))
	}
	if respIMS.Header.Get("ETag") != fmt.Sprintf("%q", keyB) {
		t.Fatalf("unexpected ETag=%q want %q", respIMS.Header.Get("ETag"), fmt.Sprintf("%q", keyB))
	}

	// 3. Matching ETag returns 304 and does NOT throttle cold limiter.
	time.Sleep(300 * time.Millisecond)
	_, _, modeBefore := srv.Limiter().Stats()
	if modeBefore != "unlimited" {
		t.Fatalf("expected unlimited after hysteresis, got %s", modeBefore)
	}
	req304, _ := http.NewRequest(http.MethodGet, ts.URL+"/blob/gh/Prism-Shadow/demo/releases/download/v1/pkg.tgz", nil)
	req304.Header.Set("If-None-Match", fmt.Sprintf("%q", keyB))
	resp304, err := http.DefaultClient.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("ETag match status=%d want 304", resp304.StatusCode)
	}
	_, _, modeAfter304 := srv.Limiter().Stats()
	if modeAfter304 != "unlimited" {
		t.Fatalf("304 must NOT throttle cold limiter, got %s", modeAfter304)
	}

	// 4. Failed hot write (n == 0, err != nil) MUST NOT trigger contended-hot!
	failW := &failingResponseWriter{header: make(http.Header)}
	dw := &deadlineBodyWriter{ResponseWriter: failW, stall: time.Second, trackHot: true, limiter: srv.Limiter()}
	_, _ = dw.Write([]byte("chunk"))
	_, _, modeAfterFail := srv.Limiter().Stats()
	if modeAfterFail != "unlimited" {
		t.Fatalf("failed hot write must NOT trigger contended-hot, got %s", modeAfterFail)
	}

	// 5. Saturating the hot pool (MaxHotConcurrency=1) MUST NOT block /index/index.json OR cold misses!
	relHot, _, _, _ := srv.Limiter().AcquireHot("10.0.0.1")
	if relHot == nil {
		t.Fatal("failed to saturate hot slot")
	}
	defer relHot()

	respHome, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	bodyHome, _ := io.ReadAll(respHome.Body)
	respHome.Body.Close()
	if respHome.StatusCode != http.StatusOK || !strings.Contains(respHome.Header.Get("Content-Type"), "text/html") || !bytes.Contains(bodyHome, []byte("plugins.penguin.ooo")) || !bytes.Contains(bodyHome, []byte(`"indexBytes"`)) || !bytes.Contains(bodyHome, []byte(`"size":32768`)) {
		t.Fatalf("home page invalid: status=%d ct=%q", respHome.StatusCode, respHome.Header.Get("Content-Type"))
	}
	resp404, err := http.Get(ts.URL + "/does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status=%d want 404", resp404.StatusCode)
	}

	respIdx, err := http.Get(ts.URL + "/index/index.json")
	if err != nil {
		t.Fatal(err)
	}
	respIdx.Body.Close()
	if respIdx.StatusCode != http.StatusOK {
		t.Fatalf("index GET under saturated hot pool status=%d want 200", respIdx.StatusCode)
	}

	// v1 canonical endpoint + v2 sparse catalog / pkg (install-only) / meta (display) endpoints.
	respV1, err := http.Get(ts.URL + "/index/v1/index.json")
	if err != nil {
		t.Fatal(err)
	}
	respV1.Body.Close()
	if respV1.StatusCode != http.StatusOK {
		t.Fatalf("/index/v1/index.json status=%d want 200", respV1.StatusCode)
	}

	respCat, err := http.Get(ts.URL + "/index/v2/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	catBody, _ := io.ReadAll(respCat.Body)
	respCat.Body.Close()
	if respCat.StatusCode != http.StatusOK || !bytes.Contains(catBody, []byte(`"latest":"1.0.0"`)) {
		t.Fatalf("/index/v2/catalog.json invalid: status=%d body=%s", respCat.StatusCode, string(catBody))
	}

	respPkg, err := http.Get(ts.URL + "/index/v2/pkg/pkg.json")
	if err != nil {
		t.Fatal(err)
	}
	pkgBody, _ := io.ReadAll(respPkg.Body)
	respPkg.Body.Close()
	if respPkg.StatusCode != http.StatusOK || !bytes.Contains(pkgBody, []byte(`"versions"`)) || bytes.Contains(pkgBody, []byte(`"description"`)) {
		t.Fatalf("/index/v2/pkg/pkg.json must be install-only: status=%d body=%s", respPkg.StatusCode, string(pkgBody))
	}

	respMeta, err := http.Get(ts.URL + "/index/v2/meta/pkg.json")
	if err != nil {
		t.Fatal(err)
	}
	metaBody, _ := io.ReadAll(respMeta.Body)
	respMeta.Body.Close()
	if respMeta.StatusCode != http.StatusOK || !bytes.Contains(metaBody, []byte(`"description":"d"`)) {
		t.Fatalf("/index/v2/meta/pkg.json invalid: status=%d body=%s", respMeta.StatusCode, string(metaBody))
	}

	respMissing, err := http.Get(ts.URL + "/index/v2/pkg/no-such-pkg.json")
	if err != nil {
		t.Fatal(err)
	}
	respMissing.Body.Close()
	if respMissing.StatusCode != http.StatusNotFound {
		t.Fatalf("missing v2 pkg status=%d want 404", respMissing.StatusCode)
	}

	respCold, err := http.Get(ts.URL + "/blob/v1/sha512:" + keyCold)
	if err != nil {
		t.Fatal(err)
	}
	gotCold, _ := io.ReadAll(respCold.Body)
	respCold.Body.Close()
	if respCold.StatusCode != http.StatusOK || !bytes.Equal(gotCold, coldPayload) {
		t.Fatalf("cold miss under saturated hot pool status=%d len=%d want 200 %d", respCold.StatusCode, len(gotCold), len(coldPayload))
	}
}

type failingResponseWriter struct {
	header http.Header
}

func (f *failingResponseWriter) Header() http.Header       { return f.header }
func (f *failingResponseWriter) WriteHeader(int)           {}
func (f *failingResponseWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestServer_ColdStartupCoversFirstByte_AndMidBodyStallCancels(t *testing.T) {
	goodPayload := bytes.Repeat([]byte("G"), 128*1024)
	integGood, keyGood := makeBlobFixture(goodPayload)

	// Origin 1 returns 200 headers immediately but stalls before sending byte 0.
	upByte0Stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(goodPayload)))
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer upByte0Stall.Close()

	// Origin 2 serves full payload promptly -> candidate failover MUST succeed before committing 200 OK!
	upGood := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(goodPayload)))
		_, _ = w.Write(goodPayload)
	}))
	defer upGood.Close()

	// Origin 3 sends first chunk then stalls mid-body -> watchdog must cancel upstream directly & free slot.
	var midStallCanceled atomic.Bool
	midPayload := bytes.Repeat([]byte("M"), 256*1024)
	integMid, keyMid := makeBlobFixture(midPayload)
	upMidStall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(midPayload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(midPayload[:1024])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
		midStallCanceled.Store(true)
	}))
	defer upMidStall.Close()

	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.AllowLoopbackUpstream = true
	cfg.UpstreamHeaderTimeout = Duration(400 * time.Millisecond)
	cfg.StreamStallTimeout = Duration(250 * time.Millisecond)
	cfg.Normalize()

	store := &Store{}
	snap, err := BuildSnapshot(makeIndexJSON([]Entry{
		{
			Name: "failover", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT",
			Integrity: integGood,
			Channels: []Channel{
				{Kind: "github", URL: upByte0Stall.URL + "/stall0.tgz"},
				{Kind: "npm", URL: upGood.URL + "/good.tgz"},
			},
		},
		{
			Name: "midstall", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT",
			Integrity: integMid,
			Channels:  []Channel{{Kind: "mirror", URL: upMidStall.URL + "/mid.tgz"}},
		},
	}), true)
	if err != nil {
		t.Fatal(err)
	}
	store.Set(snap)

	srv := NewServer(cfg, store, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Candidate #1 stalls at byte 0 -> MUST fail over cleanly to candidate #2 within the shared startup budget!
	t0 := time.Now()
	respFailover, err := http.Get(ts.URL + "/blob/v1/sha512:" + keyGood)
	if err != nil {
		t.Fatal(err)
	}
	gotFailover, _ := io.ReadAll(respFailover.Body)
	respFailover.Body.Close()
	if respFailover.StatusCode != http.StatusOK || !bytes.Equal(gotFailover, goodPayload) {
		t.Fatalf("byte-0 stall failover got status=%d len=%d, want 200 %d", respFailover.StatusCode, len(gotFailover), len(goodPayload))
	}
	if elapsed := time.Since(t0); elapsed > 2*time.Second {
		t.Fatalf("byte-0 failover took too long (%v)", elapsed)
	}

	// Mid-body stall cancels upstream directly & releases cold slot.
	respMid, err := http.Get(ts.URL + "/blob/v1/sha512:" + keyMid)
	if err == nil {
		_, _ = io.ReadAll(respMid.Body)
		respMid.Body.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		activeCold, _, _ := srv.Limiter().Stats()
		if activeCold == 0 && midStallCanceled.Load() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	activeCold, _, _ := srv.Limiter().Stats()
	if activeCold != 0 || !midStallCanceled.Load() {
		t.Fatalf("mid-body stall did not cancel upstream or release slot: activeCold=%d canceled=%v", activeCold, midStallCanceled.Load())
	}
}

func TestIndexSyncer_ConcurrentDecoupledPublishAndWarm_AndSourceIsolation(t *testing.T) {
	payload := bytes.Repeat([]byte("W"), 4096)
	integ, key := makeBlobFixture(payload)

	warmStarted := make(chan struct{}, 1)
	releaseWarm := make(chan struct{})
	var blobServer *httptest.Server
	blobServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.json" {
			idx := makeIndexJSON([]Entry{
				{Name: "p", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integ, Channels: []Channel{{Kind: "mirror", URL: blobServer.URL + "/slow.tgz"}}},
			})
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(idx)))
			_, _ = w.Write(idx)
			return
		}
		select {
		case warmStarted <- struct{}{}:
		default:
		}
		<-releaseWarm
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		_, _ = w.Write(payload)
	}))
	defer blobServer.Close()

	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.AllowLoopbackUpstream = true
	cfg.IndexSourceURL = blobServer.URL + "/index.json"
	cfg.MinFreeDiskBytes = 1024
	cfg.Normalize()

	stateDB, err := OpenStateDB(cfg.StateDBPath())
	if err != nil {
		t.Fatalf("OpenStateDB: %v", err)
	}
	defer stateDB.Close()

	syncer := NewIndexSyncer(cfg, stateDB, nil)
	snap1, err := syncer.PublishIndex(context.Background())
	if err != nil {
		t.Fatalf("PublishIndex #1: %v", err)
	}

	// Start WarmAndGC in background and block it on slow blob download.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = syncer.WarmAndGC(context.Background(), snap1)
	}()
	select {
	case <-warmStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for warm pass to start")
	}

	// While WarmAndGC is blocked, PublishIndex #2 MUST complete concurrently without waiting on WarmAndGC!
	pubDone := make(chan error, 1)
	go func() {
		_, err := syncer.PublishIndex(context.Background())
		pubDone <- err
	}()
	select {
	case err := <-pubDone:
		if err != nil {
			t.Fatalf("concurrent PublishIndex failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseWarm)
		t.Fatal("PublishIndex blocked behind WarmAndGC!")
	}
	close(releaseWarm)
	wg.Wait()

	hotPath, err := HotBlobPath(cfg.BlobsDir, key)
	if err != nil {
		t.Fatalf("HotBlobPath: %v", err)
	}
	relHot, err := filepath.Rel(cfg.BlobsDir, hotPath)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(filepath.ToSlash(relHot), "/")
	if len(parts) != 3 || len(parts[0]) != 2 || len(parts[1]) != 2 || parts[2] != key+".tgz" {
		t.Fatalf("expected 2-level hex sharded HotBlobPath (<xx>/<yy>/<key>.tgz), got %q", relHot)
	}
	if _, err := os.Stat(hotPath); err != nil {
		t.Fatalf("expected warmed blob on disk at %s: %v", hotPath, err)
	}

	// Source-bound SQLite isolation: same IndexSourceURL restores snapshot; different URL misses.
	store := &Store{}
	loaded, err := store.LoadFromDB(context.Background(), stateDB, cfg.IndexSourceURL, true)
	if err != nil || len(loaded.Entries) != 1 {
		t.Fatalf("expected LoadFromDB to restore matching source snapshot: err=%v", err)
	}
	if _, err := store.LoadFromDB(context.Background(), stateDB, blobServer.URL+"/other-index.json", true); err == nil {
		t.Fatal("expected different IndexSourceURL to be isolated in sqlite")
	}

	// GC grace-period marks persist in SQLite (no ad-hoc gc-marked.json file).
	_, orphanKey := makeBlobFixture([]byte("orphan-blob"))
	orphanPath, err := HotBlobPath(cfg.BlobsDir, orphanKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(orphanPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphanPath, []byte("orphan-blob"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	syncer.cfg.GCGracePeriod = Duration(time.Hour)
	syncer.now = func() time.Time { return now }
	rep1, err := syncer.WarmAndGC(context.Background(), snap1)
	if err != nil || rep1.GCDeleted != 0 {
		t.Fatalf("first GC pass should only mark orphan: rep=%+v err=%v", rep1, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "gc-marked.json")); !os.IsNotExist(err) {
		t.Fatalf("unexpected legacy gc-marked.json file created")
	}
	marks, err := stateDB.LoadGCMarks(context.Background())
	if err != nil || marks[orphanKey].IsZero() {
		t.Fatalf("expected orphan key marked in sqlite gc_marks: marks=%v err=%v", marks, err)
	}
	syncer.now = func() time.Time { return now.Add(2 * time.Hour) }
	rep2, err := syncer.WarmAndGC(context.Background(), snap1)
	if err != nil || rep2.GCDeleted != 1 {
		t.Fatalf("second GC pass after grace period should delete orphan: rep=%+v err=%v", rep2, err)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("expected orphan blob deleted from disk")
	}
	if filepath.Dir(orphanPath) != filepath.Dir(hotPath) {
		if _, err := os.Stat(filepath.Dir(orphanPath)); !os.IsNotExist(err) {
			t.Fatalf("expected empty orphan shard dir pruned")
		}
	}
	marksAfter, err := stateDB.LoadGCMarks(context.Background())
	if err != nil || len(marksAfter) != 0 {
		t.Fatalf("expected gc_marks empty after deletion: marks=%v err=%v", marksAfter, err)
	}
}

func buildTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestLandingSyncer_AtomicSwap_SingleLatestRelease_AndNotModified(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = dir
	cfg.Normalize()

	tgz1 := buildTarGz(t, map[string]string{"index.html": "<h1>v1</h1>", "assets/v1.js": "v1"})
	tgz1Path := filepath.Join(dir, "r1.tar.gz")
	_ = os.WriteFile(tgz1Path, tgz1, 0o644)
	cfg.LandingTarballURL = "file://" + tgz1Path

	syncer := NewLandingSyncer(cfg, nil)
	if syncer.IsReady() {
		t.Fatal("expected IsReady()=false before initial landing sync")
	}
	changed, err := syncer.Run(context.Background())
	if err != nil || !changed || !syncer.IsReady() {
		t.Fatalf("release 1 failed: changed=%v err=%v ready=%v", changed, err, syncer.IsReady())
	}
	rel1Dir, err := filepath.EvalSymlinks(filepath.Join(cfg.LandingRoot, "current"))
	if err != nil {
		t.Fatal(err)
	}

	// Unchanged source is a no-op.
	changedAgain, err := syncer.Run(context.Background())
	if err != nil || changedAgain {
		t.Fatalf("expected unchanged release to skip: changed=%v err=%v", changedAgain, err)
	}

	// Release 2 replaces current atomically and removes Release 1 directory.
	tgz2 := buildTarGz(t, map[string]string{"index.html": "<h1>v2</h1>", "assets/v2.js": "v2"})
	tgz2Path := filepath.Join(dir, "r2.tar.gz")
	_ = os.WriteFile(tgz2Path, tgz2, 0o644)
	syncer.cfg.LandingTarballURL = "file://" + tgz2Path
	changed2, err := syncer.Run(context.Background())
	if err != nil || !changed2 {
		t.Fatalf("release 2 failed: changed=%v err=%v", changed2, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.LandingRoot, "current", "assets", "v2.js")); err != nil {
		t.Fatalf("expected current to serve v2 asset: %v", err)
	}
	if _, err := os.Stat(rel1Dir); !os.IsNotExist(err) {
		t.Fatalf("expected old release dir %s removed, keeping only latest", rel1Dir)
	}
}

func TestServer_ColdSHA512Abort_Over64MiBStream_ZeroLen_AndRedirects(t *testing.T) {
	// 1. Tampered origin (same Content-Length, different bytes) MUST abort 1 byte short before completing 200 OK.
	good := bytes.Repeat([]byte("V"), 16*1024)
	tampered := bytes.Repeat([]byte("X"), 16*1024)
	integGood, keyGood := makeBlobFixture(good)

	// 2. >64 MiB streaming fixture (65 MiB) verified end-to-end with SHA-512 in O(1) RAM.
	const bigSize = 65 * 1024 * 1024
	chunk64K := bytes.Repeat([]byte("M"), 64*1024)
	hBig := sha512.New()
	for rem := bigSize; rem > 0; {
		n := min(rem, len(chunk64K))
		_, _ = hBig.Write(chunk64K[:n])
		rem -= n
	}
	var sumBig [sha512.Size]byte
	hBig.Sum(sumBig[:0])
	integBig := IntegrityFromDigest(sumBig)
	keyBig, _ := BlobKeyFromIntegrity(integBig)

	integZero, keyZero := makeBlobFixture([]byte("nonempty"))
	integLoop, keyLoop := makeBlobFixture([]byte("redir"))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tampered.tgz":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(tampered)))
			_, _ = w.Write(tampered)
		case "/big.tgz":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", bigSize))
			for rem := bigSize; rem > 0; {
				n := min(rem, len(chunk64K))
				if _, err := w.Write(chunk64K[:n]); err != nil {
					return
				}
				rem -= n
			}
		case "/zero.tgz":
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		case "/loop.tgz":
			http.Redirect(w, r, "/loop.tgz", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	cfg := DefaultConfig()
	cfg.DataDir = t.TempDir()
	cfg.AllowLoopbackUpstream = true
	cfg.MaxRedirects = 3
	cfg.Normalize()

	store := &Store{}
	snap, err := BuildSnapshot(makeIndexJSON([]Entry{
		{Name: "tamper", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integGood, Channels: []Channel{{Kind: "mirror", URL: up.URL + "/tampered.tgz"}}},
		{Name: "big", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integBig, Channels: []Channel{{Kind: "mirror", URL: up.URL + "/big.tgz"}}},
		{Name: "zero", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integZero, Channels: []Channel{{Kind: "mirror", URL: up.URL + "/zero.tgz"}}},
		{Name: "loop", Version: "1.0.0", Description: "d", Authors: []string{"x"}, License: "MIT", Integrity: integLoop, Channels: []Channel{{Kind: "mirror", URL: up.URL + "/loop.tgz"}}},
	}), true)
	if err != nil {
		t.Fatal(err)
	}
	store.Set(snap)

	srv := NewServer(cfg, store, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Tampered upstream must fail mid-stream (incomplete body, never full Content-Length).
	respT, err := http.Get(ts.URL + "/blob/v1/sha512:" + keyGood)
	if err == nil {
		gotT, rerr := io.ReadAll(respT.Body)
		respT.Body.Close()
		if rerr == nil && len(gotT) == len(tampered) {
			t.Fatalf("tampered cold stream completed cleanly with %d bytes; expected abort before final byte", len(gotT))
		}
	}

	// Zero-length 200 rejected (502).
	respZ, err := http.Get(ts.URL + "/blob/v1/sha512:" + keyZero)
	if err != nil {
		t.Fatal(err)
	}
	respZ.Body.Close()
	if respZ.StatusCode != http.StatusBadGateway {
		t.Fatalf("zero-length upstream got %d want 502", respZ.StatusCode)
	}

	// Redirect loop exceeding MaxRedirects rejected (502).
	respL, err := http.Get(ts.URL + "/blob/v1/sha512:" + keyLoop)
	if err != nil {
		t.Fatal(err)
	}
	respL.Body.Close()
	if respL.StatusCode != http.StatusBadGateway {
		t.Fatalf("redirect loop got %d want 502", respL.StatusCode)
	}

	// >64 MiB (65 MiB) cold stream succeeds with exact Content-Length, zero Content-Encoding, and valid SHA-512.
	respBig, err := http.Get(ts.URL + "/blob/v1/sha512:" + keyBig)
	if err != nil {
		t.Fatal(err)
	}
	defer respBig.Body.Close()
	if respBig.StatusCode != http.StatusOK || respBig.Header.Get("Content-Encoding") != "" || respBig.ContentLength != bigSize {
		t.Fatalf("65 MiB cold headers invalid: status=%d ce=%q cl=%d", respBig.StatusCode, respBig.Header.Get("Content-Encoding"), respBig.ContentLength)
	}
	gotHash := sha512.New()
	nBig, err := io.Copy(gotHash, respBig.Body)
	if err != nil || nBig != bigSize {
		t.Fatalf("65 MiB cold stream read=%d err=%v", nBig, err)
	}
	var gotSum [sha512.Size]byte
	gotHash.Sum(gotSum[:0])
	if IntegrityFromDigest(gotSum) != integBig {
		t.Fatal("65 MiB cold stream SHA-512 mismatch")
	}

	// HTTPS -> HTTP downgrade redirect rejected by UpstreamClient.
	httpsUp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1/downgrade.tgz", http.StatusFound)
	}))
	defer httpsUp.Close()
	uc := NewUpstreamClient(cfg)
	uc.http.Transport = httpsUp.Client().Transport
	if _, _, err := uc.Do(context.Background(), http.MethodGet, httpsUp.URL+"/start.tgz", time.Now().Add(5*time.Second)); err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Fatalf("expected https->http downgrade rejection, got %v", err)
	}
}

func makeTestPluginTgz(t *testing.T, iconSVG, readmeMD string) ([]byte, string, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	writeEntry := func(name, content string) {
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
	writeEntry("package/package.json", `{"name":"@acme/demo","version":"1.0.0"}`)
	if iconSVG != "" {
		writeEntry("package/icon.svg", iconSVG)
	}
	if readmeMD != "" {
		writeEntry("package/README.md", readmeMD)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	sum := sha512.Sum512(raw)
	integ := IntegrityFromDigest(sum)
	key, err := BlobKeyFromIntegrity(integ)
	if err != nil {
		t.Fatal(err)
	}
	return raw, integ, key
}

func TestServer_BlobV1_CanonicalOnly_And_Range(t *testing.T) {
	payload := []byte("0123456789abcdef-prfc0006-blob-v1")
	sum := sha512.Sum512(payload)
	integ := IntegrityFromDigest(sum)
	key, err := BlobKeyFromIntegrity(integ)
	if err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = tmp
	cfg.AllowLoopbackUpstream = true
	cfg.Normalize()

	hotPath, err := HotBlobPath(cfg.BlobsDir, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(hotPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hotPath, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	idxJSON := fmt.Sprintf(`[{
		"name":"@acme/demo","version":"1.0.0","description":"demo","authors":["a"],"license":"MIT",
		"integrity":%q,"channels":[{"kind":"github","url":"https://github.com/acme/demo/releases/download/v1/demo.tgz"}]
	}]`, integ)
	snap, err := BuildSnapshot([]byte(idxJSON), true)
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{}
	store.Set(snap)
	ts := httptest.NewServer(NewServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer ts.Close()

	// Canonical /blob/v1/sha512:<safeBase64> succeeds and supports HTTP Range.
	reqRange, _ := http.NewRequest(http.MethodGet, ts.URL+"/blob/v1/sha512:"+key, nil)
	reqRange.Header.Set("Range", "bytes=0-9")
	respRange, err := http.DefaultClient.Do(reqRange)
	if err != nil {
		t.Fatal(err)
	}
	part, _ := io.ReadAll(respRange.Body)
	respRange.Body.Close()
	if respRange.StatusCode != http.StatusPartialContent || string(part) != "0123456789" {
		t.Fatalf("range status=%d body=%q want 206/0123456789", respRange.StatusCode, string(part))
	}

	// Suffix alias (.tgz), legacy /blob/<key>.tgz, and unknown algorithm MUST 404 (no CDN cache fragmentation).
	for _, badPath := range []string{
		"/blob/v1/sha512:" + key + ".tgz",
		"/blob/" + key + ".tgz",
		"/blob/v1/md5:" + key,
		"/blob/v1/not-a-valid-spec",
	} {
		resp, err := http.Get(ts.URL + badPath)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("path %s got status=%d want 404", badPath, resp.StatusCode)
		}
	}

	// Well-formed but unlisted key MUST 403.
	otherSum := sha512.Sum512([]byte("other-unlisted-package"))
	otherKey, _ := BlobKeyFromIntegrity(IntegrityFromDigest(otherSum))
	resp403, err := http.Get(ts.URL + "/blob/v1/sha512:" + otherKey)
	if err != nil {
		t.Fatal(err)
	}
	resp403.Body.Close()
	if resp403.StatusCode != http.StatusForbidden {
		t.Fatalf("unlisted key got status=%d want 403", resp403.StatusCode)
	}
}

func TestServer_PublicBaseURL_And_VerifiedAssets(t *testing.T) {
	iconWant := `<svg xmlns="http://www.w3.org/2000/svg"><circle cx="12" cy="12" r="10"/></svg>`
	readmeWant := "# Demo Plugin\n\nVerified from tarball.\n"
	tgzBytes, integ, key := makeTestPluginTgz(t, iconWant, readmeWant)

	tamperedBytes, _, _ := makeTestPluginTgz(t, `<svg>evil</svg>`, "evil")
	tamperedMode := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tamperedMode {
			_, _ = w.Write(tamperedBytes)
			return
		}
		_, _ = w.Write(tgzBytes)
	}))
	defer upstream.Close()

	tmp := t.TempDir()
	cfg := DefaultConfig()
	cfg.DataDir = tmp
	cfg.PublicBaseURL = "https://plugins.penguin.ooo/"
	cfg.AllowLoopbackUpstream = true
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config validate failed: %v", err)
	}

	rawIdx := fmt.Sprintf(`[{
		"name":"@acme/demo","version":"1.0.0","description":"demo","authors":["a"],"license":"MIT",
		"icon":"https://prism-shadow.github.io/penguin-harness-plugins/assets/@acme/demo/1.0.0/icon.svg",
		"readme":"https://prism-shadow.github.io/penguin-harness-plugins/assets/@acme/demo/1.0.0/README.md",
		"integrity":%q,"channels":[{"kind":"github","url":%q}]
	}]`, integ, upstream.URL+"/demo-1.0.0.tgz")

	snap, err := BuildSnapshotWithBase([]byte(rawIdx), true, cfg.PublicBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{}
	store.Set(snap)
	ts := httptest.NewServer(NewServer(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer ts.Close()

	// 1. Served /index/v1/index.json rewrites ONLY icon and readme, preserving integrity and channels verbatim.
	respIdx, err := http.Get(ts.URL + "/index/v1/index.json")
	if err != nil {
		t.Fatal(err)
	}
	idxBody, _ := io.ReadAll(respIdx.Body)
	respIdx.Body.Close()
	if respIdx.StatusCode != http.StatusOK {
		t.Fatalf("index v1 status=%d", respIdx.StatusCode)
	}
	var gotEntries []Entry
	if err := jsonv2.Unmarshal(idxBody, &gotEntries); err != nil || len(gotEntries) != 1 {
		t.Fatalf("decode rewritten v1 index failed: %v", err)
	}
	got := gotEntries[0]
	if got.Icon != "https://plugins.penguin.ooo/assets/@acme/demo/1.0.0/icon.svg" {
		t.Fatalf("unexpected rewritten icon=%q", got.Icon)
	}
	if got.Readme != "https://plugins.penguin.ooo/assets/@acme/demo/1.0.0/README.md" {
		t.Fatalf("unexpected rewritten readme=%q", got.Readme)
	}
	if got.Integrity != integ || len(got.Channels) != 1 || got.Channels[0].Kind != "github" || got.Channels[0].URL != upstream.URL+"/demo-1.0.0.tgz" {
		t.Fatalf("integrity or channels mutated unexpectedly: %+v", got)
	}

	// 2. /index/v2/meta/@acme/demo.json carries the same rewritten asset URLs.
	respMeta, err := http.Get(ts.URL + "/index/v2/meta/@acme/demo.json")
	if err != nil {
		t.Fatal(err)
	}
	metaBody, _ := io.ReadAll(respMeta.Body)
	respMeta.Body.Close()
	var gotMeta V2PkgMeta
	if err := jsonv2.Unmarshal(metaBody, &gotMeta); err != nil {
		t.Fatal(err)
	}
	if gotMeta.Icon != got.Icon || gotMeta.Readme != got.Readme {
		t.Fatalf("v2 meta asset URLs mismatch: %+v", gotMeta)
	}

	// 3. Tampered upstream tarball MUST be rejected (502) and never extracted (RFC Invariant).
	tamperedMode = true
	respBad, err := http.Get(ts.URL + "/assets/@acme/demo/1.0.0/icon.svg")
	if err != nil {
		t.Fatal(err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadGateway {
		t.Fatalf("tampered asset upstream got status=%d want 502", respBad.StatusCode)
	}
	if IsAssetsExtracted(cfg.AssetsDir, key) {
		t.Fatal("tampered tarball must not mark assets extracted")
	}

	// 4. Valid upstream tarball verifies SHA-512, extracts icon.svg + README.md, and serves with safe headers.
	tamperedMode = false
	respIcon, err := http.Get(ts.URL + "/assets/@acme/demo/1.0.0/icon.svg")
	if err != nil {
		t.Fatal(err)
	}
	iconBody, _ := io.ReadAll(respIcon.Body)
	respIcon.Body.Close()
	if respIcon.StatusCode != http.StatusOK || string(iconBody) != iconWant {
		t.Fatalf("icon status=%d body=%q", respIcon.StatusCode, string(iconBody))
	}
	if !strings.HasPrefix(respIcon.Header.Get("Content-Type"), "image/svg+xml") ||
		respIcon.Header.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(respIcon.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("icon headers missing security posture: ct=%q nosniff=%q csp=%q",
			respIcon.Header.Get("Content-Type"), respIcon.Header.Get("X-Content-Type-Options"), respIcon.Header.Get("Content-Security-Policy"))
	}

	respReadme, err := http.Get(ts.URL + "/assets/@acme/demo/1.0.0/README.md")
	if err != nil {
		t.Fatal(err)
	}
	readmeBody, _ := io.ReadAll(respReadme.Body)
	respReadme.Body.Close()
	if respReadme.StatusCode != http.StatusOK || string(readmeBody) != readmeWant {
		t.Fatalf("readme status=%d body=%q", respReadme.StatusCode, string(readmeBody))
	}
	if !strings.HasPrefix(respReadme.Header.Get("Content-Type"), "text/markdown") {
		t.Fatalf("unexpected readme content-type: %q", respReadme.Header.Get("Content-Type"))
	}

	// 5. Non-allowlisted asset path MUST 404.
	resp404, err := http.Get(ts.URL + "/assets/@acme/demo/1.0.0/package.json")
	if err != nil {
		t.Fatal(err)
	}
	resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("non-allowlisted asset got status=%d want 404", resp404.StatusCode)
	}
}

func TestUpstreamClient_RetriesStaleRedirect618(t *testing.T) {
	var redirectHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/download/nightly/index.json":
			if redirectHits.Add(1) == 1 {
				http.Redirect(w, r, "/asset/expired-jwt", http.StatusFound)
				return
			}
			http.Redirect(w, r, "/asset/fresh-jwt", http.StatusFound)
		case "/asset/expired-jwt":
			w.WriteHeader(618)
		case "/asset/fresh-jwt":
			_, _ = w.Write([]byte("[]"))
		case "/always-618":
			http.Redirect(w, r, "/asset/expired-jwt", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := DefaultConfig()
	cfg.AllowLoopbackUpstream = true
	uc := NewUpstreamClient(cfg)
	uc.staleRedirectDelay = 5 * time.Millisecond

	resp, cancel, err := uc.Do(context.Background(), http.MethodGet, srv.URL+"/releases/download/nightly/index.json", time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatalf("expected retry recovery from HTTP 618, got err=%v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	cancel()
	if resp.StatusCode != http.StatusOK || string(body) != "[]" {
		t.Fatalf("got status=%d body=%q want 200/[]", resp.StatusCode, string(body))
	}
	if redirectHits.Load() != 2 {
		t.Fatalf("redirectHits=%d want 2", redirectHits.Load())
	}

	// Persistent 618 must stop after one retry and return 618 without looping.
	resp2, cancel2, err2 := uc.Do(context.Background(), http.MethodGet, srv.URL+"/always-618", time.Now().Add(5*time.Second))
	if err2 != nil {
		t.Fatalf("unexpected err=%v", err2)
	}
	resp2.Body.Close()
	cancel2()
	if resp2.StatusCode != 618 {
		t.Fatalf("persistent 618 got status=%d want 618", resp2.StatusCode)
	}
}
