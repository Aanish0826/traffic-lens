package balancer

import (
	"net/http"
	"sync/atomic"

	"traffic-lens/internal/pool"
)

// RoundRobin distributes requests sequentially across healthy backends.
type RoundRobin struct {
	registry *pool.Registry
	counter  atomic.Uint64
}

// NewRoundRobin constructs a RoundRobin strategy backed by registry.
func NewRoundRobin(registry *pool.Registry) *RoundRobin {
	return &RoundRobin{registry: registry}
}

// Next returns the next healthy backend in round-robin order.
func (r *RoundRobin) Next(_ *http.Request) (*pool.Backend, error) {
	healthy := r.registry.Healthy()
	if len(healthy) == 0 {
		return nil, ErrNoHealthyBackends
	}
	idx := r.counter.Add(1) - 1
	return healthy[idx%uint64(len(healthy))], nil
}
