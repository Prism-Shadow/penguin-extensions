package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type dailyEgressState struct {
	Date  string `json:"date"`
	Bytes int64  `json:"bytes"`
}

// ColdLimiter enforces global concurrency, per-IP concurrency, and daily cold egress limits.
type ColdLimiter struct {
	mu            sync.Mutex
	maxGlobal     int
	maxPerIP      int
	dailyLimit    int64
	statePath     string
	now           func() time.Time
	activeGlobal  int
	activeByIP    map[string]int
	day           string
	dailyBytes    int64
	unflushed     int64
	lastFlushedAt time.Time
}

// NewColdLimiter initializes a ColdLimiter, restoring persisted daily egress from statePath if present.
func NewColdLimiter(maxGlobal, maxPerIP int, dailyLimit int64, statePath string) *ColdLimiter {
	if maxGlobal < 1 {
		maxGlobal = 1
	}
	if maxPerIP < 1 {
		maxPerIP = 1
	}
	l := &ColdLimiter{
		maxGlobal:  maxGlobal,
		maxPerIP:   maxPerIP,
		dailyLimit: dailyLimit,
		statePath:  statePath,
		now:        func() time.Time { return time.Now().UTC() },
		activeByIP: make(map[string]int),
	}
	l.day = l.now().Format("2006-01-02")
	l.loadStateLocked()
	return l
}

func (l *ColdLimiter) loadStateLocked() {
	if l.statePath == "" {
		return
	}
	raw, err := os.ReadFile(l.statePath)
	if err != nil {
		return
	}
	var st dailyEgressState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	if st.Date == l.day && st.Bytes > 0 {
		l.dailyBytes = st.Bytes
	}
}

func (l *ColdLimiter) rollDayLocked() {
	today := l.now().Format("2006-01-02")
	if today != l.day {
		l.day = today
		l.dailyBytes = 0
		l.unflushed = 0
	}
}

func (l *ColdLimiter) flushStateLocked(force bool) {
	if l.statePath == "" {
		return
	}
	if !force && l.unflushed < 1024*1024 && time.Since(l.lastFlushedAt) < 5*time.Second {
		return
	}
	st := dailyEgressState{Date: l.day, Bytes: l.dailyBytes}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	dir := filepath.Dir(l.statePath)
	_ = os.MkdirAll(dir, 0o755)
	tmp := l.statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, l.statePath); err == nil {
		l.unflushed = 0
		l.lastFlushedAt = time.Now()
	}
}

// Acquire tries to reserve a cold-stream slot for clientIP.
// Returns (releaseFunc, 0, 0, "") on success, or (nil, httpStatus, retryAfterSec, reason) on rejection.
func (l *ColdLimiter) Acquire(clientIP string) (func(), int, int, string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.rollDayLocked()
	if l.dailyLimit > 0 && l.dailyBytes >= l.dailyLimit {
		return nil, http.StatusServiceUnavailable, 3600, "daily cold egress budget exhausted"
	}
	if l.activeGlobal >= l.maxGlobal {
		return nil, http.StatusTooManyRequests, 5, "global cold stream concurrency limit reached"
	}
	if l.activeByIP[clientIP] >= l.maxPerIP {
		return nil, http.StatusTooManyRequests, 5, "per-IP cold stream concurrency limit reached"
	}

	l.activeGlobal++
	l.activeByIP[clientIP]++
	released := false
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if released {
			return
		}
		released = true
		l.activeGlobal--
		if l.activeByIP[clientIP] <= 1 {
			delete(l.activeByIP, clientIP)
		} else {
			l.activeByIP[clientIP]--
		}
		l.flushStateLocked(true)
	}, 0, 0, ""
}

// AddBytes records streamed bytes toward the daily cold egress budget.
func (l *ColdLimiter) AddBytes(n int64) {
	if n <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDayLocked()
	l.dailyBytes += n
	l.unflushed += n
	l.flushStateLocked(false)
}

// Stats returns a point-in-time snapshot of active streams and daily cold bytes.
func (l *ColdLimiter) Stats() (active int, dailyBytes int64, dailyLimit int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollDayLocked()
	return l.activeGlobal, l.dailyBytes, l.dailyLimit
}

// PacedReader wraps an io.Reader with a smooth token-bucket byte-rate cap and byte accounting.
// When rateBytesPerSec <= 0, no pacing is applied (only byte accounting).
type PacedReader struct {
	ctx       context.Context
	r         io.Reader
	rate      float64
	burst     float64
	tokens    float64
	last      time.Time
	onBytes   func(int64)
}

// NewPacedReader creates a context-aware token-bucket paced reader.
func NewPacedReader(ctx context.Context, r io.Reader, rateBytesPerSec int64, onBytes func(int64)) *PacedReader {
	var rate, burst float64
	if rateBytesPerSec > 0 {
		rate = float64(rateBytesPerSec)
		burst = rate / 4
		if burst < 64*1024 {
			burst = 64 * 1024
		}
		if burst > 256*1024 {
			burst = 256 * 1024
		}
	}
	return &PacedReader{
		ctx:     ctx,
		r:       r,
		rate:    rate,
		burst:   burst,
		tokens:  burst,
		last:    time.Now(),
		onBytes: onBytes,
	}
}

func (p *PacedReader) Read(buf []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.r.Read(buf)
	if n > 0 {
		if p.onBytes != nil {
			p.onBytes(int64(n))
		}
		if p.rate > 0 {
			if waitErr := p.consume(float64(n)); waitErr != nil {
				return n, waitErr
			}
		}
	}
	return n, err
}

func (p *PacedReader) consume(amount float64) error {
	now := time.Now()
	elapsed := now.Sub(p.last).Seconds()
	p.last = now
	if elapsed > 0 {
		p.tokens += elapsed * p.rate
		if p.tokens > p.burst {
			p.tokens = p.burst
		}
	}
	p.tokens -= amount
	if p.tokens >= 0 {
		return nil
	}
	waitSec := (-p.tokens) / p.rate
	waitDur := time.Duration(waitSec * float64(time.Second))
	if waitDur <= 0 {
		return nil
	}
	timer := time.NewTimer(waitDur)
	defer timer.Stop()
	select {
	case <-p.ctx.Done():
		return p.ctx.Err()
	case <-timer.C:
		p.tokens = 0
		p.last = time.Now()
		return nil
	}
}
