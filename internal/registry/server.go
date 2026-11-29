package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const copyBufSize = 64 * 1024

// UpstreamClient follows redirects manually with strict HTTPS enforcement and zero automatic decompression.
type UpstreamClient struct {
	http          *http.Client
	maxRedirects  int
	allowLoopback bool
	userAgent     string
}

func NewUpstreamClient(cfg Config) *UpstreamClient {
	wait := cfg.UpstreamHeaderTimeout.Std()
	if wait <= 0 {
		wait = 30 * time.Second
	}
	return &UpstreamClient{
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          32,
				MaxIdleConnsPerHost:   16,
				IdleConnTimeout:       60 * time.Second,
				TLSHandshakeTimeout:   15 * time.Second,
				ResponseHeaderTimeout: wait,
				DisableCompression:    true, // preserve raw bytes & exact Content-Length
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		maxRedirects:  cfg.MaxRedirects,
		allowLoopback: cfg.AllowLoopbackUpstream,
		userAgent:     cfg.UserAgent,
	}
}

func FetchableURL(raw string, allowLoopback bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("invalid upstream url %q", raw)
	}
	if u.Scheme == "https" {
		return u, nil
	}
	if u.Scheme == "http" && allowLoopback {
		h := u.Hostname()
		if strings.EqualFold(h, "localhost") || (net.ParseIP(h) != nil && net.ParseIP(h).IsLoopback()) {
			return u, nil
		}
	}
	return nil, fmt.Errorf("refusing non-https upstream url %q", raw)
}

func (c *UpstreamClient) Do(ctx context.Context, method, rawURL string, extraHeaders map[string]string) (*http.Response, error) {
	at := rawURL
	for hop := 0; ; hop++ {
		cur, err := FetchableURL(at, c.allowLoopback)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, cur.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept-Encoding", "identity")
		if c.userAgent != "" {
			req.Header.Set("User-Agent", c.userAgent)
		}
		if hop == 0 {
			for k, v := range extraHeaders {
				req.Header.Set(k, v)
			}
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			if loc == "" {
				return resp, nil
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8*1024))
			_ = resp.Body.Close()
			if hop >= c.maxRedirects {
				return nil, fmt.Errorf("exceeded max redirects (%d)", c.maxRedirects)
			}
			ref, err := url.Parse(loc)
			if err != nil {
				return nil, err
			}
			next := cur.ResolveReference(ref)
			if cur.Scheme == "https" && next.Scheme != "https" {
				return nil, errors.New("refusing https to non-https redirect downgrade")
			}
			at = next.String()
			continue
		}
		return resp, nil
	}
}

// AdaptiveLimiter wraps golang.org/x/time/rate with hot-package priority:
//   - Idle / solo cold stream (e.g. 30 GB binary): rate.Inf (full line speed).
//   - Hot small-package traffic active within HotPriorityWindow: throttles shared cold pool
//     to ContendedColdBytesPerSec, then automatically ramps back to rate.Inf once idle.
type AdaptiveLimiter struct {
	mu            sync.Mutex
	maxGlobal     int
	maxPerIP      int
	hotWindow     time.Duration
	contendedRate float64
	multiRate     float64
	dailyLimit    int64
	statePath     string
	now           func() time.Time

	activeGlobal int
	activeByIP   map[string]int
	day          string
	dailyBytes   int64
	lastHotNano  atomic.Int64
	limiter      *rate.Limiter
	currentLimit rate.Limit
}

func NewAdaptiveLimiter(cfg Config) *AdaptiveLimiter {
	burst := 256 * 1024
	if b := int(cfg.ContendedColdBytesPerSec / 4); b > burst {
		burst = min(b, 1024*1024)
	}
	l := &AdaptiveLimiter{
		maxGlobal:     max(cfg.MaxColdConcurrency, 1),
		maxPerIP:      max(cfg.MaxColdPerIP, 1),
		hotWindow:     cfg.HotPriorityWindow.Std(),
		contendedRate: float64(cfg.ContendedColdBytesPerSec),
		multiRate:     float64(cfg.MultiColdBytesPerSec),
		dailyLimit:    cfg.DailyColdLimitBytes,
		now:           func() time.Time { return time.Now().UTC() },
		activeByIP:    make(map[string]int),
		limiter:       rate.NewLimiter(rate.Inf, burst),
		currentLimit:  rate.Inf,
	}
	if cfg.StateDir != "" && cfg.DailyColdLimitBytes > 0 {
		l.statePath = filepath.Join(cfg.StateDir, "cold-egress.json")
	}
	l.day = l.now().Format("2006-01-02")
	l.loadDailyLocked()
	return l
}

// NotifyHotActivity signals that a hot small package was just served, yielding cold-stream bandwidth.
func (l *AdaptiveLimiter) NotifyHotActivity() {
	l.lastHotNano.Store(l.now().UnixNano())
	l.reconcile()
}

func (l *AdaptiveLimiter) reconcile() string {
	now := l.now()
	hotRecent := l.contendedRate > 0 && l.hotWindow > 0 &&
		l.lastHotNano.Load() > 0 && now.UnixNano()-l.lastHotNano.Load() < l.hotWindow.Nanoseconds()

	l.mu.Lock()
	defer l.mu.Unlock()

	target := rate.Inf
	mode := "unlimited"
	switch {
	case hotRecent:
		target = rate.Limit(l.contendedRate)
		mode = "contended-hot"
	case l.multiRate > 0 && l.activeGlobal > 1:
		target = rate.Limit(l.multiRate)
		mode = "multi-cold"
	}
	if target != l.currentLimit {
		l.limiter.SetLimit(target)
		l.currentLimit = target
	}
	return mode
}

func (l *AdaptiveLimiter) Acquire(ip string) (release func(), status, retryAfter int, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDayLocked()
	if l.dailyLimit > 0 && l.dailyBytes >= l.dailyLimit {
		return nil, http.StatusServiceUnavailable, 3600, "daily cold egress budget exhausted"
	}
	if l.activeGlobal >= l.maxGlobal {
		return nil, http.StatusTooManyRequests, 5, "global cold stream concurrency limit reached"
	}
	if l.activeByIP[ip] >= l.maxPerIP {
		return nil, http.StatusTooManyRequests, 5, "per-IP cold stream concurrency limit reached"
	}
	l.activeGlobal++
	l.activeByIP[ip]++
	return func() {
		l.mu.Lock()
		l.activeGlobal--
		if l.activeByIP[ip] <= 1 {
			delete(l.activeByIP, ip)
		} else {
			l.activeByIP[ip]--
		}
		l.saveDailyLocked()
		l.mu.Unlock()
		l.reconcile()
	}, 0, 0, ""
}

func (l *AdaptiveLimiter) CopyPaced(ctx context.Context, dst io.Writer, src io.Reader, buf []byte) (int64, error) {
	var total int64
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			l.reconcile()
			if err := l.limiter.WaitN(ctx, n); err != nil {
				return total, err
			}
			nw, werr := dst.Write(buf[:n])
			total += int64(nw)
			l.addBytes(int64(nw))
			if werr != nil {
				return total, werr
			}
		}
		if rerr == io.EOF {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

func (l *AdaptiveLimiter) Stats() (active int, dailyBytes, dailyLimit int64, mode string) {
	mode = l.reconcile()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDayLocked()
	return l.activeGlobal, l.dailyBytes, l.dailyLimit, mode
}

func (l *AdaptiveLimiter) addBytes(n int64) {
	if n <= 0 {
		return
	}
	l.mu.Lock()
	l.rollDayLocked()
	l.dailyBytes += n
	l.mu.Unlock()
}

func (l *AdaptiveLimiter) rollDayLocked() {
	if today := l.now().Format("2006-01-02"); today != l.day {
		l.day = today
		l.dailyBytes = 0
	}
}

func (l *AdaptiveLimiter) loadDailyLocked() {
	if l.statePath == "" {
		return
	}
	var st struct {
		Date  string `json:"date"`
		Bytes int64  `json:"bytes"`
	}
	if raw, err := os.ReadFile(l.statePath); err == nil && json.Unmarshal(raw, &st) == nil && st.Date == l.day {
		l.dailyBytes = st.Bytes
	}
}

func (l *AdaptiveLimiter) saveDailyLocked() {
	if l.statePath == "" {
		return
	}
	raw, _ := json.Marshal(map[string]any{"date": l.day, "bytes": l.dailyBytes})
	_ = atomicWriteFile(l.statePath, raw, 0o644)
}

// Server serves /index/, /blob/, /healthz, and /readyz.
type Server struct {
	cfg         Config
	store       *Store
	upstream    *UpstreamClient
	limiter     *AdaptiveLimiter
	logger      *slog.Logger
	bufPool     sync.Pool
	mux         *http.ServeMux
	statusExtra func() map[string]any
}

func NewServer(cfg Config, store *Store, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:      cfg,
		store:    store,
		upstream: NewUpstreamClient(cfg),
		limiter:  NewAdaptiveLimiter(cfg),
		logger:   logger,
		bufPool:  sync.Pool{New: func() any { b := make([]byte, copyBufSize); return &b }},
		mux:      http.NewServeMux(),
	}
	s.mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { s.writeHealth(w, http.StatusOK) })
	s.mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.store.Get() == nil {
			s.writeHealth(w, http.StatusServiceUnavailable)
			return
		}
		s.writeHealth(w, http.StatusOK)
	})
	s.mux.HandleFunc("/blob/gh/", func(w http.ResponseWriter, r *http.Request) {
		s.servePrefixMirror(w, r, "/blob/gh/", "https://github.com/")
	})
	s.mux.HandleFunc("/blob/npm/", func(w http.ResponseWriter, r *http.Request) {
		s.servePrefixMirror(w, r, "/blob/npm/", "https://registry.npmjs.org/")
	})
	s.mux.HandleFunc("/blob/", s.handleBlobByKey)
	if cfg.ServeStatic {
		s.mux.HandleFunc("/index/index.json", s.handleStaticIndex)
		s.mux.HandleFunc("/index/assets/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "public, max-age=3600")
			http.StripPrefix("/index/assets/", http.FileServer(http.Dir(filepath.Join(cfg.IndexDir, "assets")))).ServeHTTP(w, r)
		})
		s.mux.HandleFunc("/index/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/index/" {
				s.handleStaticIndex(w, r)
				return
			}
			http.NotFound(w, r)
		})
	}
	return s
}

func (s *Server) SetStatusProvider(fn func() map[string]any) { s.statusExtra = fn }
func (s *Server) Limiter() *AdaptiveLimiter                  { return s.limiter }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Dispatch /blob/mirror/* before ServeMux so "https://" is never 301-collapsed to "https:/".
	if strings.HasPrefix(r.URL.Path, "/blob/mirror/") || r.URL.Path == "/blob/mirror" {
		s.handleGenericMirror(w, r)
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) writeHealth(w http.ResponseWriter, status int) {
	snap := s.store.Get()
	active, dailyBytes, dailyLimit, mode := s.limiter.Stats()
	out := map[string]any{
		"status":         "ok",
		"indexLoaded":    snap != nil,
		"coldActive":     active,
		"coldRateMode":   mode,
		"coldDailyBytes": dailyBytes,
		"coldDailyLimit": dailyLimit,
	}
	if status != http.StatusOK {
		out["status"] = "not_ready"
	}
	if snap != nil {
		out["entries"] = len(snap.Entries)
		out["allowedUrls"] = len(snap.ByURL)
		out["uniqueBlobs"] = len(snap.ByKey)
		out["indexLoadedAt"] = snap.LoadedAt.Format(time.RFC3339)
		if entries, err := os.ReadDir(s.cfg.BlobsDir); err == nil {
			n := 0
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".tgz") {
					n++
				}
			}
			out["hotBlobs"] = n
		}
	}
	if s.statusExtra != nil {
		for k, v := range s.statusExtra() {
			out[k] = v
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) servePrefixMirror(w http.ResponseWriter, r *http.Request, prefix, targetBase string) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
	if rest == "" {
		http.Error(w, "forbidden: missing path", http.StatusForbidden)
		return
	}
	canonical := targetBase + rest
	if r.URL.RawQuery != "" {
		canonical += "?" + r.URL.RawQuery
	}
	s.serveCanonicalURL(w, r, canonical)
}

func (s *Server) handleGenericMirror(w http.ResponseWriter, r *http.Request) {
	var raw string
	if r.URL.Path == "/blob/mirror" || r.URL.Path == "/blob/mirror/" {
		raw = strings.TrimSpace(r.URL.Query().Get("url"))
	} else {
		raw = strings.TrimPrefix(r.URL.EscapedPath(), "/blob/mirror/")
		if strings.HasPrefix(raw, "https:/") && !strings.HasPrefix(raw, "https://") {
			raw = "https://" + strings.TrimPrefix(raw, "https:/")
		} else if strings.HasPrefix(raw, "http:/") && !strings.HasPrefix(raw, "http://") {
			raw = "http://" + strings.TrimPrefix(raw, "http:/")
		}
		if r.URL.RawQuery != "" {
			raw += "?" + r.URL.RawQuery
		}
	}
	if raw == "" {
		http.Error(w, "forbidden: missing target url", http.StatusForbidden)
		return
	}
	s.serveCanonicalURL(w, r, raw)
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
	blob, ok := snap.ByURL[canonical]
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
	if !blobKeyRe.MatchString(key) {
		http.NotFound(w, r)
		return
	}
	if p, err := HotBlobPath(s.cfg.BlobsDir, key); err == nil {
		if info, statErr := os.Stat(p); statErr == nil && info.Mode().IsRegular() {
			s.limiter.NotifyHotActivity()
			s.serveHotFile(w, r, p, info)
			return
		}
	}
	snap := s.store.Get()
	if snap == nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "index not loaded", http.StatusServiceUnavailable)
		return
	}
	blob, ok := snap.ByKey[key]
	if !ok {
		http.NotFound(w, r)
		return
	}
	s.serveAllowedBlob(w, r, blob, blob.URL, false)
}

func (s *Server) serveAllowedBlob(w http.ResponseWriter, r *http.Request, blob AllowedBlob, upstreamURL string, allowRedirect bool) {
	if p, err := HotBlobPath(s.cfg.BlobsDir, blob.Key); err == nil {
		if info, statErr := os.Stat(p); statErr == nil && info.Mode().IsRegular() {
			s.limiter.NotifyHotActivity()
			if allowRedirect && s.cfg.HotRedirectBase != "" && !s.cfg.ServeStatic {
				w.Header().Set("X-Penguin-Cache", "HIT")
				w.Header().Set("Cache-Control", "public, max-age=300")
				http.Redirect(w, r, s.cfg.HotRedirectBase+"/"+blob.Key+".tgz", http.StatusFound)
				return
			}
			s.serveHotFile(w, r, p, info)
			return
		}
	}
	s.coldStream(w, r, blob, upstreamURL)
}

func (s *Server) serveHotFile(w http.ResponseWriter, r *http.Request, p string, info os.FileInfo) {
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Penguin-Cache", "HIT")
	w.Header().Del("Content-Encoding")
	http.ServeContent(w, r, filepath.Base(p), info.ModTime(), f)
}

func (s *Server) coldStream(w http.ResponseWriter, r *http.Request, blob AllowedBlob, upstreamURL string) {
	ip := s.clientIP(r)
	release, rejStatus, retryAfter, reason := s.limiter.Acquire(ip)
	if release == nil {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		w.Header().Set("X-Penguin-Cache", "BYPASS")
		http.Error(w, reason, rejStatus)
		return
	}
	defer release()

	resp, err := s.upstream.Do(r.Context(), r.Method, upstreamURL, nil)
	if err != nil {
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
	if enc := strings.TrimSpace(strings.ToLower(resp.Header.Get("Content-Encoding"))); enc != "" && enc != "identity" {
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
	if _, err := s.limiter.CopyPaced(r.Context(), w, resp.Body, *bufPtr); err != nil && r.Context().Err() == nil {
		s.logger.Warn("cold stream interrupted", "pkg", blob.Name, "version", blob.Version, "err", err)
	}
}

func (s *Server) handleStaticIndex(w http.ResponseWriter, r *http.Request) {
	f, err := os.Open(s.cfg.IndexFilePath())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.Error(w, "stat failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	http.ServeContent(w, r, "index.json", info.ModTime(), f)
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxyHeaders {
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			return xri
		}
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if ip := strings.TrimSpace(strings.Split(xff, ",")[0]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
