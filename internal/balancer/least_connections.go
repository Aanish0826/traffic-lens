package balancer

import (
	"net/http"
	"sync/atomic"

	"traffic-lens/internal/pool"
)

// LeastConnections selects the healthy backend with the fewest active in-flight
// connections, using an atomic rotating offset to break ties evenly.
type LeastConnections struct {
	registry *pool.Registry
	offset   atomic.Uint64
}

// NewLeastConnections constructs a LeastConnections strategy backed by registry.
func NewLeastConnections(registry *pool.Registry) *LeastConnections {
	return &LeastConnections{registry: registry}
}

// Next returns the healthy backend with the minimum ActiveConns count.
func (l *LeastConnections) Next(_ *http.Request) (*pool.Backend, error) {
	healthy := l.registry.Healthy()
	n := len(healthy)
	if n == 0 {
		return nil, ErrNoHealthyBackends
	}

	start := int((l.offset.Add(1) - 1) % uint64(n))
	best := healthy[start]
	bestConns := best.ActiveConns()

	for i := 1; i < n; i++ {
		cand := healthy[(start+i)%n]
		conns := cand.ActiveConns()
		if conns < bestConns {
			best = cand
			bestConns = conns
		}
	}
	return best, nil
}
