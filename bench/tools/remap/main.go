package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"

	"traffic-lens/internal/balancer"
	"traffic-lens/internal/pool"
)

type remapResult struct {
	InitialBackends int     `json:"initial_backends"`
	NumKeys         int     `json:"num_keys"`
	VirtualNodes    int     `json:"virtual_nodes"`
	AddRemapped     int     `json:"add_remapped"`
	AddFraction     float64 `json:"add_fraction"`
	AddIdeal        float64 `json:"add_ideal"`
	RemoveRemapped  int     `json:"remove_remapped"`
	RemoveFraction  float64 `json:"remove_fraction"`
	RemoveIdeal     float64 `json:"remove_ideal"`
}

func main() {
	numKeys := flag.Int("keys", 10000, "Number of distinct keys to map")
	vnodes := flag.Int("vnodes", 150, "Virtual nodes per backend")
	flag.Parse()

	counts := []int{3, 4, 5, 10}
	results := make([]remapResult, 0, len(counts))
	for _, n := range counts {
		res, err := measureRemap(n, *numKeys, *vnodes)
		if err != nil {
			fmt.Fprintf(os.Stderr, "measureRemap(n=%d): %v\n", n, err)
			os.Exit(1)
		}
		results = append(results, res)
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(results)
}

func measureRemap(n, numKeys, vnodes int) (remapResult, error) {
	backends := make([]*pool.Backend, 0, n)
	for i := 1; i <= n; i++ {
		u, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", 9000+i))
		b, err := pool.NewBackend(fmt.Sprintf("backend-%d", i), u, 1)
		if err != nil {
			return remapResult{}, err
		}
		backends = append(backends, b)
	}
	reg, err := pool.NewRegistry(backends...)
	if err != nil {
		return remapResult{}, err
	}

	ch := balancer.NewConsistentHash(reg, balancer.ConsistentHashConfig{
		Header:       "X-Key",
		VirtualNodes: vnodes,
	})

	before := make([]string, numKeys)
	for i := 0; i < numKeys; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Key", fmt.Sprintf("user-key-%d", i))
		b, err := ch.Next(req)
		if err != nil {
			return remapResult{}, err
		}
		before[i] = b.ID()
	}

	// Add one backend (N -> N+1).
	uNew, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", 9000+n+1))
	bNew, err := pool.NewBackend(fmt.Sprintf("backend-%d", n+1), uNew, 1)
	if err != nil {
		return remapResult{}, err
	}
	if err := reg.Add(bNew); err != nil {
		return remapResult{}, err
	}

	afterAdd := make([]string, numKeys)
	addRemapped := 0
	for i := 0; i < numKeys; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Key", fmt.Sprintf("user-key-%d", i))
		b, err := ch.Next(req)
		if err != nil {
			return remapResult{}, err
		}
		afterAdd[i] = b.ID()
		if afterAdd[i] != before[i] {
			addRemapped++
		}
	}

	// Remove backend-2 from the N+1 pool (N+1 -> N).
	if err := reg.Remove("backend-2"); err != nil {
		return remapResult{}, err
	}
	removeRemapped := 0
	for i := 0; i < numKeys; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Key", fmt.Sprintf("user-key-%d", i))
		b, err := ch.Next(req)
		if err != nil {
			return remapResult{}, err
		}
		if b.ID() != afterAdd[i] {
			removeRemapped++
		}
	}

	ideal := 1.0 / float64(n+1)
	return remapResult{
		InitialBackends: n,
		NumKeys:         numKeys,
		VirtualNodes:    vnodes,
		AddRemapped:     addRemapped,
		AddFraction:     float64(addRemapped) / float64(numKeys),
		AddIdeal:        ideal,
		RemoveRemapped:  removeRemapped,
		RemoveFraction:  float64(removeRemapped) / float64(numKeys),
		RemoveIdeal:     ideal,
	}, nil
}
