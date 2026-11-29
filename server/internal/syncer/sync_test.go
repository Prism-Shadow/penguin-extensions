package syncer

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/config"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/index"
)

func TestSyncer_HotN_SHA512Verify_SizeSkip_Assets_GC(t *testing.T) {
	v1Bytes := []byte("pkg-v1-old-cold-only")
	v2Bytes := []byte("pkg-v2-hot-verified")
	v3Bytes := []byte("pkg-v3-hot-verified-redirected")
	bigBytes := bytes.Repeat([]byte("B"), 4096) // exceeds test HotMaxFileBytes=2048
	badBytes := []byte("tampered-github-502-error-page")

	v1Sum := sha512.Sum512(v1Bytes)
	v2Sum := sha512.Sum512(v2Bytes)
	v3Sum := sha512.Sum512(v3Bytes)
	bigSum := sha512.Sum512(bigBytes)
	corruptWantSum := sha512.Sum512([]byte("expected-good-bytes"))

	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			entries := []index.Entry{
				{
					Name: "@penguinharness/alpha", Version: "1.0.0", Description: "v1", License: "MIT",
					Integrity: index.IntegrityFromDigest(v1Sum),
					Channels:  []index.Channel{{Kind: "github", URL: upstream.URL + "/a-1.0.0.tgz"}},
				},
				{
					Name: "@penguinharness/alpha", Version: "2.0.0", Description: "v2", License: "MIT",
					Integrity: index.IntegrityFromDigest(v2Sum),
					Channels:  []index.Channel{{Kind: "github", URL: upstream.URL + "/a-2.0.0.tgz"}},
				},
				{
					Name: "@penguinharness/alpha", Version: "3.0.0", Description: "v3", License: "MIT",
					Icon:      upstream.URL + "/icon.svg",
					Readme:    upstream.URL + "/README.md",
					Integrity: index.IntegrityFromDigest(v3Sum),
					Channels:  []index.Channel{{Kind: "github", URL: upstream.URL + "/a-3.0.0-redirect.tgz"}},
				},
				{
					Name: "@penguinharness/bigmodel", Version: "1.0.0", Description: "big", License: "MIT",
					Integrity: index.IntegrityFromDigest(bigSum),
					Channels:  []index.Channel{{Kind: "github", URL: upstream.URL + "/big.tgz"}},
				},
				{
					Name: "@penguinharness/corrupt", Version: "1.0.0", Description: "corrupt", License: "MIT",
					Integrity: index.IntegrityFromDigest(corruptWantSum),
					Channels:  []index.Channel{{Kind: "github", URL: upstream.URL + "/corrupt.tgz"}},
				},
			}
			_ = json.NewEncoder(w).Encode(entries)
		case "/a-1.0.0.tgz":
			_, _ = w.Write(v1Bytes)
		case "/a-2.0.0.tgz":
			_, _ = w.Write(v2Bytes)
		case "/a-3.0.0-redirect.tgz":
			http.Redirect(w, r, upstream.URL+"/a-3.0.0-real.tgz", http.StatusFound)
		case "/a-3.0.0-real.tgz":
			_, _ = w.Write(v3Bytes)
		case "/big.tgz":
			_, _ = w.Write(bigBytes)
		case "/corrupt.tgz":
			_, _ = w.Write(badBytes)
		case "/icon.svg":
			_, _ = w.Write([]byte("<svg/>"))
		case "/README.md":
			_, _ = w.Write([]byte("# Alpha"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	dir := t.TempDir()
	cfg := config.Config{
		DataDir:               dir,
		IndexDir:              filepath.Join(dir, "index"),
		BlobsDir:              filepath.Join(dir, "blobs"),
		StateDir:              filepath.Join(dir, "state"),
		IndexSourceURL:        upstream.URL + "/index.json",
		MirrorAssets:          true,
		AssetsPublicBaseURL:   "https://plugins.example.com",
		HotVersionsPerPkg:     2,
		HotMaxFileBytes:       2048,
		HotDiskBudgetBytes:    1024 * 1024,
		GCGracePeriod:         24 * time.Hour,
		MaxIndexBytes:         1024 * 1024,
		MaxAssetBytes:         1024 * 1024,
		MaxRedirects:          10,
		UpstreamHeaderTimeout: 10 * time.Second,
		AllowLoopbackUpstream: true,
	}

	// Pre-plant a stale blob outside the hot set to test grace-period GC.
	if err := os.MkdirAll(cfg.BlobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleKey, _ := index.BlobKeyFromIntegrity(index.IntegrityFromDigest(sha512.Sum512([]byte("stale"))))
	stalePath, _ := index.HotBlobPath(cfg.BlobsDir, staleKey)
	if err := os.WriteFile(stalePath, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.now = func() time.Time { return now }

	rep, err := s.Run(context.Background())
	if err != nil {
		t.Fatalf("sync Run failed: %v", err)
	}

	// alpha v2 & v3 downloaded (v1 is outside top-2); big skipped by size; corrupt failed sha512 check.
	if rep.HotDownloaded != 2 {
		t.Fatalf("HotDownloaded = %d, want 2 (report=%+v)", rep.HotDownloaded, rep)
	}
	if rep.HotSkippedSize != 1 {
		t.Fatalf("HotSkippedSize = %d, want 1", rep.HotSkippedSize)
	}
	if rep.HotFailed != 1 {
		t.Fatalf("HotFailed = %d, want 1", rep.HotFailed)
	}
	if rep.AssetsDownloaded != 2 {
		t.Fatalf("AssetsDownloaded = %d, want 2", rep.AssetsDownloaded)
	}
	if rep.GCDeleted != 0 {
		t.Fatalf("GCDeleted on first run = %d, want 0 (grace period)", rep.GCDeleted)
	}

	// Verify v3 blob exists and corrupt/big/v1 do not.
	v3Key, _ := index.BlobKeyFromIntegrity(index.IntegrityFromDigest(v3Sum))
	v3Path, _ := index.HotBlobPath(cfg.BlobsDir, v3Key)
	gotV3, err := os.ReadFile(v3Path)
	if err != nil || !bytes.Equal(gotV3, v3Bytes) {
		t.Fatalf("v3 hot blob missing or wrong content: err=%v", err)
	}
	corruptKey, _ := index.BlobKeyFromIntegrity(index.IntegrityFromDigest(corruptWantSum))
	corruptPath, _ := index.HotBlobPath(cfg.BlobsDir, corruptKey)
	if _, err := os.Stat(corruptPath); !os.IsNotExist(err) {
		t.Fatal("corrupt blob must never be committed to blobs dir")
	}
	// Verify rewritten asset URL in written index.json
	writtenIndex, err := os.ReadFile(cfg.IndexFilePath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(writtenIndex), "https://plugins.example.com/assets/by-key/"+v3Key+"/icon.svg") {
		t.Fatalf("expected rewritten icon url in index.json: %s", string(writtenIndex))
	}

	// Advance clock past 24h grace period -> second run should cache-hit v2/v3 and GC stale blob.
	now = now.Add(25 * time.Hour)
	rep2, err := s.Run(context.Background())
	if err != nil {
		t.Fatalf("second sync Run failed: %v", err)
	}
	if rep2.HotAlreadyCached != 2 || rep2.HotDownloaded != 0 {
		t.Fatalf("expected 2 already cached and 0 downloaded on second run, got %+v", rep2)
	}
	if rep2.GCDeleted != 1 {
		t.Fatalf("expected 1 stale blob GC'd after grace period, got %d", rep2.GCDeleted)
	}
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatal("stale blob should have been removed by GC")
	}
}
