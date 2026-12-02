package pool

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// State represents the operational health state of a backend.
type State string

const (
	StateHealthy  State = "healthy"
	StateDraining State = "draining"
	StateDrained  State = "drained"
	StateDown     State = "down"
)

const defaultLatencyWindowSize = 256

var (
	ErrInvalidBackend   = errors.New("invalid backend")
	ErrDuplicateBackend = errors.New("duplicate backend id")
	ErrBackendNotFound  = errors.New("backend not found")
	ErrInvalidState     = errors.New("invalid backend state")
)

// Valid reports whether s is a recognized backend state.
func (s State) Valid() bool {
	switch s {
	case StateHealthy, StateDraining, StateDrained, StateDown:
		return true
	default:
		return false
	}
}

// LatencyStats summarizes rolling request latency for a backend.
type LatencyStats struct {
	Count int64
	Avg   time.Duration
	P50   time.Duration
	P95   time.Duration
}

type latencyTracker struct {
	mu      sync.Mutex
	samples []time.Duration
	next    int
	full    bool
	total   int64
}

func newLatencyTracker(capacity int) *latencyTracker {
	if capacity <= 0 {
		capacity = defaultLatencyWindowSize
	}
	return &latencyTracker{
		samples: make([]time.Duration, capacity),
	}
}

func (l *latencyTracker) record(d time.Duration) {
	if d < 0 {
		d = 0
	}
	l.mu.Lock()
	l.samples[l.next] = d
	l.next = (l.next + 1) % len(l.samples)
	if l.next == 0 {
		l.full = true
	}
	l.total++
	l.mu.Unlock()
}

func (l *latencyTracker) stats() LatencyStats {
	l.mu.Lock()
	n := l.next
	if l.full {
		n = len(l.samples)
	}
	total := l.total
	if n == 0 {
		l.mu.Unlock()
		return LatencyStats{Count: total}
	}
	copied := make([]time.Duration, n)
	copy(copied, l.samples[:n])
	l.mu.Unlock()

	var sum time.Duration
	for _, d := range copied {
		sum += d
	}
	slices.Sort(copied)

	return LatencyStats{
		Count: total,
		Avg:   sum / time.Duration(n),
		P50:   percentile(copied, 0.50),
		P95:   percentile(copied, 0.95),
	}
}

const rpsWindowSeconds = 5

type rpsBucket struct {
	sec   int64
	count int64
}

type rpsTracker struct {
	mu       sync.Mutex
	firstSec int64
	buckets  [rpsWindowSeconds]rpsBucket
}

func (r *rpsTracker) record(now time.Time) {
	sec := now.Unix()
	idx := int(sec % rpsWindowSeconds)
	if idx < 0 {
		idx += rpsWindowSeconds
	}

	r.mu.Lock()
	if r.firstSec == 0 {
		r.firstSec = sec
	}
	if r.buckets[idx].sec != sec {
		r.buckets[idx] = rpsBucket{sec: sec, count: 0}
	}
	r.buckets[idx].count++
	r.mu.Unlock()
}

func (r *rpsTracker) rps(now time.Time) float64 {
	sec := now.Unix()
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.firstSec == 0 {
		return 0
	}

	var total int64
	for _, b := range r.buckets {
		if b.sec > 0 && sec-b.sec >= 0 && sec-b.sec < rpsWindowSeconds {
			total += b.count
		}
	}

	elapsed := sec - r.firstSec + 1
	if elapsed < 1 {
		elapsed = 1
	}
	if elapsed > rpsWindowSeconds {
		elapsed = rpsWindowSeconds
	}
	return float64(total) / float64(elapsed)
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// Backend represents a single upstream target in the pool.
type Backend struct {
	id          string
	url         *url.URL
	mu          sync.RWMutex
	weight      int
	state       State
	activeConns atomic.Int64
	latencies   *latencyTracker
	rps         *rpsTracker
}

// BackendSnapshot is an immutable point-in-time view of a Backend.
type BackendSnapshot struct {
	ID          string
	URL         string
	Weight      int
	State       State
	ActiveConns int64
	RPS         float64
	Latency     LatencyStats
}

// NewBackend creates a healthy Backend with the given ID, target URL, and weight.
func NewBackend(id string, target *url.URL, weight int) (*Backend, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: id must not be empty", ErrInvalidBackend)
	}
	if target == nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return nil, fmt.Errorf("%w: valid http/https target URL required", ErrInvalidBackend)
	}
	if weight < 1 {
		return nil, fmt.Errorf("%w: weight must be >= 1", ErrInvalidBackend)
	}
	cloned := *target
	return &Backend{
		id:        id,
		url:       &cloned,
		weight:    weight,
		state:     StateHealthy,
		latencies: newLatencyTracker(defaultLatencyWindowSize),
		rps:       &rpsTracker{},
	}, nil
}

// ID returns the backend's unique identifier.
func (b *Backend) ID() string {
	return b.id
}

// URL returns a copy of the backend's target URL.
func (b *Backend) URL() *url.URL {
	cloned := *b.url
	return &cloned
}

// Weight returns the backend's configured routing weight.
func (b *Backend) Weight() int {
	b.mu.RLock()
	w := b.weight
	b.mu.RUnlock()
	return w
}

// SetWeight updates the backend's weight.
func (b *Backend) SetWeight(w int) error {
	if w < 1 {
		return fmt.Errorf("%w: weight must be >= 1", ErrInvalidBackend)
	}
	b.mu.Lock()
	b.weight = w
	b.mu.Unlock()
	return nil
}

// State returns the backend's current health state.
func (b *Backend) State() State {
	b.mu.RLock()
	s := b.state
	b.mu.RUnlock()
	return s
}

// SetState updates the backend's health state.
func (b *Backend) SetState(s State) error {
	if !s.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidState, s)
	}
	b.mu.Lock()
	b.state = s
	b.mu.Unlock()
	return nil
}

// IsHealthy reports whether the backend is eligible to receive new requests.
func (b *Backend) IsHealthy() bool {
	return b.State() == StateHealthy
}

// ActiveConns returns the current number of in-flight requests to this backend.
func (b *Backend) ActiveConns() int64 {
	return b.activeConns.Load()
}

// IncActiveConns increments and returns the active connection count.
func (b *Backend) IncActiveConns() int64 {
	return b.activeConns.Add(1)
}

// DecActiveConns decrements and returns the active connection count.
func (b *Backend) DecActiveConns() int64 {
	return b.activeConns.Add(-1)
}

// RecordLatency records a completed request duration in the rolling window.
func (b *Backend) RecordLatency(d time.Duration) {
	b.latencies.record(d)
}

// RecordRequest records a completed request timestamp for RPS estimation.
func (b *Backend) RecordRequest() {
	b.rps.record(time.Now())
}

// RPS returns the sliding-window requests per second handled by this backend.
func (b *Backend) RPS() float64 {
	return b.rps.rps(time.Now())
}

// LatencyStats returns rolling latency statistics for this backend.
func (b *Backend) LatencyStats() LatencyStats {
	return b.latencies.stats()
}

// Snapshot returns a point-in-time copy of the backend's metadata and metrics.
func (b *Backend) Snapshot() BackendSnapshot {
	b.mu.RLock()
	weight := b.weight
	state := b.state
	b.mu.RUnlock()

	return BackendSnapshot{
		ID:          b.id,
		URL:         b.url.String(),
		Weight:      weight,
		State:       state,
		ActiveConns: b.activeConns.Load(),
		RPS:         b.rps.rps(time.Now()),
		Latency:     b.latencies.stats(),
	}
}

// Registry is a thread-safe collection of backends preserving registration order.
type Registry struct {
	mu       sync.RWMutex
	backends []*Backend
	byID     map[string]*Backend
}

// NewRegistry creates a Registry initialized with the provided backends.
func NewRegistry(backends ...*Backend) (*Registry, error) {
	r := &Registry{
		backends: make([]*Backend, 0, len(backends)),
		byID:     make(map[string]*Backend, len(backends)),
	}
	for _, b := range backends {
		if err := r.Add(b); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Add registers a backend in the pool.
func (r *Registry) Add(b *Backend) error {
	if b == nil {
		return fmt.Errorf("%w: backend is nil", ErrInvalidBackend)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byID[b.id]; exists {
		return fmt.Errorf("%w: %q", ErrDuplicateBackend, b.id)
	}
	r.backends = append(r.backends, b)
	r.byID[b.id] = b
	return nil
}

// Remove deletes a backend from the pool by ID.
func (r *Registry) Remove(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byID[id]; !exists {
		return fmt.Errorf("%w: %q", ErrBackendNotFound, id)
	}
	delete(r.byID, id)
	for i, b := range r.backends {
		if b.id == id {
			r.backends = append(r.backends[:i], r.backends[i+1:]...)
			break
		}
	}
	return nil
}

// Get retrieves a backend by ID.
func (r *Registry) Get(id string) (*Backend, bool) {
	r.mu.RLock()
	b, ok := r.byID[id]
	r.mu.RUnlock()
	return b, ok
}

// All returns a snapshot slice of all registered backends.
func (r *Registry) All() []*Backend {
	r.mu.RLock()
	out := make([]*Backend, len(r.backends))
	copy(out, r.backends)
	r.mu.RUnlock()
	return out
}

// Healthy returns a snapshot slice of all currently healthy backends.
func (r *Registry) Healthy() []*Backend {
	r.mu.RLock()
	out := make([]*Backend, 0, len(r.backends))
	for _, b := range r.backends {
		if b.IsHealthy() {
			out = append(out, b)
		}
	}
	r.mu.RUnlock()
	return out
}

// Snapshots returns point-in-time snapshots of all registered backends.
func (r *Registry) Snapshots() []BackendSnapshot {
	all := r.All()
	out := make([]BackendSnapshot, len(all))
	for i, b := range all {
		out[i] = b.Snapshot()
	}
	return out
}
