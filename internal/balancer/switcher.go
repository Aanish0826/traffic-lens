package balancer

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"traffic-lens/internal/pool"
)

// Switcher wraps a Strategy and allows atomic runtime switching between algorithms.
type Switcher struct {
	mu       sync.RWMutex
	active   atomic.Pointer[strategyHolder]
	registry *pool.Registry
	chCfg    ConsistentHashConfig
	cache    map[string]Strategy
}

type strategyHolder struct {
	name     string
	strategy Strategy
}

// NewSwitcher constructs a Switcher initialized with initialAlgorithm.
func NewSwitcher(registry *pool.Registry, initialAlgorithm string, chCfg ConsistentHashConfig) (*Switcher, error) {
	s := &Switcher{
		registry: registry,
		chCfg:    chCfg,
		cache:    make(map[string]Strategy),
	}
	if err := s.SetAlgorithm(initialAlgorithm); err != nil {
		return nil, err
	}
	return s, nil
}

// Next delegates backend selection to the currently active Strategy.
func (s *Switcher) Next(req *http.Request) (*pool.Backend, error) {
	holder := s.active.Load()
	if holder == nil || holder.strategy == nil {
		return nil, ErrNoHealthyBackends
	}
	return holder.strategy.Next(req)
}

// Algorithm returns the name of the currently active balancing algorithm.
func (s *Switcher) Algorithm() string {
	holder := s.active.Load()
	if holder == nil {
		return ""
	}
	return holder.name
}

// SetAlgorithm switches the active balancing algorithm at runtime.
func (s *Switcher) SetAlgorithm(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	strat, ok := s.cache[name]
	if !ok {
		var err error
		strat, err = buildStrategy(name, s.registry, s.chCfg)
		if err != nil {
			return err
		}
		s.cache[name] = strat
	}
	s.active.Store(&strategyHolder{name: name, strategy: strat})
	return nil
}

func buildStrategy(name string, registry *pool.Registry, chCfg ConsistentHashConfig) (Strategy, error) {
	switch name {
	case "round_robin":
		return NewRoundRobin(registry), nil
	case "weighted_round_robin":
		return NewWeightedRoundRobin(registry), nil
	case "least_connections":
		return NewLeastConnections(registry), nil
	case "consistent_hash":
		return NewConsistentHash(registry, chCfg), nil
	default:
		return nil, fmt.Errorf("unsupported algorithm %q", name)
	}
}
