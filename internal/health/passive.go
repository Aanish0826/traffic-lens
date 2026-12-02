package health

import (
	"context"
	"sync"
	"time"

	"traffic-lens/internal/pool"
)

// PassiveOptions configures failure-based passive ejection and cooldown recovery.
type PassiveOptions struct {
	MaxFailures   int
	Cooldown      time.Duration
	Clock         func() time.Time
	OnStateChange StateChangeFunc
}

type passiveEntry struct {
	failures   int
	ejected    bool
	ejectUntil time.Time
}

// PassiveChecker tracks consecutive proxy failures per backend, ejecting unhealthy
// backends and restoring them after a cooldown period.
type PassiveChecker struct {
	registry      *pool.Registry
	maxFailures   int
	cooldown      time.Duration
	clock         func() time.Time
	onStateChange StateChangeFunc

	mu      sync.Mutex
	entries map[string]*passiveEntry
}

// NewPassiveChecker constructs a PassiveChecker for the given pool registry.
func NewPassiveChecker(registry *pool.Registry, opts PassiveOptions) *PassiveChecker {
	maxFailures := opts.MaxFailures
	if maxFailures < 1 {
		maxFailures = 3
	}
	cooldown := opts.Cooldown
	if cooldown <= 0 {
		cooldown = 10 * time.Second
	}
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	return &PassiveChecker{
		registry:      registry,
		maxFailures:   maxFailures,
		cooldown:      cooldown,
		clock:         clock,
		onStateChange: opts.OnStateChange,
		entries:       make(map[string]*passiveEntry),
	}
}

// RecordSuccess resets the consecutive failure counter for backend b.
func (p *PassiveChecker) RecordSuccess(b *pool.Backend) {
	if b == nil {
		return
	}
	p.mu.Lock()
	if ent, ok := p.entries[b.ID()]; ok {
		ent.failures = 0
		ent.ejected = false
		ent.ejectUntil = time.Time{}
	}
	p.mu.Unlock()
}

// RecordFailure increments consecutive proxy failures for backend b and ejects it
// to StateDown once MaxFailures is reached.
func (p *PassiveChecker) RecordFailure(b *pool.Backend) {
	if b == nil {
		return
	}

	var ejected bool
	p.mu.Lock()
	if b.State() != pool.StateHealthy {
		p.mu.Unlock()
		return
	}
	ent, ok := p.entries[b.ID()]
	if !ok {
		ent = &passiveEntry{}
		p.entries[b.ID()] = ent
	}
	ent.failures++
	if ent.failures >= p.maxFailures {
		ent.ejected = true
		ent.ejectUntil = p.clock().Add(p.cooldown)
		ejected = true
	}
	p.mu.Unlock()

	if ejected {
		if err := b.SetState(pool.StateDown); err == nil && p.onStateChange != nil {
			p.onStateChange(b.ID(), pool.StateHealthy, pool.StateDown)
		}
	}
}

// RecoverDue transitions any passively ejected backends whose cooldown has elapsed
// back to StateHealthy (half-open: a single immediate failure re-ejects, while a
// success clears the failure count).
func (p *PassiveChecker) RecoverDue() {
	now := p.clock()
	type recovery struct {
		backend *pool.Backend
	}
	var toRecover []recovery

	p.mu.Lock()
	for id, ent := range p.entries {
		if !ent.ejected || now.Before(ent.ejectUntil) {
			continue
		}
		b, ok := p.registry.Get(id)
		if !ok {
			delete(p.entries, id)
			continue
		}
		ent.ejected = false
		ent.ejectUntil = time.Time{}
		if b.State() == pool.StateDown {
			ent.failures = p.maxFailures - 1
			toRecover = append(toRecover, recovery{backend: b})
		} else {
			ent.failures = 0
		}
	}
	p.mu.Unlock()

	for _, r := range toRecover {
		if err := r.backend.SetState(pool.StateHealthy); err == nil && p.onStateChange != nil {
			p.onStateChange(r.backend.ID(), pool.StateDown, pool.StateHealthy)
		}
	}
}

// Run periodically checks for cooldown expirations until ctx is canceled.
func (p *PassiveChecker) Run(ctx context.Context) {
	tickInterval := p.cooldown / 4
	if tickInterval < 10*time.Millisecond {
		tickInterval = 10 * time.Millisecond
	}
	if tickInterval > time.Second {
		tickInterval = time.Second
	}

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.RecoverDue()
		}
	}
}
