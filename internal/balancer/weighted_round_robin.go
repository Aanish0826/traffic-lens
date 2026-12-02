package balancer

import (
	"net/http"
	"sync"

	"traffic-lens/internal/pool"
)

// WeightedRoundRobin implements Nginx-style smooth weighted round-robin
// selection across healthy backends.
type WeightedRoundRobin struct {
	registry *pool.Registry
	mu       sync.Mutex
	current  map[string]int64
}

// NewWeightedRoundRobin constructs a WeightedRoundRobin strategy backed by registry.
func NewWeightedRoundRobin(registry *pool.Registry) *WeightedRoundRobin {
	return &WeightedRoundRobin{
		registry: registry,
		current:  make(map[string]int64),
	}
}

// Next selects the next healthy backend using smooth weighted round-robin.
func (w *WeightedRoundRobin) Next(_ *http.Request) (*pool.Backend, error) {
	healthy := w.registry.Healthy()
	if len(healthy) == 0 {
		w.mu.Lock()
		clear(w.current)
		w.mu.Unlock()
		return nil, ErrNoHealthyBackends
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	activeIDs := make(map[string]struct{}, len(healthy))
	for _, b := range healthy {
		activeIDs[b.ID()] = struct{}{}
	}
	for id := range w.current {
		if _, ok := activeIDs[id]; !ok {
			delete(w.current, id)
		}
	}

	var (
		best       *pool.Backend
		bestWeight int64
		total      int64
	)

	for _, b := range healthy {
		eff := int64(b.Weight())
		if eff < 1 {
			eff = 1
		}
		cw := w.current[b.ID()] + eff
		w.current[b.ID()] = cw
		total += eff

		if best == nil || cw > bestWeight {
			best = b
			bestWeight = cw
		}
	}

	w.current[best.ID()] -= total
	return best, nil
}
