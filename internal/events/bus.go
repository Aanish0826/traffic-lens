package events

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"traffic-lens/internal/pool"
)

const (
	TypeRequest      = "request"
	TypeBackendState = "backend_state"
	TypeSnapshot     = "snapshot"
	TypeAlgorithm    = "algorithm"
	TypeRateLimited  = "rate_limited"
)

// BackendTelemetry summarizes live backend stats for dashboard snapshots.
// URL is omitted unless explicitly populated for an authenticated admin caller.
type BackendTelemetry struct {
	ID            string     `json:"id"`
	URL           string     `json:"url,omitempty"`
	Weight        int        `json:"weight"`
	State         pool.State `json:"state"`
	ActiveConns   int64      `json:"active_conns"`
	RPS           float64    `json:"rps"`
	AvgLatencyMs  float64    `json:"avg_latency_ms"`
	P50LatencyMs  float64    `json:"p50_latency_ms"`
	P95LatencyMs  float64    `json:"p95_latency_ms"`
	TotalRequests int64      `json:"total_requests"`
}

// Event represents a telemetry event published on the event bus.
type Event struct {
	Type              string             `json:"type"`
	Timestamp         time.Time          `json:"timestamp"`
	ClientKey         string             `json:"client_key,omitempty"`
	BackendID         string             `json:"backend_id,omitempty"`
	LatencyMs         float64            `json:"latency_ms,omitempty"`
	Status            int                `json:"status,omitempty"`
	Algorithm         string             `json:"algorithm,omitempty"`
	FromState         pool.State         `json:"from_state,omitempty"`
	ToState           pool.State         `json:"to_state,omitempty"`
	DroppedEvents     uint64             `json:"dropped_events,omitempty"`
	RejectedNoHealthy uint64             `json:"rejected_no_healthy,omitempty"`
	RateLimited       uint64             `json:"rate_limited,omitempty"`
	DroppedTotal      uint64             `json:"dropped_total,omitempty"`
	Backends          []BackendTelemetry `json:"backends,omitempty"`
}

type subscriber struct {
	id uint64
	ch chan Event
}

// Bus is a bounded, non-blocking pub/sub event bus designed to protect the proxy
// hot path from slow consumers.
type Bus struct {
	in          chan Event
	subBufSize  int
	dropped     atomic.Uint64
	subDropped  atomic.Uint64
	nextSubID   atomic.Uint64
	mu          sync.RWMutex
	subscribers map[uint64]subscriber
	done        chan struct{}
	doneOnce    sync.Once
}

// NewBus creates an event Bus with the given ingress buffer and per-subscriber buffer sizes.
func NewBus(ingressBufSize, subscriberBufSize int) *Bus {
	if ingressBufSize <= 0 {
		ingressBufSize = 1024
	}
	if subscriberBufSize <= 0 {
		subscriberBufSize = 256
	}
	return &Bus{
		in:          make(chan Event, ingressBufSize),
		subBufSize:  subscriberBufSize,
		subscribers: make(map[uint64]subscriber),
		done:        make(chan struct{}),
	}
}

// Publish enqueues an event without blocking. If the ingress buffer is full,
// the event is dropped and counted.
func (b *Bus) Publish(ev Event) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	select {
	case b.in <- ev:
	default:
		b.dropped.Add(1)
	}
}

// Subscribe registers a bounded subscriber channel and returns an unsubscribe function.
func (b *Bus) Subscribe() (<-chan Event, func()) {
	id := b.nextSubID.Add(1)
	ch := make(chan Event, b.subBufSize)

	b.mu.Lock()
	b.subscribers[id] = subscriber{id: id, ch: ch}
	b.mu.Unlock()

	unsub := func() {
		b.mu.Lock()
		if sub, ok := b.subscribers[id]; ok {
			delete(b.subscribers, id)
			close(sub.ch)
		}
		b.mu.Unlock()
	}
	return ch, unsub
}

// Dropped returns the total number of events dropped at ingress or subscriber queues.
func (b *Bus) Dropped() uint64 {
	return b.dropped.Load() + b.subDropped.Load()
}

// Run fans out published events to all active subscribers until ctx is canceled,
// then flushes remaining buffered ingress events before returning.
func (b *Bus) Run(ctx context.Context) {
	defer b.doneOnce.Do(func() { close(b.done) })

	for {
		select {
		case <-ctx.Done():
			b.drainRemaining()
			return
		case ev := <-b.in:
			b.dispatch(ev)
		}
	}
}

// WaitFlush waits until Run finishes flushing buffered events or ctx expires.
func (b *Bus) WaitFlush(ctx context.Context) {
	select {
	case <-b.done:
	case <-ctx.Done():
	}
}

func (b *Bus) drainRemaining() {
	for {
		select {
		case ev := <-b.in:
			b.dispatch(ev)
		default:
			return
		}
	}
}

func (b *Bus) dispatch(ev Event) {
	b.mu.RLock()
	for _, sub := range b.subscribers {
		select {
		case sub.ch <- ev:
		default:
			b.subDropped.Add(1)
		}
	}
	b.mu.RUnlock()
}
