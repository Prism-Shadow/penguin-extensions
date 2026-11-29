package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/config"
	"github.com/Prism-Shadow/penguin-harness-plugins/server/internal/index"
)

const copyBufSize = 64 * 1024

// Server handles allowlisted mirror routing, hot-disk redirects, and O(1)-memory cold streaming.
type Server struct {
	cfg      config.Config
	store    *index.Store
	upstream *UpstreamClient
	limiter  *ColdLimiter
	logger   *slog.Logger
	bufPool     sync.Pool
	mux         *http.ServeMux
	statusExtra func() map[string]any
}

// SetStatusProvider registers an optional callback whose fields are merged into /healthz JSON.
func (s *Server) SetStatusProvider(fn func() map[string]any) {
	s.statusExtra = fn
}

// NewServer constructs a configured HTTP handler for `penguin-blob-server serve`.
func NewServer(cfg config.Config, store *index.Store, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	statePath := ""
	if cfg.StateDir != "" {
		statePath = filepath.Join(cfg.StateDir, "cold-egress.json")
	}
	s := &Server{
		cfg:   cfg,
		store: store,
		upstream: NewUpstreamClient(
			cfg.UpstreamHeaderTimeout,
			cfg.MaxRedirects,
			cfg.AllowLoopbackUpstream,
			cfg.UserAgent,
		),
		limiter: NewColdLimiter(
			cfg.MaxColdConcurrency,
			cfg.MaxColdPerIP,
			cfg.DailyColdLimitBytes,
			statePath,
		),
		logger: logger,
		bufPool: sync.Pool{
			New: func() any {
				b := make([]byte, copyBufSize)
				return &b
			},
		},
		mux: http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Dispatch /blob/mirror/* before ServeMux so paths containing "https://" are never 301-cleaned to "https:/".
	if strings.HasPrefix(r.URL.Path, "/blob/mirror/") || r.URL.Path == "/blob/mirror" {
		s.handleGenericMirror(w, r)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("/healthz", s.handleHealth)
	s.mux.HandleFunc("/readyz", s.handleReady)
	s.mux.HandleFunc("/blob/gh/", s.handleGitHubMirror)
	s.mux.HandleFunc("/blob/npm/", s.handleNPMMirror)
	s.mux.HandleFunc("/blob/mirror/", s.handleGenericMirror)
	s.mux.HandleFunc("/blob/mirror", s.handleGenericMirror)
	s.mux.HandleFunc("/blob/", s.handleBlobByKey)

	if s.cfg.ServeStatic {
		s.mux.HandleFunc("/index/index.json", s.handleStaticIndex)
		s.mux.HandleFunc("/index/assets/", s.handleStaticAssets)
		s.mux.HandleFunc("/index/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/index/" {
				s.handleStaticIndex(w, r)
				return
			}
			http.NotFound(w, r)
		})
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeHealthJSON(w, http.StatusOK)
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if s.store.Get() == nil {
		s.writeHealthJSON(w, http.StatusServiceUnavailable)
		return
	}
	s.writeHealthJSON(w, http.StatusOK)
}

func (s *Server) writeHealthJSON(w http.ResponseWriter, status int) {
	snap := s.store.Get()
	active, dailyBytes, dailyLimit := s.limiter.Stats()
	payload := map[string]any{
		"status":         "ok",
		"indexLoaded":    snap != nil,
		"coldActive":     active,
		"coldDailyBytes": dailyBytes,
		"coldDailyLimit": dailyLimit,
	}
	if status != http.StatusOK {
		payload["status"] = "not_ready"
	}
	if snap != nil {
		payload["entries"] = snap.TotalEntries
		payload["allowedUrls"] = len(snap.ByURL)
		payload["uniqueBlobs"] = len(snap.ByKey)
		payload["indexLoadedAt"] = snap.LoadedAt.Format(time.RFC3339)
		payload["hotBlobs"] = s.countHotBlobs()
	}
	if s.statusExtra != nil {
		for k, v := range s.statusExtra() {
			payload[k] = v
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) countHotBlobs() int {
	entries, err := os.ReadDir(s.cfg.BlobsDir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".tgz") {
			n++
		}
	}
	return n
}

func (s *Server) handleGitHubMirror(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/blob/gh/")
	if rest == "" {
		http.Error(w, "forbidden: missing path", http.StatusForbidden)
		return
	}
	canonical := "https://github.com/" + rest
	if r.URL.RawQuery != "" {
		canonical += "?" + r.URL.RawQuery
	}
	s.serveCanonicalURL(w, r, canonical)
}

func (s *Server) handleNPMMirror(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/blob/npm/")
	if rest == "" {
		http.Error(w, "forbidden: missing path", http.StatusForbidden)
		return
	}
	canonical := "https://registry.npmjs.org/" + rest
	if r.URL.RawQuery != "" {
		canonical += "?" + r.URL.RawQuery
	}
	s.serveCanonicalURL(w, r, canonical)
}

func (s *Server) handleGenericMirror(w http.ResponseWriter, r *http.Request) {
	var rawTarget string
	if r.URL.Path == "/blob/mirror" || r.URL.Path == "/blob/mirror/" {
		rawTarget = strings.TrimSpace(r.URL.Query().Get("url"))
	} else {
		rawTarget = strings.TrimPrefix(r.URL.EscapedPath(), "/blob/mirror/")
		// Reverse proxies sometimes collapse "https://" into "https:/" in URL paths.
		if strings.HasPrefix(rawTarget, "https:/") && !strings.HasPrefix(rawTarget, "https://") {
			rawTarget = "https://" + strings.TrimPrefix(rawTarget, "https:/")
		} else if strings.HasPrefix(rawTarget, "http:/") && !strings.HasPrefix(rawTarget, "http://") {
			rawTarget = "http://" + strings.TrimPrefix(rawTarget, "http:/")
		}
		if r.URL.RawQuery != "" {
			rawTarget += "?" + r.URL.RawQuery
		}
	}
	if rawTarget == "" {
		http.Error(w, "forbidden: missing target url", http.StatusForbidden)
		return
	}
	s.serveCanonicalURL(w, r, rawTarget)
}

func (s *Server) serveCanonicalURL(w http.ResponseWriter, r *http.Request, canonical string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	snap := s.store.Get()
	if snap == nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "index not loaded", http.StatusServiceUnavailable)
		return
	}
	blob, ok := snap.Lookup(canonical)
	if !ok {
		http.Error(w, "forbidden: url is not in plugin index allowlist", http.StatusForbidden)
		return
	}
	s.serveAllowedBlob(w, r, blob, canonical, true)
}

func (s *Server) handleBlobByKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/blob/")
	if !strings.HasSuffix(name, ".tgz") {
		http.NotFound(w, r)
		return
	}
	key := strings.TrimSuffix(name, ".tgz")
	if !index.BlobKeyPattern.MatchString(key) {
		http.NotFound(w, r)
		return
	}

	// Serve hot file directly if present on disk.
	blobPath, err := index.HotBlobPath(s.cfg.BlobsDir, key)
	if err == nil {
		if info, statErr := os.Stat(blobPath); statErr == nil && info.Mode().IsRegular() {
			s.serveLocalBlobFile(w, r, blobPath, info)
			return
		}
	}

	// Fallback: if key is in index allowlist, cold-stream from its upstream channel.
	snap := s.store.Get()
	if snap == nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "index not loaded", http.StatusServiceUnavailable)
		return
	}
	blob, ok := snap.LookupKey(key)
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.serveAllowedBlob(w, r, blob, blob.URL, false)
}

func (s *Server) serveAllowedBlob(w http.ResponseWriter, r *http.Request, blob index.AllowedBlob, upstreamURL string, allowHotRedirect bool) {
	blobPath, err := index.HotBlobPath(s.cfg.BlobsDir, blob.Key)
	if err == nil {
		if info, statErr := os.Stat(blobPath); statErr == nil && info.Mode().IsRegular() {
			if allowHotRedirect && s.cfg.HotRedirectBase != "" && !s.cfg.ServeStatic {
				// Same-origin relative 302 -> Caddy serves /blobs/<key>.tgz via sendfile() with zero Go CPU.
				w.Header().Set("X-Penguin-Cache", "HIT")
				w.Header().Set("Cache-Control", "public, max-age=300")
				http.Redirect(w, r, s.cfg.HotRedirectBase+"/"+blob.Key+".tgz", http.StatusFound)
				return
			}
			s.serveLocalBlobFile(w, r, blobPath, info)
			return
		}
	}
	s.coldStream(w, r, blob, upstreamURL)
}

func (s *Server) serveLocalBlobFile(w http.ResponseWriter, r *http.Request, blobPath string, info os.FileInfo) {
	f, err := os.Open(blobPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "failed to open cached blob", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Penguin-Cache", "HIT")
	w.Header().Del("Content-Encoding")
	http.ServeContent(w, r, filepath.Base(blobPath), info.ModTime(), f)
}

func (s *Server) coldStream(w http.ResponseWriter, r *http.Request, blob index.AllowedBlob, upstreamURL string) {
	clientIP := s.clientIP(r)
	release, rejStatus, retryAfter, reason := s.limiter.Acquire(clientIP)
	if release == nil {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		w.Header().Set("X-Penguin-Cache", "BYPASS")
		s.logger.Warn("cold stream rejected", "ip", clientIP, "status", rejStatus, "reason", reason, "pkg", blob.Name, "version", blob.Version)
		http.Error(w, reason, rejStatus)
		return
	}
	defer release()

	resp, err := s.upstream.Do(r.Context(), r.Method, upstreamURL)
	if err != nil {
		s.logger.Warn("cold stream upstream error", "url", upstreamURL, "err", err)
		w.Header().Set("Retry-After", "5")
		http.Error(w, fmt.Sprintf("upstream fetch failed: %v", err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		status := http.StatusBadGateway
		if resp.StatusCode == http.StatusNotFound {
			status = http.StatusNotFound
		}
		http.Error(w, fmt.Sprintf("upstream returned HTTP %d", resp.StatusCode), status)
		return
	}

	// Refuse upstream responses that sent non-identity Content-Encoding despite Accept-Encoding: identity.
	if enc := strings.TrimSpace(strings.ToLower(resp.Header.Get("Content-Encoding"))); enc != "" && enc != "identity" {
		s.logger.Warn("upstream returned unexpected content-encoding", "url", upstreamURL, "encoding", enc)
		http.Error(w, "upstream sent compressed transfer encoding", http.StatusBadGateway)
		return
	}

	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Penguin-Cache", "MISS")
	w.Header().Set("Cache-Control", "no-transform")
	w.Header().Del("Content-Encoding")
	if resp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	if etag := resp.Header.Get("ETag"); etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		return
	}

	bufPtr := s.bufPool.Get().(*[]byte)
	defer s.bufPool.Put(bufPtr)

	paced := NewPacedReader(r.Context(), resp.Body, s.cfg.ColdRateBytesPerSec, s.limiter.AddBytes)
	written, copyErr := io.CopyBuffer(w, paced, *bufPtr)
	if copyErr != nil && r.Context().Err() == nil {
		s.logger.Warn("cold stream interrupted", "pkg", blob.Name, "version", blob.Version, "written", written, "err", copyErr)
	}
}

func (s *Server) handleStaticIndex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	f, err := os.Open(s.cfg.IndexFilePath())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.Error(w, "stat index.json failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	http.ServeContent(w, r, "index.json", info.ModTime(), f)
}

func (s *Server) handleStaticAssets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	assetsRoot := filepath.Join(s.cfg.IndexDir, "assets")
	fsHandler := http.StripPrefix("/index/assets/", http.FileServer(http.Dir(assetsRoot)))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	fsHandler.ServeHTTP(w, r)
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxyHeaders {
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			if len(parts) > 0 {
				if ip := strings.TrimSpace(parts[0]); ip != "" {
					return ip
				}
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
