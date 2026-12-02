package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"traffic-lens/internal/balancer"
	"traffic-lens/internal/health"
	"traffic-lens/internal/pool"
)

type controllableBackend struct {
	id   string
	addr string
	mu   sync.Mutex
	srv  *http.Server
}

func newControllableBackend(t *testing.T, id string) *controllableBackend {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen %s: %v", id, err)
	}
	cb := &controllableBackend{
		id:   id,
		addr: ln.Addr().String(),
	}
	cb.startWithListener(t, ln)
	t.Cleanup(cb.kill)
	return cb
}

func (cb *controllableBackend) startWithListener(t *testing.T, ln net.Listener) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend-Id", cb.id)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend-Id", cb.id)
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"backend_id": cb.id})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 2 * time.Second,
	}
	cb.mu.Lock()
	cb.srv = srv
	cb.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()
}

func (cb *controllableBackend) kill() {
	cb.mu.Lock()
	srv := cb.srv
	cb.srv = nil
	cb.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

func (cb *controllableBackend) restart(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", cb.addr)
	if err != nil {
		t.Fatalf("restart listen %s (%s): %v", cb.id, cb.addr, err)
	}
	cb.startWithListener(t, ln)
}

func waitForState(t *testing.T, b *pool.Backend, want pool.State, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b.State() == want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("backend %s did not reach state %q within %v (current=%q)", b.ID(), want, timeout, b.State())
}

// TestFailoverAndRecoveryContinuousLoad satisfies the Phase 2 acceptance criteria:
// send continuous load, kill a backend mid-test with zero failed client requests,
// and verify the backend rejoins the healthy pool after recovery.
func TestFailoverAndRecoveryContinuousLoad(t *testing.T) {
	cb1 := newControllableBackend(t, "backend-1")
	cb2 := newControllableBackend(t, "backend-2")
	cb3 := newControllableBackend(t, "backend-3")

	makeBackend := func(cb *controllableBackend) *pool.Backend {
		u, _ := url.Parse("http://" + cb.addr)
		b, err := pool.NewBackend(cb.id, u, 1)
		if err != nil {
			t.Fatalf("NewBackend(%s): %v", cb.id, err)
		}
		return b
	}

	b1 := makeBackend(cb1)
	b2 := makeBackend(cb2)
	b3 := makeBackend(cb3)
	reg, err := pool.NewRegistry(b1, b2, b3)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	passive := health.NewPassiveChecker(reg, health.PassiveOptions{
		MaxFailures: 2,
		Cooldown:    5 * time.Second,
	})
	active := health.NewActiveChecker(reg, health.ActiveOptions{
		Path:               "/health",
		Interval:           40 * time.Millisecond,
		Timeout:            100 * time.Millisecond,
		UnhealthyThreshold: 2,
		HealthyThreshold:   2,
	})
	go passive.Run(ctx)
	go active.Run(ctx)

	handler := NewHandler(balancer.NewRoundRobin(reg), Options{
		Registry:       reg,
		Passive:        passive,
		DialTimeout:    300 * time.Millisecond,
		RequestTimeout: 2 * time.Second,
		MaxRetries:     2,
	})
	proxySrv := httptest.NewServer(handler)
	t.Cleanup(proxySrv.Close)

	var (
		totalReqs   atomic.Int64
		failedReqs  atomic.Int64
		rejoinedHit atomic.Bool
		stopLoad    atomic.Bool
		phase       atomic.Int32 // 0=initial, 1=killed, 2=recovered
	)

	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: 2 * time.Second}
			for !stopLoad.Load() {
				resp, err := client.Get(proxySrv.URL + "/work")
				totalReqs.Add(1)
				if err != nil {
					failedReqs.Add(1)
					t.Errorf("client request failed: %v", err)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					failedReqs.Add(1)
					t.Errorf("client request returned status %d", resp.StatusCode)
					continue
				}
				if phase.Load() == 2 && resp.Header.Get("X-Backend-Id") == "backend-2" {
					rejoinedHit.Store(true)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}

	// Phase 0: baseline continuous load.
	time.Sleep(120 * time.Millisecond)

	// Phase 1: kill backend-2 mid-load and verify zero client failures + down state.
	phase.Store(1)
	cb2.kill()
	waitForState(t, b2, pool.StateDown, 2*time.Second)
	time.Sleep(150 * time.Millisecond)

	// Phase 2: restart backend-2 and verify it rejoins and serves requests again.
	cb2.restart(t)
	waitForState(t, b2, pool.StateHealthy, 2*time.Second)
	phase.Store(2)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !rejoinedHit.Load() {
		time.Sleep(15 * time.Millisecond)
	}

	stopLoad.Store(true)
	wg.Wait()

	if totalReqs.Load() == 0 {
		t.Fatal("expected continuous load requests to execute")
	}
	if failedReqs.Load() != 0 {
		t.Fatalf("expected 0 failed client requests during failover/recovery, got %d", failedReqs.Load())
	}
	if !rejoinedHit.Load() {
		t.Fatal("expected backend-2 to receive traffic again after recovery")
	}
}
