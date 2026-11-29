package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// FetchableURL enforces PenguinHarness's upstream transport safety rule:
// https everywhere, or http only on loopback when allowLoopbackHTTP is true, never with credentials.
func FetchableURL(raw string, allowLoopbackHTTP bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid url %q: %w", raw, err)
	}
	if u.User != nil {
		return nil, fmt.Errorf("upstream url must not carry credentials")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("upstream url missing host")
	}
	switch u.Scheme {
	case "https":
		return u, nil
	case "http":
		if allowLoopbackHTTP && isLoopbackHost(u.Hostname()) {
			return u, nil
		}
		return nil, fmt.Errorf("refusing non-https upstream url %q", raw)
	default:
		return nil, fmt.Errorf("unsupported upstream scheme %q", u.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// UpstreamClient follows redirects manually with strict HTTPS enforcement and zero automatic decompression.
type UpstreamClient struct {
	HTTP              *http.Client
	MaxRedirects      int
	AllowLoopbackHTTP bool
	UserAgent         string
}

// NewUpstreamClient creates a streaming-safe HTTP client with DisableCompression=true and manual redirects.
func NewUpstreamClient(headerTimeout time.Duration, maxRedirects int, allowLoopback bool, userAgent string) *UpstreamClient {
	if headerTimeout <= 0 {
		headerTimeout = 30 * time.Second
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		// CRITICAL: never negotiate gzip/br or transparently gunzip; preserve raw bytes & exact Content-Length.
		DisableCompression: true,
	}
	return &UpstreamClient{
		HTTP: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		MaxRedirects:      maxRedirects,
		AllowLoopbackHTTP: allowLoopback,
		UserAgent:         userAgent,
	}
}

// Do executes method against rawURL, resolving redirects server-side up to MaxRedirects hops.
// The caller owns resp.Body and must close it when err == nil.
func (c *UpstreamClient) Do(ctx context.Context, method, rawURL string) (*http.Response, error) {
	return c.DoWithHeaders(ctx, method, rawURL, nil)
}

// DoWithHeaders is like Do, forwarding extra request headers on the initial hop (e.g. If-None-Match).
func (c *UpstreamClient) DoWithHeaders(ctx context.Context, method, rawURL string, headers map[string]string) (*http.Response, error) {
	at := rawURL
	for hop := 0; ; hop++ {
		curURL, err := FetchableURL(at, c.AllowLoopbackHTTP)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, curURL.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("build upstream request: %w", err)
		}
		req.Header.Set("Accept-Encoding", "identity")
		if c.UserAgent != "" {
			req.Header.Set("User-Agent", c.UserAgent)
		}
		if hop == 0 {
			for k, v := range headers {
				req.Header.Set(k, v)
			}
		}

		resp, err := c.HTTP.Do(req)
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

			if hop >= c.MaxRedirects {
				return nil, fmt.Errorf("upstream exceeded max redirects (%d)", c.MaxRedirects)
			}
			nextRef, err := url.Parse(loc)
			if err != nil {
				return nil, fmt.Errorf("invalid redirect location %q: %w", loc, err)
			}
			nextURL := curURL.ResolveReference(nextRef)
			if curURL.Scheme == "https" && nextURL.Scheme != "https" {
				return nil, errors.New("refusing https to non-https redirect downgrade")
			}
			at = nextURL.String()
			continue
		}
		return resp, nil
	}
}
