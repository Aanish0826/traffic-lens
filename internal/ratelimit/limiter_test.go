package ratelimit

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestLimiterRefillAndBurst(t *testing.T) {
	tests := []struct {
		name      string
		rate      float64
		burst     int
		steps     []time.Duration // elapsed before each call
		wantAllow []bool
	}{
		{
			name:      "burst allows initial requests then rejects and refills",
			rate:      2,
			burst:     3,
			steps:     []time.Duration{0, 0, 0, 0, 500 * time.Millisecond, 500 * time.Millisecond},
			wantAllow: []bool{true, true, true, false, true, true},
		},
		{
			name:      "refill caps at burst",
			rate:      10,
			burst:     2,
			steps:     []time.Duration{0, 0, 5 * time.Second, 0, 0},
			wantAllow: []bool{true, true, true, true, false},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			lim, err := NewLimiter(Options{
				Rate:       tc.rate,
				Burst:      tc.burst,
				IdleTTL:    time.Minute,
				MaxBuckets: 100,
				Clock:      func() time.Time { return now },
			})
			if err != nil {
				t.Fatalf("NewLimiter: %v", err)
			}

			for i, step := range tc.steps {
				now = now.Add(step)
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.RemoteAddr = "198.51.100.10:1234"
				allowed, retryAfter, _ := lim.Allow(req)
				if allowed != tc.wantAllow[i] {
					t.Fatalf("step %d: allowed=%v, want %v", i, allowed, tc.wantAllow[i])
				}
				if !allowed && retryAfter <= 0 {
					t.Fatalf("step %d: expected positive retryAfter when rejected", i)
				}
			}
		})
	}
}

func TestLimiterTrustedProxiesAndXFF(t *testing.T) {
	lim, err := NewLimiter(Options{
		Rate:           1,
		Burst:          1,
		TrustedProxies: []string{"10.0.0.0/8", "127.0.0.1"},
	})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	// Untrusted peer spoofing X-Forwarded-For should be keyed by RemoteAddr.
	untrusted := httptest.NewRequest(http.MethodGet, "/", nil)
	untrusted.RemoteAddr = "203.0.113.5:5555"
	untrusted.Header.Set("X-Forwarded-For", "1.2.3.4")
	if _, _, ip := lim.Allow(untrusted); ip != "203.0.113.5" {
		t.Fatalf("untrusted XFF should be ignored, got clientIP=%q", ip)
	}

	// Trusted proxy peer should honor X-Forwarded-For (rightmost untrusted IP).
	trusted := httptest.NewRequest(http.MethodGet, "/", nil)
	trusted.RemoteAddr = "10.1.2.3:8080"
	trusted.Header.Set("X-Forwarded-For", "198.51.100.77, 10.0.0.5")
	if _, _, ip := lim.Allow(trusted); ip != "198.51.100.77" {
		t.Fatalf("trusted proxy XFF got clientIP=%q, want 198.51.100.77", ip)
	}
}

func TestLimiterMaxBucketsAndIdleEviction(t *testing.T) {
	var mu sync.Mutex
	now := time.Unix(2000, 0)
	lim, err := NewLimiter(Options{
		Rate:       5,
		Burst:      2,
		IdleTTL:    10 * time.Second,
		MaxBuckets: 3,
		Clock: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	for i := 1; i <= 5; i++ {
		mu.Lock()
		now = now.Add(time.Second)
		mu.Unlock()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1000", i)
		lim.Allow(req)
	}

	if got := lim.BucketCount(); got != 3 {
		t.Fatalf("BucketCount = %d, want max 3 (oldest evicted)", got)
	}

	// Advance past IdleTTL and run background eviction loop.
	mu.Lock()
	now = now.Add(15 * time.Second)
	mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		lim.Run(ctx)
		close(done)
	}()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && lim.BucketCount() > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("limiter Run did not exit on context cancel")
	}

	if got := lim.BucketCount(); got != 0 {
		t.Fatalf("BucketCount after idle TTL = %d, want 0", got)
	}
}

func TestLimiterConcurrentClients(t *testing.T) {
	lim, err := NewLimiter(Options{
		Rate:       100,
		Burst:      5,
		IdleTTL:    time.Minute,
		MaxBuckets: 50,
	})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.RemoteAddr = fmt.Sprintf("198.51.100.%d:9000", (id+i)%80)
				lim.Allow(req)
			}
		}(g)
	}
	wg.Wait()

	if lim.BucketCount() > 50 {
		t.Fatalf("BucketCount = %d exceeded maxBuckets 50", lim.BucketCount())
	}
}
