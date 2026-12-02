package health

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"traffic-lens/internal/pool"
)

// StateChangeFunc is invoked whenever a health checker transitions a backend's state.
type StateChangeFunc func(backendID string, from, to pool.State)

// ActiveOptions configures periodic active HTTP health probing.
type ActiveOptions struct {
	Path               string
	Interval           time.Duration
	Timeout            time.Duration
	UnhealthyThreshold int
	HealthyThreshold   int
	Client             *http.Client
	OnStateChange      StateChangeFunc
}

type activeCounts struct {
	successes int
	failures  int
}

// ActiveChecker periodically probes backends over HTTP and updates their health state
// when consecutive failures or successes cross configured thresholds.
type ActiveChecker struct {
	registry           *pool.Registry
	path               string
	interval           time.Duration
	timeout            time.Duration
	unhealthyThreshold int
	healthyThreshold   int
	client             *http.Client
	onStateChange      StateChangeFunc

	mu     sync.Mutex
	counts map[string]*activeCounts
}

// NewActiveChecker constructs an ActiveChecker for the given pool registry.
func NewActiveChecker(registry *pool.Registry, opts ActiveOptions) *ActiveChecker {
	path := opts.Path
	if path == "" {
		path = "/health"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	unhealthyThreshold := opts.UnhealthyThreshold
	if unhealthyThreshold < 1 {
		unhealthyThreshold = 3
	}
	healthyThreshold := opts.HealthyThreshold
	if healthyThreshold < 1 {
		healthyThreshold = 2
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: timeout}
	}

	return &ActiveChecker{
		registry:           registry,
		path:               path,
		interval:           interval,
		timeout:            timeout,
		unhealthyThreshold: unhealthyThreshold,
		healthyThreshold:   healthyThreshold,
		client:             client,
		onStateChange:      opts.OnStateChange,
		counts:             make(map[string]*activeCounts),
	}
}

// Run starts the periodic probe loop and blocks until ctx is canceled.
func (a *ActiveChecker) Run(ctx context.Context) {
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.ProbeOnce(ctx)
		}
	}
}

// ProbeOnce runs a single concurrent probe sweep across all non-draining backends.
func (a *ActiveChecker) ProbeOnce(ctx context.Context) {
	backends := a.registry.All()
	activeIDs := make(map[string]struct{}, len(backends))

	var wg sync.WaitGroup
	for _, b := range backends {
		activeIDs[b.ID()] = struct{}{}
		st := b.State()
		if st == pool.StateDraining || st == pool.StateDrained {
			a.resetCounts(b.ID())
			continue
		}
		wg.Add(1)
		go func(backend *pool.Backend) {
			defer wg.Done()
			ok := a.probeBackend(ctx, backend)
			a.recordResult(backend, ok)
		}(b)
	}
	wg.Wait()

	a.mu.Lock()
	for id := range a.counts {
		if _, ok := activeIDs[id]; !ok {
			delete(a.counts, id)
		}
	}
	a.mu.Unlock()
}

func (a *ActiveChecker) probeBackend(ctx context.Context, b *pool.Backend) bool {
	probeCtx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	target := b.URL()
	target.Path = strings.TrimRight(target.Path, "/") + a.path
	target.RawQuery = ""

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, target.String(), nil)
	if err != nil {
		return false
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	return resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
}

func (a *ActiveChecker) resetCounts(id string) {
	a.mu.Lock()
	delete(a.counts, id)
	a.mu.Unlock()
}

func (a *ActiveChecker) recordResult(b *pool.Backend, ok bool) {
	var transition *[2]pool.State

	a.mu.Lock()
	c, exists := a.counts[b.ID()]
	if !exists {
		c = &activeCounts{}
		a.counts[b.ID()] = c
	}

	cur := b.State()
	if cur == pool.StateDraining || cur == pool.StateDrained {
		a.mu.Unlock()
		return
	}

	if ok {
		c.failures = 0
		c.successes++
		if cur == pool.StateDown && c.successes >= a.healthyThreshold {
			transition = &[2]pool.State{cur, pool.StateHealthy}
			c.successes = 0
		}
	} else {
		c.successes = 0
		c.failures++
		if cur == pool.StateHealthy && c.failures >= a.unhealthyThreshold {
			transition = &[2]pool.State{cur, pool.StateDown}
			c.failures = 0
		}
	}
	a.mu.Unlock()

	if transition != nil {
		if err := b.SetState(transition[1]); err == nil && a.onStateChange != nil {
			a.onStateChange(b.ID(), transition[0], transition[1])
		}
	}
}
