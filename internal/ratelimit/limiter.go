package ratelimit

import (
	"container/list"
	"context"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"traffic-lens/internal/config"
)

// Options configures the per-client token bucket rate limiter.
type Options struct {
	Rate           float64
	Burst          int
	IdleTTL        time.Duration
	MaxBuckets     int
	TrustedProxies []string
	Clock          func() time.Time
}

type bucket struct {
	key        string
	tokens     float64
	lastRefill time.Time
	lastSeen   time.Time
	elem       *list.Element
}

// Limiter enforces per-client IP token-bucket rate limits with bounded memory
// (LRU eviction on MaxBuckets plus idle TTL cleanup).
type Limiter struct {
	rate           float64
	burst          int
	idleTTL        time.Duration
	maxBuckets     int
	trustedProxies []netip.Prefix
	clock          func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	order   *list.List // front = most recently seen, back = oldest idle
}

// NewLimiter constructs a Limiter from Options.
func NewLimiter(opts Options) (*Limiter, error) {
	rate := opts.Rate
	if rate <= 0 {
		rate = 100
	}
	burst := opts.Burst
	if burst < 1 {
		burst = 200
	}
	idleTTL := opts.IdleTTL
	if idleTTL <= 0 {
		idleTTL = 5 * time.Minute
	}
	maxBuckets := opts.MaxBuckets
	if maxBuckets < 1 {
		maxBuckets = 10000
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}

	prefixes := make([]netip.Prefix, 0, len(opts.TrustedProxies))
	for _, raw := range opts.TrustedProxies {
		p, err := config.ParseTrustedProxy(raw)
		if err != nil {
			return nil, err
		}
		prefixes = append(prefixes, p)
	}

	return &Limiter{
		rate:           rate,
		burst:          burst,
		idleTTL:        idleTTL,
		maxBuckets:     maxBuckets,
		trustedProxies: prefixes,
		clock:          clock,
		buckets:        make(map[string]*bucket),
		order:          list.New(),
	}, nil
}

// Allow checks whether the request's client IP has an available token. If rejected,
// it returns false along with the duration until the next token becomes available.
func (l *Limiter) Allow(r *http.Request) (bool, time.Duration, string) {
	clientIP := l.ClientIP(r)
	now := l.clock()

	l.mu.Lock()
	defer l.mu.Unlock()

	if b, ok := l.buckets[clientIP]; ok {
		elapsed := now.Sub(b.lastRefill).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(float64(l.burst), b.tokens+elapsed*l.rate)
			b.lastRefill = now
		}
		b.lastSeen = now
		l.order.MoveToFront(b.elem)

		if b.tokens >= 1.0 {
			b.tokens -= 1.0
			return true, 0, clientIP
		}
		needed := (1.0 - b.tokens) / l.rate
		retryAfter := time.Duration(math.Ceil(needed * float64(time.Second)))
		if retryAfter < time.Second {
			retryAfter = time.Second
		}
		return false, retryAfter, clientIP
	}

	if len(l.buckets) >= l.maxBuckets {
		l.evictOldestLocked()
	}

	b := &bucket{
		key:        clientIP,
		tokens:     float64(l.burst - 1),
		lastRefill: now,
		lastSeen:   now,
	}
	b.elem = l.order.PushFront(b)
	l.buckets[clientIP] = b
	return true, 0, clientIP
}

// ClientIP extracts the client IP from RemoteAddr, honoring X-Forwarded-For
// strictly when the immediate peer IP belongs to TrustedProxies.
func (l *Limiter) ClientIP(r *http.Request) string {
	remoteIP := parseRemoteIP(r.RemoteAddr)
	if !l.isTrusted(remoteIP) {
		if remoteIP.IsValid() {
			return remoteIP.String()
		}
		return r.RemoteAddr
	}

	xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For"))
	if xff == "" {
		return remoteIP.String()
	}

	parts := strings.Split(xff, ",")
	// Walk right-to-left skipping trusted proxies; return the rightmost untrusted IP.
	var firstValid netip.Addr
	for i := len(parts) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
		if err != nil {
			continue
		}
		addr = addr.Unmap()
		firstValid = addr
		if !l.isTrusted(addr) {
			return addr.String()
		}
	}
	if firstValid.IsValid() {
		return firstValid.String()
	}
	return remoteIP.String()
}

// BucketCount returns the current number of tracked client buckets.
func (l *Limiter) BucketCount() int {
	l.mu.Lock()
	n := len(l.buckets)
	l.mu.Unlock()
	return n
}

// EvictExpired removes all buckets idle longer than IdleTTL.
func (l *Limiter) EvictExpired() int {
	now := l.clock()
	evicted := 0

	l.mu.Lock()
	for {
		back := l.order.Back()
		if back == nil {
			break
		}
		b := back.Value.(*bucket)
		if now.Sub(b.lastSeen) <= l.idleTTL {
			break
		}
		l.order.Remove(back)
		delete(l.buckets, b.key)
		evicted++
	}
	l.mu.Unlock()
	return evicted
}

// Run periodically evicts expired idle buckets until ctx is canceled.
func (l *Limiter) Run(ctx context.Context) {
	interval := l.idleTTL / 4
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	if interval > time.Second {
		interval = time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.EvictExpired()
		}
	}
}

func (l *Limiter) evictOldestLocked() {
	back := l.order.Back()
	if back == nil {
		return
	}
	b := back.Value.(*bucket)
	l.order.Remove(back)
	delete(l.buckets, b.key)
}

func (l *Limiter) isTrusted(addr netip.Addr) bool {
	if !addr.IsValid() || len(l.trustedProxies) == 0 {
		return false
	}
	addr = addr.Unmap()
	for _, p := range l.trustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func parseRemoteIP(remoteAddr string) netip.Addr {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}
