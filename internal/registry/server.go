package registry

import (
	"bytes"
	"context"
	"crypto/sha512"
	_ "embed"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const copyBufSize = 64 * 1024

//go:embed home.html
var homeHTML []byte

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// UpstreamClient enforces HTTPS-only public-IP outbound fetches with bounded concurrent dials,
// one hard deadline across DNS+connect attempts, manual redirects, and no auto-decompression.
type UpstreamClient struct {
	http               *http.Client
	maxRedirects       int
	headerTimeout      time.Duration
	staleRedirectDelay time.Duration
	allowLoopback      bool
	userAgent          string
}

func NewUpstreamClient(cfg Config) *UpstreamClient {
	wait := cfg.UpstreamHeaderTimeout.Std()
	if wait <= 0 {
		wait = 15 * time.Second
	}
	maxDials := max(cfg.MaxColdConcurrency*2, 16)
	dialSem := make(chan struct{}, maxDials)
	dialer := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}
	return &UpstreamClient{
		http: &http.Client{
			Transport: &http.Transport{
				Proxy:             nil, // never honor ambient HTTP_PROXY/HTTPS_PROXY
				DialContext:       safeDialContext(dialer, dialSem, 8*time.Second, cfg.AllowLoopbackUpstream),
				ForceAttemptHTTP2: true,
				HTTP2: &http.HTTP2Config{
					SendPingTimeout:  15 * time.Second,
					PingTimeout:      15 * time.Second,
					WriteByteTimeout: 15 * time.Second,
				},
				MaxIdleConns:          32,
				MaxIdleConnsPerHost:   16,
				MaxConnsPerHost:       max(cfg.MaxColdConcurrency+4, 16),
				IdleConnTimeout:       60 * time.Second,
				TLSHandshakeTimeout:   8 * time.Second,
				ResponseHeaderTimeout: wait,
				DisableCompression:    true,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		maxRedirects:       cfg.MaxRedirects,
		headerTimeout:      wait,
		staleRedirectDelay: 500 * time.Millisecond,
		allowLoopback:      cfg.AllowLoopbackUpstream,
		userAgent:          cfg.UserAgent,
	}
}

func safeDialContext(dialer *net.Dialer, dialSem chan struct{}, totalBudget time.Duration, allowLoopback bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCtx, cancel := context.WithTimeout(ctx, totalBudget)
		defer cancel()

		select {
		case dialSem <- struct{}{}:
			defer func() { <-dialSem }()
		case <-dialCtx.Done():
			return nil, dialCtx.Err()
		}

		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if !allowLoopback && port != "443" {
			return nil, fmt.Errorf("refusing non-443 outbound port %q", port)
		}
		ips, err := net.DefaultResolver.LookupNetIP(dialCtx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("resolve %q: %w", host, err)
		}
		var valid []netip.Addr
		for _, ip := range ips {
			ip = ip.Unmap()
			if isAllowedRemoteIP(ip, allowLoopback) {
				valid = append(valid, ip)
			}
		}
		if len(valid) == 0 {
			return nil, fmt.Errorf("refusing non-public destination for %q", host)
		}
		var lastErr error
		for _, ip := range valid {
			if dialCtx.Err() != nil {
				return nil, dialCtx.Err()
			}
			conn, derr := dialer.DialContext(dialCtx, network, net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}
}

func isAllowedRemoteIP(ip netip.Addr, allowLoopback bool) bool {
	if allowLoopback && ip.IsLoopback() {
		return true
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsUnspecified() || cgnatPrefix.Contains(ip) {
		return false
	}
	return true
}

func FetchableURL(raw string, allowLoopback bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("invalid upstream url %q", raw)
	}
	if u.Scheme == "https" {
		if p := u.Port(); !allowLoopback && p != "" && p != "443" {
			return nil, fmt.Errorf("refusing non-443 https port %q", p)
		}
		return u, nil
	}
	if u.Scheme == "http" && allowLoopback {
		h := u.Hostname()
		if strings.EqualFold(h, "localhost") {
			return u, nil
		}
		if ip, perr := netip.ParseAddr(h); perr == nil && ip.IsLoopback() {
			return u, nil
		}
	}
	return nil, fmt.Errorf("refusing non-https upstream url %q", raw)
}

// localFilePath parses a file:// URL via net/url and returns its local filesystem path.
func localFilePath(raw string) (string, bool, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false, err
	}
	if u.Scheme != "file" {
		return "", false, nil
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", true, fmt.Errorf("unsupported remote file URL host %q", u.Host)
	}
	if u.Path == "" {
		return "", true, fmt.Errorf("empty path in file URL %q", raw)
	}
	return u.Path, true, nil
}

// Do resolves redirects manually before headerDeadline (defaults to now+headerTimeout when zero).
// Returns (resp, cancelReq, err); canceling reqCtx aborts blocked HTTP/1.1 Reads directly.
func (c *UpstreamClient) Do(ctx context.Context, method, rawURL string, headerDeadline time.Time) (*http.Response, context.CancelFunc, error) {
	return c.do(ctx, method, rawURL, headerDeadline, "")
}

func (c *UpstreamClient) do(ctx context.Context, method, rawURL string, headerDeadline time.Time, ifNoneMatch string) (*http.Response, context.CancelFunc, error) {
	if headerDeadline.IsZero() {
		headerDeadline = time.Now().Add(c.headerTimeout)
	}
	at := rawURL
	retriedStaleRedirect := false
	for hop := 0; ; hop++ {
		remaining := time.Until(headerDeadline)
		if remaining <= 0 {
			return nil, nil, context.DeadlineExceeded
		}
		cur, err := FetchableURL(at, c.allowLoopback)
		if err != nil {
			return nil, nil, err
		}
		reqCtx, cancelReq := context.WithCancel(ctx)
		timer := time.AfterFunc(remaining, cancelReq)

		req, err := http.NewRequestWithContext(reqCtx, method, cur.String(), nil)
		if err != nil {
			timer.Stop()
			cancelReq()
			return nil, nil, err
		}
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Accept-Encoding", "identity")
		if c.userAgent != "" {
			req.Header.Set("User-Agent", c.userAgent)
		}
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}

		resp, err := c.http.Do(req)
		timer.Stop()
		if err != nil {
			cancelReq()
			return nil, nil, err
		}

		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			if loc == "" {
				return resp, cancelReq, nil
			}
			cancelReq()
			_ = resp.Body.Close()
			if hop >= c.maxRedirects {
				return nil, nil, fmt.Errorf("exceeded max redirects (%d)", c.maxRedirects)
			}
			ref, err := url.Parse(loc)
			if err != nil {
				return nil, nil, err
			}
			next := cur.ResolveReference(ref)
			if cur.Scheme == "https" && next.Scheme != "https" {
				return nil, nil, errors.New("refusing https to non-https redirect downgrade")
			}
			at = next.String()
			continue
		}

		// GitHub's edge can serve a stale-while-revalidate 302 whose embedded short-lived
		// release-asset JWT has already expired, causing the target to answer HTTP 618.
		// Retry once from the original URL after a brief pause so the refreshed 302 lands.
		if hop > 0 && resp.StatusCode == 618 && !retriedStaleRedirect {
			cancelReq()
			_ = resp.Body.Close()
			retriedStaleRedirect = true
			if delay := c.staleRedirectDelay; delay > 0 {
				if rem := time.Until(headerDeadline); rem <= 0 {
					return nil, nil, context.DeadlineExceeded
				} else if delay > rem {
					delay = rem
				}
				t := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					t.Stop()
					return nil, nil, ctx.Err()
				case <-t.C:
				}
			}
			at = rawURL
			hop = -1
			continue
		}
		return resp, cancelReq, nil
	}
}

// AdaptiveLimiter bounds hot/cold concurrency (globally + per-IP) and wraps golang.org/x/time/rate:
//   - Idle / solo cold stream (e.g. 30 GB binary): rate.Inf (unlimited line speed).
//   - Active hot GET progress: ONLY when a 200/206 hot write actually succeeds with n > 0 bytes,
//     lastHotProgress advances; within HotHysteresis of that timestamp the shared cold limiter
//     yields to ContendedColdBytesPerSec, then automatically restores rate.Inf.
//     Blocked or failed hot writes never throttle cold downloads.
type AdaptiveLimiter struct {
	mu              sync.Mutex
	maxHotGlobal    int
	maxHotPerIP     int
	activeHot       int
	activeHotByIP   map[string]int
	maxColdGlobal   int
	maxColdPerIP    int
	activeCold      int
	activeColdByIP  map[string]int
	hysteresis      time.Duration
	contendedRate   rate.Limit
	lastHotProgress time.Time
	limiter         *rate.Limiter
	currentLimit    rate.Limit
}

func NewAdaptiveLimiter(cfg Config) *AdaptiveLimiter {
	burst := 256 * 1024
	if b := int(cfg.ContendedColdBytesPerSec / 4); b > burst {
		burst = min(b, 1024*1024)
	}
	return &AdaptiveLimiter{
		maxHotGlobal:   max(cfg.MaxHotConcurrency, 1),
		maxHotPerIP:    max(cfg.MaxHotPerIP, 1),
		activeHotByIP:  make(map[string]int),
		maxColdGlobal:  max(cfg.MaxColdConcurrency, 1),
		maxColdPerIP:   max(cfg.MaxColdPerIP, 1),
		activeColdByIP: make(map[string]int),
		hysteresis:     cfg.HotHysteresis.Std(),
		contendedRate:  rate.Limit(cfg.ContendedColdBytesPerSec),
		limiter:        rate.NewLimiter(rate.Inf, burst),
		currentLimit:   rate.Inf,
	}
}

// NoteHotProgress records successful delivery of n > 0 bytes on a hot 200/206 GET response.
func (l *AdaptiveLimiter) NoteHotProgress() {
	now := time.Now()
	l.mu.Lock()
	l.lastHotProgress = now
	l.reconcileLocked(now)
	l.mu.Unlock()
}

func (l *AdaptiveLimiter) reconcileLocked(now time.Time) string {
	target := rate.Inf
	mode := "unlimited"
	if l.contendedRate > 0 && l.hysteresis > 0 && !l.lastHotProgress.IsZero() && now.Sub(l.lastHotProgress) < l.hysteresis {
		target = l.contendedRate
		mode = "contended-hot"
	}
	if target != l.currentLimit {
		l.limiter.SetLimit(target)
		l.currentLimit = target
	}
	return mode
}

func (l *AdaptiveLimiter) AcquireHot(ip string) (release func(), status int, retryAfter int, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.activeHot >= l.maxHotGlobal {
		return nil, http.StatusServiceUnavailable, 2, "hot server capacity reached"
	}
	if l.activeHotByIP[ip] >= l.maxHotPerIP {
		return nil, http.StatusTooManyRequests, 2, "per-IP hot concurrency limit reached"
	}
	l.activeHot++
	l.activeHotByIP[ip]++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.activeHot--
			if l.activeHotByIP[ip] <= 1 {
				delete(l.activeHotByIP, ip)
			} else {
				l.activeHotByIP[ip]--
			}
			l.mu.Unlock()
		})
	}, 0, 0, ""
}

func (l *AdaptiveLimiter) AcquireCold(ip string) (release func(), retryAfter int, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.activeCold >= l.maxColdGlobal {
		return nil, 5, "global cold stream concurrency limit reached"
	}
	if l.activeColdByIP[ip] >= l.maxColdPerIP {
		return nil, 5, "per-IP cold stream concurrency limit reached"
	}
	l.activeCold++
	l.activeColdByIP[ip]++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.activeCold--
			if l.activeColdByIP[ip] <= 1 {
				delete(l.activeColdByIP, ip)
			} else {
				l.activeColdByIP[ip]--
			}
			l.reconcileLocked(time.Now())
			l.mu.Unlock()
		})
	}, 0, ""
}

func (l *AdaptiveLimiter) WaitCold(ctx context.Context, n int) error {
	l.mu.Lock()
	l.reconcileLocked(time.Now())
	l.mu.Unlock()
	return l.limiter.WaitN(ctx, n)
}

func (l *AdaptiveLimiter) Stats() (activeCold, activeHot int, mode string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	mode = l.reconcileLocked(time.Now())
	return l.activeCold, l.activeHot, mode
}

// SyncStatus carries typed background worker telemetry included in /healthz and /readyz.
type SyncStatus struct {
	LastIndexSyncAt   string `json:"lastIndexSyncAt,omitempty"`
	LastIndexSyncOK   *bool  `json:"lastIndexSyncOk,omitempty"`
	LastLandingSyncAt string `json:"lastLandingSyncAt,omitempty"`
	LastLandingSyncOK *bool  `json:"lastLandingSyncOk,omitempty"`
}

type healthResponse struct {
	Status            string `json:"status"`
	IndexLoaded       bool   `json:"indexLoaded"`
	IndexFresh        bool   `json:"indexFresh"`
	LandingEnabled    bool   `json:"landingEnabled"`
	LandingReady      bool   `json:"landingReady"`
	ColdActive        int    `json:"coldActive"`
	HotActive         int    `json:"hotActive"`
	ColdRateMode      string `json:"coldRateMode"`
	HotBlobs          int64  `json:"hotBlobs"`
	Entries           *int   `json:"entries,omitempty"`
	AllowedURLs       *int   `json:"allowedUrls,omitempty"`
	UniqueBlobs       *int   `json:"uniqueBlobs,omitempty"`
	IndexAgeSec       *int   `json:"indexAgeSec,omitempty"`
	LastIndexSyncAt   string `json:"lastIndexSyncAt,omitempty"`
	LastIndexSyncOK   *bool  `json:"lastIndexSyncOk,omitempty"`
	LastLandingSyncAt string `json:"lastLandingSyncAt,omitempty"`
	LastLandingSyncOK *bool  `json:"lastLandingSyncOk,omitempty"`
}

// Server serves /index/, /assets/, /blob/v1/, /healthz, and /readyz from a single consistent Snapshot.
type Server struct {
	cfg          Config
	store        *Store
	upstream     *UpstreamClient
	limiter      *AdaptiveLimiter
	indexSem     chan struct{}
	assetMu      sync.Mutex
	assetLocks   map[string]*sync.Mutex
	mux          *http.ServeMux
	logger       *slog.Logger
	bufPool      sync.Pool
	hotBlobCount atomic.Int64
	statusExtra  func() SyncStatus
	landingReady func() bool
}

func NewServer(cfg Config, store *Store, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:        cfg,
		store:      store,
		upstream:   NewUpstreamClient(cfg),
		limiter:    NewAdaptiveLimiter(cfg),
		indexSem:   make(chan struct{}, max(cfg.MaxIndexConcurrency, 1)),
		assetLocks: make(map[string]*sync.Mutex),
		mux:        http.NewServeMux(),
		logger:     logger,
		bufPool:    sync.Pool{New: func() any { b := make([]byte, copyBufSize); return &b }},
	}
	// Go 1.22+ ServeMux "GET ..." matches GET and HEAD and returns 405 with Allow header for other methods.
	s.mux.HandleFunc("GET /{$}", s.handleHome)
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		s.writeHealth(w, http.StatusOK)
	})
	s.mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.freshSnapshot() == nil || !s.isLandingReady() {
			s.writeHealth(w, http.StatusServiceUnavailable)
			return
		}
		s.writeHealth(w, http.StatusOK)
	})
	s.mux.HandleFunc("GET /index", s.handleIndexRedirect)
	s.mux.HandleFunc("GET /index/{$}", s.handleIndexRedirect)
	s.mux.HandleFunc("GET /index/index.json", s.handleIndexJSON)
	s.mux.HandleFunc("GET /index/v1", s.handleIndexV1Redirect)
	s.mux.HandleFunc("GET /index/v1/{$}", s.handleIndexV1Redirect)
	s.mux.HandleFunc("GET /index/v1/index.json", s.handleIndexJSON)
	s.mux.HandleFunc("GET /index/v2/catalog.json", s.handleIndexV2Catalog)
	s.mux.HandleFunc("GET /index/v2/pkg/{rest...}", s.handleIndexV2Pkg)
	s.mux.HandleFunc("GET /index/v2/meta/{rest...}", s.handleIndexV2Meta)
	s.mux.HandleFunc("GET /assets/{rest...}", s.handleAsset)
	s.mux.HandleFunc("GET /blob/v1/{spec}", s.handleBlobV1)
	s.mux.HandleFunc("GET /blob/mirror", s.handleMirrorQuery)
	s.mux.HandleFunc("GET /blob/gh/{rest...}", s.makePrefixMirror("https://github.com"))
	s.mux.HandleFunc("GET /blob/npm/{rest...}", s.makePrefixMirror("https://registry.npmjs.org"))
	return s
}

func (s *Server) SetStatusProvider(fn func() SyncStatus) { s.statusExtra = fn }
func (s *Server) SetLandingReadiness(fn func() bool)     { s.landingReady = fn }
func (s *Server) SetHotBlobCount(n int)                  { s.hotBlobCount.Store(int64(n)) }
func (s *Server) Limiter() *AdaptiveLimiter              { return s.limiter }

// freshSnapshot fails closed when no snapshot is loaded or when it exceeds IndexMaxAge.
func (s *Server) freshSnapshot() *Snapshot {
	snap := s.store.Get()
	if snap == nil {
		return nil
	}
	if maxAge := s.cfg.IndexMaxAge.Std(); maxAge > 0 && time.Since(snap.UpdatedAt) > maxAge {
		return nil
	}
	return snap
}

func (s *Server) isLandingReady() bool {
	if s.landingReady == nil {
		return true
	}
	return s.landingReady()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Reject ANY non-zero or unknown-length (chunked / Transfer-Encoding) upload BEFORE slot admission,
	// closing the HTTP/1.1 connection so Go does not hang trying to drain an unfinished request body.
	if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		w.Header().Set("Connection", "close")
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second))
		http.Error(w, "request body not allowed", http.StatusRequestEntityTooLarge)
		return
	}
	s.mux.ServeHTTP(w, r)
}

type homeRow struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Key       string `json:"key"`
	Size      int64  `json:"size"`
	UpdatedAt int64  `json:"updatedAt"`
	Latest    bool   `json:"latest"`
}

type homePayload struct {
	IndexBytes int       `json:"indexBytes"`
	Entries    int       `json:"entries"`
	Rows       []homeRow `json:"rows"`
}

func (s *Server) buildHomePayload() homePayload {
	snap := s.store.Get()
	if snap == nil {
		return homePayload{Rows: []homeRow{}}
	}
	latestIdx := make(map[string]int, len(snap.Entries))
	for i, e := range snap.Entries {
		if prev, ok := latestIdx[e.Name]; !ok || CompareSemver(e.Version, snap.Entries[prev].Version) > 0 {
			latestIdx[e.Name] = i
		}
	}
	rows := make([]homeRow, 0, len(snap.Entries))
	for i, e := range snap.Entries {
		key, _ := BlobKeyFromIntegrity(e.Integrity)
		var size int64 = -1
		if p, err := HotBlobPath(s.cfg.BlobsDir, key); err == nil {
			if info, serr := os.Stat(p); serr == nil && info.Mode().IsRegular() {
				size = info.Size()
			}
		}
		rows = append(rows, homeRow{
			Name:      e.Name,
			Version:   e.Version,
			Key:       key,
			Size:      size,
			UpdatedAt: e.UpdatedAt,
			Latest:    latestIdx[e.Name] == i,
		})
	}
	return homePayload{
		IndexBytes: len(snap.RawJSON),
		Entries:    len(snap.Entries),
		Rows:       rows,
	}
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	rawJSON, _ := jsonv2.Marshal(s.buildHomePayload())
	safeJSON := bytes.ReplaceAll(rawJSON, []byte("</"), []byte("<\\/"))
	page := bytes.Replace(homeHTML, []byte("__REGISTRY_DATA__"), safeJSON, 1)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(page)
	}
}

func (s *Server) handleIndexRedirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/index/v1/index.json", http.StatusFound)
}

func (s *Server) handleIndexV1Redirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/index/v1/index.json", http.StatusFound)
}

func (s *Server) writeHealth(w http.ResponseWriter, status int) {
	snap := s.store.Get()
	fresh := s.freshSnapshot() != nil
	activeCold, activeHot, mode := s.limiter.Stats()
	resp := healthResponse{
		Status:         "ok",
		IndexLoaded:    snap != nil,
		IndexFresh:     fresh,
		LandingEnabled: s.cfg.LandingTarballURL != "" && s.cfg.LandingSyncInterval.Std() > 0,
		LandingReady:   s.isLandingReady(),
		ColdActive:     activeCold,
		HotActive:      activeHot,
		ColdRateMode:   mode,
		HotBlobs:       s.hotBlobCount.Load(),
	}
	if status != http.StatusOK {
		resp.Status = "not_ready"
	}
	if snap != nil {
		entries := len(snap.Entries)
		allowed := len(snap.ByURL)
		unique := len(snap.ByKey)
		age := int(time.Since(snap.UpdatedAt).Seconds())
		resp.Entries = &entries
		resp.AllowedURLs = &allowed
		resp.UniqueBlobs = &unique
		resp.IndexAgeSec = &age
	}
	if s.statusExtra != nil {
		extra := s.statusExtra()
		resp.LastIndexSyncAt = extra.LastIndexSyncAt
		resp.LastIndexSyncOK = extra.LastIndexSyncOK
		resp.LastLandingSyncAt = extra.LastLandingSyncAt
		resp.LastLandingSyncOK = extra.LastLandingSyncOK
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = jsonv2.MarshalWrite(w, resp)
}

func (s *Server) serveIndexDoc(w http.ResponseWriter, r *http.Request, filename string, doc StaticDoc, updatedAt time.Time) {
	// Separate index admission pool so saturating hot blob downloads never disables /index/* endpoints.
	select {
	case s.indexSem <- struct{}{}:
		defer func() { <-s.indexSem }()
	default:
		w.Header().Set("Retry-After", "2")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", doc.ETag)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	dw := &deadlineBodyWriter{ResponseWriter: w, stall: s.stallDuration()}
	defer dw.finish()
	http.ServeContent(dw, r, filename, updatedAt, bytes.NewReader(doc.Raw))
}

func (s *Server) handleIndexJSON(w http.ResponseWriter, r *http.Request) {
	snap := s.freshSnapshot()
	if snap == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "index unavailable", http.StatusServiceUnavailable)
		return
	}
	s.serveIndexDoc(w, r, "index.json", snap.PublicV1, snap.UpdatedAt)
}

func (s *Server) handleIndexV2Catalog(w http.ResponseWriter, r *http.Request) {
	snap := s.freshSnapshot()
	if snap == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "index unavailable", http.StatusServiceUnavailable)
		return
	}
	s.serveIndexDoc(w, r, "catalog.json", snap.V2Catalog, snap.UpdatedAt)
}

func (s *Server) handleIndexV2Pkg(w http.ResponseWriter, r *http.Request) {
	snap := s.freshSnapshot()
	if snap == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "index unavailable", http.StatusServiceUnavailable)
		return
	}
	name, ok := strings.CutSuffix(r.PathValue("rest"), ".json")
	if !ok || name == "" {
		http.NotFound(w, r)
		return
	}
	doc, found := snap.V2Pkg[name]
	if !found {
		http.NotFound(w, r)
		return
	}
	s.serveIndexDoc(w, r, name+".json", doc, snap.UpdatedAt)
}

func (s *Server) handleIndexV2Meta(w http.ResponseWriter, r *http.Request) {
	snap := s.freshSnapshot()
	if snap == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "index unavailable", http.StatusServiceUnavailable)
		return
	}
	name, ok := strings.CutSuffix(r.PathValue("rest"), ".json")
	if !ok || name == "" {
		http.NotFound(w, r)
		return
	}
	doc, found := snap.V2Meta[name]
	if !found {
		http.NotFound(w, r)
		return
	}
	s.serveIndexDoc(w, r, name+".json", doc, snap.UpdatedAt)
}

func (s *Server) makePrefixMirror(targetBase string) http.HandlerFunc {
	base, err := url.Parse(targetBase)
	if err != nil {
		panic(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		rest := r.PathValue("rest")
		if rest == "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		target := *base
		target.Path = "/" + rest
		target.RawQuery = r.URL.RawQuery
		target.ForceQuery = r.URL.ForceQuery
		s.serveCanonicalURL(w, r, target.String())
	}
}

func (s *Server) handleMirrorQuery(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("url"))
	if raw == "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	s.serveCanonicalURL(w, r, raw)
}

func (s *Server) serveCanonicalURL(w http.ResponseWriter, r *http.Request, canonical string) {
	snap := s.freshSnapshot()
	if snap == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "index unavailable", http.StatusServiceUnavailable)
		return
	}
	blob, ok := snap.ByURL[canonical]
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// Mutable URL alias: disable mtime-only revalidation so a digest change can never return a false 304.
	s.serveAuthorizedBlob(w, r, blob, []Channel{{Kind: blob.ChannelKind, URL: canonical}}, false)
}

// handleBlobV1 serves the single canonical PRFC-0006 content-addressed blob endpoint:
// GET /blob/v1/<alg>:<safeBase64> (currently sha512:<86-char unpadded base64url>).
// Filename-suffix aliases (such as .tgz) are intentionally rejected to avoid CDN cache fragmentation.
func (s *Server) handleBlobV1(w http.ResponseWriter, r *http.Request) {
	alg, key, ok := strings.Cut(r.PathValue("spec"), ":")
	if !ok || alg != "sha512" || !blobKeyRe.MatchString(key) {
		http.NotFound(w, r)
		return
	}
	snap := s.freshSnapshot()
	if snap == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "index unavailable", http.StatusServiceUnavailable)
		return
	}
	blob, ok := snap.ByKey[key]
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	s.serveAuthorizedBlob(w, r, blob, blob.Channels, true)
}

func (s *Server) lockAssetKey(key string) func() {
	s.assetMu.Lock()
	mu, ok := s.assetLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		s.assetLocks[key] = mu
	}
	s.assetMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// handleAsset serves verified display assets (icon.svg, README.md) under GET /assets/<name>/<version>/<file>.
// Assets are extracted exclusively from tarballs that pass SHA-512 verification against entry.integrity.
func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	snap := s.freshSnapshot()
	if snap == nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, "index unavailable", http.StatusServiceUnavailable)
		return
	}
	asset, ok := snap.ByAsset[r.PathValue("rest")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := s.ensureAssetReady(r.Context(), asset); err != nil {
		s.logger.Warn("failed to prepare verified asset", "pkg", asset.Name, "version", asset.Version, "file", asset.File, "err", err)
		http.Error(w, "asset unavailable", http.StatusBadGateway)
		return
	}
	fp, err := AssetFilePath(s.cfg.AssetsDir, asset.Key, asset.File)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	data, err := os.ReadFile(fp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "asset read error", http.StatusInternalServerError)
		return
	}

	switch asset.File {
	case assetIconFile:
		w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'")
	case assetReadmeFile:
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", assetETag(data))
	dw := &deadlineBodyWriter{ResponseWriter: w, stall: s.stallDuration()}
	defer dw.finish()
	http.ServeContent(dw, r, asset.File, snap.UpdatedAt, bytes.NewReader(data))
}

func (s *Server) ensureAssetReady(ctx context.Context, asset AllowedAsset) error {
	if IsAssetsExtracted(s.cfg.AssetsDir, asset.Key) {
		return nil
	}
	unlock := s.lockAssetKey(asset.Key)
	defer unlock()
	if IsAssetsExtracted(s.cfg.AssetsDir, asset.Key) {
		return nil
	}
	if err := EnsureAssetsFromHotBlob(s.cfg.BlobsDir, s.cfg.AssetsDir, asset.Key); err == nil {
		return nil
	}
	return s.fetchAndExtractColdAssets(ctx, asset)
}

func (s *Server) fetchAndExtractColdAssets(ctx context.Context, asset AllowedAsset) error {
	if err := os.MkdirAll(s.cfg.AssetsDir, 0o755); err != nil {
		return err
	}
	maxSize := int64(maxColdAssetTgzSize)
	if s.cfg.HotMaxFileBytes > 0 && s.cfg.HotMaxFileBytes < maxSize {
		maxSize = s.cfg.HotMaxFileBytes
	}

	var lastErr error
	for _, ch := range asset.Channels {
		resp, cancel, err := s.upstream.Do(ctx, http.MethodGet, ch.URL, time.Time{})
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK || !hasNoTransferCompression(resp.Header) {
			cancel()
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("%s HTTP %d", ch.Kind, resp.StatusCode)
			continue
		}
		if resp.ContentLength > maxSize {
			cancel()
			_ = resp.Body.Close()
			lastErr = errors.New("tarball exceeds cold asset limit")
			continue
		}
		f, err := os.CreateTemp(s.cfg.AssetsDir, ".cold-tgz-*.tmp")
		if err != nil {
			cancel()
			_ = resp.Body.Close()
			return err
		}
		tmpPath := f.Name()
		h := sha512.New()
		n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxSize+1))
		cancel()
		_ = resp.Body.Close()
		_ = f.Close()
		if copyErr != nil || n == 0 || n > maxSize || (resp.ContentLength > 0 && n != resp.ContentLength) {
			_ = os.Remove(tmpPath)
			lastErr = fmt.Errorf("cold asset download failed (%d bytes): %v", n, copyErr)
			continue
		}
		var sum [sha512.Size]byte
		h.Sum(sum[:0])
		if got := IntegrityFromDigest(sum); got != asset.Integrity {
			_ = os.Remove(tmpPath)
			lastErr = errors.New("sha512 mismatch")
			continue
		}
		extractErr := ExtractVerifiedTarballAssets(tmpPath, s.cfg.AssetsDir, asset.Key)
		_ = os.Remove(tmpPath)
		if extractErr != nil {
			lastErr = extractErr
			continue
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("no usable upstream channel")
	}
	return lastErr
}

func (s *Server) serveAuthorizedBlob(w http.ResponseWriter, r *http.Request, blob AllowedBlob, channels []Channel, immutableByDigest bool) {
	if p, err := HotBlobPath(s.cfg.BlobsDir, blob.Key); err == nil {
		// Detect cache miss BEFORE taking a hot FD slot so saturated hot pools never block cold misses.
		if st, serr := os.Stat(p); serr == nil && st.Mode().IsRegular() {
			ip := s.clientIP(r)
			releaseHot, status, retryAfter, reason := s.limiter.AcquireHot(ip)
			if releaseHot == nil {
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				http.Error(w, reason, status)
				return
			}
			f, oerr := os.Open(p)
			if oerr == nil {
				info, ierr := f.Stat()
				if ierr == nil && info.Mode().IsRegular() {
					defer releaseHot()
					defer f.Close()
					s.serveHotFile(w, r, blob.Key, f, info, immutableByDigest)
					return
				}
				_ = f.Close()
			}
			releaseHot()
		}
	}
	s.coldStream(w, r, blob, channels)
}

func (s *Server) serveHotFile(w http.ResponseWriter, r *http.Request, key string, f *os.File, info os.FileInfo, immutableByDigest bool) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.tgz"`, key))
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", fmt.Sprintf("%q", key))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Penguin-Cache", "HIT")
	w.Header().Del("Content-Encoding")

	hw := &deadlineBodyWriter{
		ResponseWriter: w,
		stall:          s.stallDuration(),
		trackHot:       r.Method == http.MethodGet,
		limiter:        s.limiter,
	}
	defer hw.finish()
	// For mutable URL aliases, omit ModTime so http.ServeContent revalidates strictly by strong digest ETag.
	var modTime time.Time
	if immutableByDigest {
		modTime = info.ModTime()
	}
	http.ServeContent(hw, r, key+".tgz", modTime, f)
}

// deadlineBodyWriter enforces rolling write deadlines on hot/index responses and advances
// AdaptiveLimiter.NoteHotProgress() ONLY AFTER a 200/206 GET Write succeeds with n > 0 bytes.
type deadlineBodyWriter struct {
	http.ResponseWriter
	stall    time.Duration
	trackHot bool
	limiter  *AdaptiveLimiter
	status   int
}

func (d *deadlineBodyWriter) Unwrap() http.ResponseWriter { return d.ResponseWriter }

func (d *deadlineBodyWriter) WriteHeader(code int) {
	d.status = code
	d.ResponseWriter.WriteHeader(code)
}

func (d *deadlineBodyWriter) Write(p []byte) (int, error) {
	if d.status == 0 {
		d.status = http.StatusOK
	}
	rc := http.NewResponseController(d.ResponseWriter)
	_ = rc.SetWriteDeadline(time.Now().Add(d.stall))
	n, err := d.ResponseWriter.Write(p)
	if n > 0 && d.trackHot && d.limiter != nil && (d.status == http.StatusOK || d.status == http.StatusPartialContent) {
		d.limiter.NoteHotProgress()
	}
	return n, err
}

func (d *deadlineBodyWriter) finish() {
	rc := http.NewResponseController(d.ResponseWriter)
	_ = rc.SetWriteDeadline(time.Now().Add(d.stall))
	_ = rc.Flush()
	_ = rc.SetWriteDeadline(time.Time{})
}

func (s *Server) coldStream(w http.ResponseWriter, r *http.Request, blob AllowedBlob, channels []Channel) {
	ip := s.clientIP(r)
	release, retryAfter, reason := s.limiter.AcquireCold(ip)
	if release == nil {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		w.Header().Set("X-Penguin-Cache", "BYPASS")
		http.Error(w, reason, http.StatusTooManyRequests)
		return
	}
	defer release()

	// ONE absolute startup budget covering headers AND initial body progress across all fallback
	// candidates & redirects, safely below Caddy's 25s response_header_timeout and client's 30s stall window.
	startupBudget := s.cfg.UpstreamHeaderTimeout.Std()
	if startupBudget <= 0 {
		startupBudget = 15 * time.Second
	}
	startupDeadline := time.Now().Add(startupBudget)

	bufPtr := s.bufPool.Get().(*[]byte)
	defer s.bufPool.Put(bufPtr)
	buf := *bufPtr

	var (
		resp      *http.Response
		cancelReq context.CancelFunc
		firstN    int
		firstEOF  bool
		lastCode  = http.StatusBadGateway
	)
	for i, ch := range channels {
		remTotal := time.Until(startupDeadline)
		if remTotal <= 0 {
			break
		}
		candDeadline := startupDeadline
		if left := len(channels) - i; left > 1 {
			candDeadline = time.Now().Add(remTotal / time.Duration(left))
		}
		cand, cancel, err := s.upstream.Do(r.Context(), r.Method, ch.URL, candDeadline)
		if err != nil {
			s.logger.Warn("cold upstream fetch error", "pkg", blob.Name, "version", blob.Version, "channel", ch.Kind, "err", err)
			continue
		}
		if cand.StatusCode != http.StatusOK {
			if cand.StatusCode == http.StatusNotFound {
				lastCode = http.StatusNotFound
			}
			cancel()
			_ = cand.Body.Close()
			continue
		}
		if !hasNoTransferCompression(cand.Header) || cand.ContentLength <= 0 {
			cancel()
			_ = cand.Body.Close()
			continue
		}
		// For GET with ContentLength > 0, require the first body chunk BEFORE startupDeadline and
		// BEFORE committing 200 OK so stalled byte-0 origins can still fail over cleanly.
		var n int
		var gotEOF bool
		if r.Method == http.MethodGet && cand.ContentLength > 0 {
			rem := time.Until(candDeadline)
			if rem <= 0 {
				cancel()
				_ = cand.Body.Close()
				continue
			}
			t := time.AfterFunc(rem, cancel)
			var rerr error
			for n == 0 && rerr == nil {
				n, rerr = cand.Body.Read(buf)
			}
			t.Stop()
			if n == 0 || (rerr != nil && rerr != io.EOF) {
				s.logger.Warn("cold upstream first-byte stall/error", "pkg", blob.Name, "version", blob.Version, "channel", ch.Kind, "err", rerr)
				cancel()
				_ = cand.Body.Close()
				continue
			}
			gotEOF = rerr == io.EOF
		}
		resp, cancelReq, firstN, firstEOF = cand, cancel, n, gotEOF
		break
	}
	if resp == nil {
		if lastCode == http.StatusBadGateway {
			w.Header().Set("Retry-After", "5")
		}
		http.Error(w, "upstream unavailable", lastCode)
		return
	}
	defer func() {
		cancelReq()
		_ = resp.Body.Close()
	}()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.tgz"`, blob.Key))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Penguin-Cache", "MISS")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	w.Header().Del("Content-Encoding")
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		return
	}

	written, copyErr := s.copyColdWithDeadlines(r.Context(), w, resp.Body, cancelReq, buf, firstN, firstEOF, resp.ContentLength, blob.Integrity)
	if copyErr != nil || written != resp.ContentLength {
		if r.Context().Err() == nil {
			s.logger.Warn("cold stream aborted mid-body", "pkg", blob.Name, "version", blob.Version, "written", written, "expected", resp.ContentLength, "err", copyErr)
		}
		panic(http.ErrAbortHandler)
	}
}

// copyColdWithDeadlines streams in O(1) RAM with rolling read/write stall deadlines, periodic
// flushes, and incremental SHA-512 verification: it holds back the final 1 byte of the object
// until the full stream length and SHA-512 match expectedIntegrity, aborting 1 byte short on
// mismatch so a tampered upstream can never produce a complete 200 OK response.
func (s *Server) copyColdWithDeadlines(
	ctx context.Context,
	w http.ResponseWriter,
	body io.Reader,
	cancelUpstream context.CancelFunc,
	buf []byte,
	firstN int,
	firstEOF bool,
	expectedLen int64,
	expectedIntegrity string,
) (int64, error) {
	stall := s.stallDuration()
	rc := http.NewResponseController(w)
	h := sha512.New()

	var (
		total     int64
		readTotal int64
		hasHold   bool
		holdByte  byte
		lastFlush time.Time
	)

	writeRaw := func(p []byte, forceFlush bool) error {
		if len(p) == 0 {
			return nil
		}
		if err := s.limiter.WaitCold(ctx, len(p)); err != nil {
			return err
		}
		if err := rc.SetWriteDeadline(time.Now().Add(stall)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		nw, werr := w.Write(p)
		total += int64(nw)
		if werr != nil {
			return werr
		}
		now := time.Now()
		if forceFlush || lastFlush.IsZero() || now.Sub(lastFlush) >= time.Second {
			if ferr := rc.Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
				return ferr
			}
			lastFlush = now
		}
		return nil
	}

	// Process incoming chunk: hash all bytes, flush any previously held byte if more bytes
	// arrived, and always keep the very last byte buffered until EOF + SHA-512 verification.
	processChunk := func(p []byte, forceFlush bool) error {
		if len(p) == 0 {
			return nil
		}
		readTotal += int64(len(p))
		if readTotal > expectedLen {
			return fmt.Errorf("upstream exceeded declared Content-Length (%d > %d)", readTotal, expectedLen)
		}
		_, _ = h.Write(p)
		if hasHold {
			if err := writeRaw([]byte{holdByte}, false); err != nil {
				return err
			}
		}
		holdByte = p[len(p)-1]
		hasHold = true
		if len(p) > 1 {
			if err := writeRaw(p[:len(p)-1], forceFlush); err != nil {
				return err
			}
		}
		return nil
	}

	finishStream := func() (int64, error) {
		if readTotal != expectedLen || !hasHold {
			return total, fmt.Errorf("upstream truncated (%d != %d)", readTotal, expectedLen)
		}
		var sum [sha512.Size]byte
		h.Sum(sum[:0])
		if got := IntegrityFromDigest(sum); got != expectedIntegrity {
			return total, errors.New("cold stream sha512 mismatch; aborting before final byte")
		}
		if err := writeRaw([]byte{holdByte}, true); err != nil {
			return total, err
		}
		_ = rc.SetWriteDeadline(time.Time{})
		return total, nil
	}

	if firstN > 0 {
		if err := processChunk(buf[:firstN], true); err != nil {
			return total, err
		}
		if firstEOF {
			return finishStream()
		}
	}

	readTimer := time.AfterFunc(stall, cancelUpstream)
	defer readTimer.Stop()

	for {
		readTimer.Reset(stall)
		n, rerr := body.Read(buf)
		if n > 0 {
			readTimer.Stop()
			if err := processChunk(buf[:n], false); err != nil {
				return total, err
			}
		}
		if rerr == io.EOF {
			return finishStream()
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

func (s *Server) stallDuration() time.Duration {
	if d := s.cfg.StreamStallTimeout.Std(); d > 0 {
		return d
	}
	return 25 * time.Second
}

func hasNoTransferCompression(h http.Header) bool {
	for _, raw := range h.Values("Content-Encoding") {
		for _, tok := range strings.Split(raw, ",") {
			t := strings.TrimSpace(strings.ToLower(tok))
			if t != "" && t != "identity" {
				return false
			}
		}
	}
	return true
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
