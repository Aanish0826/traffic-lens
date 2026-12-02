package balancer

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"traffic-lens/internal/pool"
)

func TestSwitcherRuntimeAlgorithmSwitch(t *testing.T) {
	reg := makePool(t, []struct {
		id     string
		weight int
		state  pool.State
	}{
		{id: "b1", weight: 3, state: pool.StateHealthy},
		{id: "b2", weight: 1, state: pool.StateHealthy},
	})

	sw, err := NewSwitcher(reg, "round_robin", ConsistentHashConfig{VirtualNodes: 150})
	if err != nil {
		t.Fatalf("NewSwitcher: %v", err)
	}
	if sw.Algorithm() != "round_robin" {
		t.Fatalf("Algorithm = %q, want round_robin", sw.Algorithm())
	}

	if err := sw.SetAlgorithm("unknown"); err == nil {
		t.Fatal("expected error for unsupported algorithm")
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for _, alg := range []string{"weighted_round_robin", "least_connections", "consistent_hash", "round_robin"} {
			if err := sw.SetAlgorithm(alg); err != nil {
				t.Errorf("SetAlgorithm(%s): %v", alg, err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		for i := 0; i < 100; i++ {
			b, err := sw.Next(req)
			if err != nil || b == nil {
				t.Errorf("Next: (%v, %v)", b, err)
				return
			}
		}
	}()
	wg.Wait()
}
