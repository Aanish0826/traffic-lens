package balancer

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"traffic-lens/internal/pool"
)

func makePool(t *testing.T, specs []struct {
	id     string
	weight int
	state  pool.State
}) *pool.Registry {
	t.Helper()
	backends := make([]*pool.Backend, 0, len(specs))
	for i, spec := range specs {
		u, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", 9001+i))
		if err != nil {
			t.Fatalf("parse url: %v", err)
		}
		b, err := pool.NewBackend(spec.id, u, spec.weight)
		if err != nil {
			t.Fatalf("NewBackend(%s): %v", spec.id, err)
		}
		if spec.state != "" {
			if err := b.SetState(spec.state); err != nil {
				t.Fatalf("SetState(%s): %v", spec.id, err)
			}
		}
		backends = append(backends, b)
	}
	reg, err := pool.NewRegistry(backends...)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return reg
}

func TestRoundRobin(t *testing.T) {
	tests := []struct {
		name  string
		specs []struct {
			id     string
			weight int
			state  pool.State
		}
		reqs       int
		wantCounts map[string]int
		wantErr    error
	}{
		{
			name: "even split across 3 healthy backends",
			specs: []struct {
				id     string
				weight int
				state  pool.State
			}{
				{id: "b1", weight: 1, state: pool.StateHealthy},
				{id: "b2", weight: 1, state: pool.StateHealthy},
				{id: "b3", weight: 1, state: pool.StateHealthy},
			},
			reqs:       300,
			wantCounts: map[string]int{"b1": 100, "b2": 100, "b3": 100},
		},
		{
			name: "skips draining and down backends",
			specs: []struct {
				id     string
				weight int
				state  pool.State
			}{
				{id: "b1", weight: 1, state: pool.StateHealthy},
				{id: "b2", weight: 1, state: pool.StateDraining},
				{id: "b3", weight: 1, state: pool.StateDown},
				{id: "b4", weight: 1, state: pool.StateHealthy},
			},
			reqs:       100,
			wantCounts: map[string]int{"b1": 50, "b4": 50},
		},
		{
			name: "no healthy backends returns ErrNoHealthyBackends",
			specs: []struct {
				id     string
				weight int
				state  pool.State
			}{
				{id: "b1", weight: 1, state: pool.StateDown},
				{id: "b2", weight: 1, state: pool.StateDraining},
			},
			reqs:    1,
			wantErr: ErrNoHealthyBackends,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg := makePool(t, tc.specs)
			rr := NewRoundRobin(reg)
			req := httptest.NewRequest(http.MethodGet, "/", nil)

			counts := make(map[string]int)
			for i := 0; i < tc.reqs; i++ {
				b, err := rr.Next(req)
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("err = %v, want %v", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				counts[b.ID()]++
			}

			if len(counts) != len(tc.wantCounts) {
				t.Fatalf("got counts %v, want %v", counts, tc.wantCounts)
			}
			for id, want := range tc.wantCounts {
				if counts[id] != want {
					t.Fatalf("backend %s count = %d, want %d (all=%v)", id, counts[id], want, counts)
				}
			}
		})
	}
}

func TestWeightedRoundRobin(t *testing.T) {
	tests := []struct {
		name  string
		specs []struct {
			id     string
			weight int
			state  pool.State
		}
		reqs         int
		wantSequence []string
		wantCounts   map[string]int
		wantErr      error
	}{
		{
			name: "nginx smooth weighted sequence 5:1:1",
			specs: []struct {
				id     string
				weight int
				state  pool.State
			}{
				{id: "a", weight: 5, state: pool.StateHealthy},
				{id: "b", weight: 1, state: pool.StateHealthy},
				{id: "c", weight: 1, state: pool.StateHealthy},
			},
			reqs:         7,
			wantSequence: []string{"a", "a", "b", "a", "c", "a", "a"},
			wantCounts:   map[string]int{"a": 5, "b": 1, "c": 1},
		},
		{
			name: "proportional distribution over 700 requests",
			specs: []struct {
				id     string
				weight int
				state  pool.State
			}{
				{id: "a", weight: 5, state: pool.StateHealthy},
				{id: "b", weight: 1, state: pool.StateHealthy},
				{id: "c", weight: 1, state: pool.StateHealthy},
			},
			reqs:       700,
			wantCounts: map[string]int{"a": 500, "b": 100, "c": 100},
		},
		{
			name: "ignores unhealthy backends",
			specs: []struct {
				id     string
				weight int
				state  pool.State
			}{
				{id: "a", weight: 3, state: pool.StateHealthy},
				{id: "b", weight: 10, state: pool.StateDown},
				{id: "c", weight: 1, state: pool.StateHealthy},
			},
			reqs:       400,
			wantCounts: map[string]int{"a": 300, "c": 100},
		},
		{
			name: "no healthy backends returns ErrNoHealthyBackends",
			specs: []struct {
				id     string
				weight int
				state  pool.State
			}{
				{id: "a", weight: 2, state: pool.StateDown},
			},
			reqs:    1,
			wantErr: ErrNoHealthyBackends,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg := makePool(t, tc.specs)
			wrr := NewWeightedRoundRobin(reg)
			req := httptest.NewRequest(http.MethodGet, "/", nil)

			counts := make(map[string]int)
			seq := make([]string, 0, tc.reqs)
			for i := 0; i < tc.reqs; i++ {
				b, err := wrr.Next(req)
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("err = %v, want %v", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				counts[b.ID()]++
				seq = append(seq, b.ID())
			}

			if len(tc.wantSequence) > 0 {
				for i, want := range tc.wantSequence {
					if seq[i] != want {
						t.Fatalf("seq = %v, want %v", seq, tc.wantSequence)
					}
				}
			}

			for id, want := range tc.wantCounts {
				if counts[id] != want {
					t.Fatalf("backend %s count = %d, want %d (all=%v)", id, counts[id], want, counts)
				}
			}
		})
	}
}

func TestLeastConnections(t *testing.T) {
	tests := []struct {
		name    string
		conns   map[string]int64
		downIDs map[string]bool
		wantID  string
		wantErr error
	}{
		{
			name:   "picks backend with fewest active connections",
			conns:  map[string]int64{"b1": 5, "b2": 1, "b3": 3},
			wantID: "b2",
		},
		{
			name:    "skips down backend even with zero connections",
			conns:   map[string]int64{"b1": 4, "b2": 0, "b3": 2},
			downIDs: map[string]bool{"b2": true},
			wantID:  "b3",
		},
		{
			name:    "returns ErrNoHealthyBackends when all down",
			conns:   map[string]int64{"b1": 0, "b2": 0, "b3": 0},
			downIDs: map[string]bool{"b1": true, "b2": true, "b3": true},
			wantErr: ErrNoHealthyBackends,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg := makePool(t, []struct {
				id     string
				weight int
				state  pool.State
			}{
				{id: "b1", weight: 1, state: pool.StateHealthy},
				{id: "b2", weight: 1, state: pool.StateHealthy},
				{id: "b3", weight: 1, state: pool.StateHealthy},
			})

			for _, b := range reg.All() {
				for i := int64(0); i < tc.conns[b.ID()]; i++ {
					b.IncActiveConns()
				}
				if tc.downIDs[b.ID()] {
					_ = b.SetState(pool.StateDown)
				}
			}

			lc := NewLeastConnections(reg)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			got, err := lc.Next(req)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got.ID() != tc.wantID {
				t.Fatalf("got %s, want %s", got.ID(), tc.wantID)
			}
		})
	}

	t.Run("tie breaking distributes evenly when connections are equal", func(t *testing.T) {
		reg := makePool(t, []struct {
			id     string
			weight int
			state  pool.State
		}{
			{id: "b1", weight: 1, state: pool.StateHealthy},
			{id: "b2", weight: 1, state: pool.StateHealthy},
			{id: "b3", weight: 1, state: pool.StateHealthy},
		})
		lc := NewLeastConnections(reg)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		counts := map[string]int{}
		for i := 0; i < 30; i++ {
			b, err := lc.Next(req)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			counts[b.ID()]++
		}
		for _, id := range []string{"b1", "b2", "b3"} {
			if counts[id] != 10 {
				t.Fatalf("tie-break count[%s] = %d, want 10", id, counts[id])
			}
		}
	})
}

func TestConsistentHash(t *testing.T) {
	t.Run("sticky by header and client IP", func(t *testing.T) {
		reg := makePool(t, []struct {
			id     string
			weight int
			state  pool.State
		}{
			{id: "b1", weight: 1, state: pool.StateHealthy},
			{id: "b2", weight: 1, state: pool.StateHealthy},
			{id: "b3", weight: 1, state: pool.StateHealthy},
			{id: "b4", weight: 1, state: pool.StateHealthy},
		})

		ch := NewConsistentHash(reg, ConsistentHashConfig{
			Header:       "X-Session-Id",
			VirtualNodes: 150,
		})

		reqA := httptest.NewRequest(http.MethodGet, "/", nil)
		reqA.Header.Set("X-Session-Id", "session-alpha")
		reqA.RemoteAddr = "10.0.0.1:1111"
		first, err := ch.Next(reqA)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}

		// Different RemoteAddr, same header -> same backend.
		reqA2 := httptest.NewRequest(http.MethodGet, "/", nil)
		reqA2.Header.Set("X-Session-Id", "session-alpha")
		reqA2.RemoteAddr = "10.0.0.99:2222"
		second, err := ch.Next(reqA2)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if first.ID() != second.ID() {
			t.Fatalf("header affinity mismatch: %s vs %s", first.ID(), second.ID())
		}

		// No header -> falls back to client IP regardless of port.
		ipReq1 := httptest.NewRequest(http.MethodGet, "/", nil)
		ipReq1.RemoteAddr = "192.168.1.42:5000"
		ipReq2 := httptest.NewRequest(http.MethodGet, "/", nil)
		ipReq2.RemoteAddr = "192.168.1.42:6000"
		b1, _ := ch.Next(ipReq1)
		b2, _ := ch.Next(ipReq2)
		if b1.ID() != b2.ID() {
			t.Fatalf("IP affinity mismatch: %s vs %s", b1.ID(), b2.ID())
		}
	})

	t.Run("remapped key fraction close to 1/N on add and remove", func(t *testing.T) {
		reg := makePool(t, []struct {
			id     string
			weight int
			state  pool.State
		}{
			{id: "b1", weight: 1, state: pool.StateHealthy},
			{id: "b2", weight: 1, state: pool.StateHealthy},
			{id: "b3", weight: 1, state: pool.StateHealthy},
			{id: "b4", weight: 1, state: pool.StateHealthy},
		})
		ch := NewConsistentHash(reg, ConsistentHashConfig{
			Header:       "X-Key",
			VirtualNodes: 150,
		})

		const numKeys = 10000
		before := make([]string, numKeys)
		for i := 0; i < numKeys; i++ {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Key", fmt.Sprintf("user-key-%d", i))
			b, err := ch.Next(req)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			before[i] = b.ID()
		}

		// Add a 5th backend: ideal remapped fraction is 1/5 = 0.20.
		u5, _ := url.Parse("http://127.0.0.1:9005")
		b5, _ := pool.NewBackend("b5", u5, 1)
		if err := reg.Add(b5); err != nil {
			t.Fatalf("Add(b5): %v", err)
		}

		afterAdd := make([]string, numKeys)
		remappedOnAdd := 0
		for i := 0; i < numKeys; i++ {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Key", fmt.Sprintf("user-key-%d", i))
			b, err := ch.Next(req)
			if err != nil {
				t.Fatalf("Next after add: %v", err)
			}
			afterAdd[i] = b.ID()
			if afterAdd[i] != before[i] {
				remappedOnAdd++
			}
		}

		fracAdd := float64(remappedOnAdd) / float64(numKeys)
		expected := 1.0 / 5.0
		if math.Abs(fracAdd-expected) > 0.05 {
			t.Fatalf("remapped fraction on add = %.4f, want close to %.4f (1/5)", fracAdd, expected)
		}

		// Remove backend b2 from 5 backends: ideal remapped fraction is ~1/5 = 0.20.
		if err := reg.Remove("b2"); err != nil {
			t.Fatalf("Remove(b2): %v", err)
		}
		remappedOnRemove := 0
		for i := 0; i < numKeys; i++ {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Key", fmt.Sprintf("user-key-%d", i))
			b, err := ch.Next(req)
			if err != nil {
				t.Fatalf("Next after remove: %v", err)
			}
			if b.ID() != afterAdd[i] {
				remappedOnRemove++
			}
		}

		fracRemove := float64(remappedOnRemove) / float64(numKeys)
		if math.Abs(fracRemove-expected) > 0.05 {
			t.Fatalf("remapped fraction on remove = %.4f, want close to %.4f (1/5)", fracRemove, expected)
		}
	})
}

func TestStrategiesConcurrency(t *testing.T) {
	reg := makePool(t, []struct {
		id     string
		weight int
		state  pool.State
	}{
		{id: "b1", weight: 3, state: pool.StateHealthy},
		{id: "b2", weight: 2, state: pool.StateHealthy},
		{id: "b3", weight: 1, state: pool.StateHealthy},
	})

	strategies := map[string]Strategy{
		"round_robin":          NewRoundRobin(reg),
		"weighted_round_robin": NewWeightedRoundRobin(reg),
		"least_connections":    NewLeastConnections(reg),
		"consistent_hash":      NewConsistentHash(reg, ConsistentHashConfig{Header: "X-Key", VirtualNodes: 150}),
	}

	for name, strat := range strategies {
		t.Run(name, func(t *testing.T) {
			var wg sync.WaitGroup
			for g := 0; g < 12; g++ {
				wg.Add(1)
				go func(gid int) {
					defer wg.Done()
					for i := 0; i < 100; i++ {
						req := httptest.NewRequest(http.MethodGet, "/", nil)
						req.Header.Set("X-Key", fmt.Sprintf("key-%d-%d", gid, i%10))
						b, err := strat.Next(req)
						if err != nil || b == nil {
							t.Errorf("Next() = (%v, %v)", b, err)
							return
						}
						b.IncActiveConns()
						b.DecActiveConns()
					}
				}(g)
			}
			wg.Wait()
		})
	}
}
