package pool

import (
	"net/url"
	"sync"
	"testing"
	"time"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestNewBackendValidation(t *testing.T) {
	validURL := mustURL(t, "http://127.0.0.1:9001")

	tests := []struct {
		name    string
		id      string
		url     *url.URL
		weight  int
		wantErr bool
	}{
		{name: "valid", id: "b1", url: validURL, weight: 2},
		{name: "empty id", id: "", url: validURL, weight: 1, wantErr: true},
		{name: "nil url", id: "b1", url: nil, weight: 1, wantErr: true},
		{name: "zero weight", id: "b1", url: validURL, weight: 0, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBackend(tc.id, tc.url, tc.weight)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if b.State() != StateHealthy {
				t.Fatalf("initial state = %q, want %q", b.State(), StateHealthy)
			}
		})
	}
}

func TestRegistryLifecycleAndFiltering(t *testing.T) {
	b1, _ := NewBackend("b1", mustURL(t, "http://127.0.0.1:9001"), 1)
	b2, _ := NewBackend("b2", mustURL(t, "http://127.0.0.1:9002"), 2)
	b3, _ := NewBackend("b3", mustURL(t, "http://127.0.0.1:9003"), 3)

	reg, err := NewRegistry(b1, b2, b3)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	if err := reg.Add(b1); err == nil {
		t.Fatal("expected duplicate add error, got nil")
	}

	_ = b2.SetState(StateDraining)
	_ = b3.SetState(StateDown)

	healthy := reg.Healthy()
	if len(healthy) != 1 || healthy[0].ID() != "b1" {
		t.Fatalf("Healthy() = %v, want only b1", healthy)
	}

	if err := reg.Remove("b2"); err != nil {
		t.Fatalf("Remove(b2): %v", err)
	}
	if _, ok := reg.Get("b2"); ok {
		t.Fatal("expected b2 to be removed")
	}
	if err := reg.Remove("missing"); err == nil {
		t.Fatal("expected error removing missing backend")
	}
}

func TestLatencyStatsRollingWindow(t *testing.T) {
	b, _ := NewBackend("b1", mustURL(t, "http://127.0.0.1:9001"), 1)

	empty := b.LatencyStats()
	if empty.Count != 0 || empty.Avg != 0 || empty.P50 != 0 || empty.P95 != 0 {
		t.Fatalf("expected zero stats, got %+v", empty)
	}

	for i := 1; i <= 300; i++ {
		b.RecordLatency(time.Duration(i) * time.Millisecond)
	}

	stats := b.LatencyStats()
	if stats.Count != 300 {
		t.Fatalf("Count = %d, want 300", stats.Count)
	}
	// Last 256 samples are 45ms..300ms.
	if stats.P50 < 150*time.Millisecond || stats.P50 > 180*time.Millisecond {
		t.Fatalf("unexpected P50 = %v", stats.P50)
	}
	if stats.P95 < 280*time.Millisecond || stats.P95 > 295*time.Millisecond {
		t.Fatalf("unexpected P95 = %v", stats.P95)
	}
}

func TestPoolConcurrency(t *testing.T) {
	b1, _ := NewBackend("b1", mustURL(t, "http://127.0.0.1:9001"), 1)
	b2, _ := NewBackend("b2", mustURL(t, "http://127.0.0.1:9002"), 2)
	reg, err := NewRegistry(b1, b2)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				b1.IncActiveConns()
				b1.RecordLatency(time.Duration(i%10) * time.Millisecond)
				_ = reg.Healthy()
				_ = reg.Snapshots()
				if i%50 == 0 {
					if id%2 == 0 {
						_ = b2.SetState(StateDraining)
					} else {
						_ = b2.SetState(StateHealthy)
					}
				}
				b1.DecActiveConns()
			}
		}(g)
	}
	wg.Wait()

	if got := b1.ActiveConns(); got != 0 {
		t.Fatalf("ActiveConns = %d, want 0", got)
	}
}
