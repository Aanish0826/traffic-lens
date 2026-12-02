package health

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"traffic-lens/internal/pool"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestActiveCheckerThresholdsAndDraining(t *testing.T) {
	u1, _ := url.Parse("http://backend-1.local:9001")
	u2, _ := url.Parse("http://backend-2.local:9002")
	b1, _ := pool.NewBackend("b1", u1, 1)
	b2, _ := pool.NewBackend("b2", u2, 1)
	_ = b2.SetState(pool.StateDraining)

	reg, _ := pool.NewRegistry(b1, b2)

	var (
		mu     sync.Mutex
		b1Up   = true
		b1Path string
		events []string
		client = &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				up := b1Up
				if r.URL.Host == "backend-1.local:9001" {
					b1Path = r.URL.Path
				}
				mu.Unlock()

				if r.URL.Host == "backend-2.local:9002" {
					return nil, errors.New("should not probe draining backend")
				}
				if !up {
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Body:       io.NopCloser(strings.NewReader("down")),
						Header:     make(http.Header),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ok")),
					Header:     make(http.Header),
				}, nil
			}),
		}
	)

	checker := NewActiveChecker(reg, ActiveOptions{
		Path:               "/healthz",
		Interval:           20 * time.Millisecond,
		Timeout:            time.Second,
		UnhealthyThreshold: 3,
		HealthyThreshold:   2,
		Client:             client,
		OnStateChange: func(id string, from, to pool.State) {
			mu.Lock()
			events = append(events, id+":"+string(from)+"->"+string(to))
			mu.Unlock()
		},
	})

	ctx := context.Background()

	// Verify probe path and initial healthy state.
	checker.ProbeOnce(ctx)
	mu.Lock()
	if b1Path != "/healthz" {
		mu.Unlock()
		t.Fatalf("probe path = %q, want /healthz", b1Path)
	}
	b1Up = false
	mu.Unlock()

	// 2 failures should keep b1 healthy (threshold = 3).
	checker.ProbeOnce(ctx)
	checker.ProbeOnce(ctx)
	if b1.State() != pool.StateHealthy {
		t.Fatalf("state after 2 failures = %q, want healthy", b1.State())
	}

	// 3rd failure marks b1 down.
	checker.ProbeOnce(ctx)
	if b1.State() != pool.StateDown {
		t.Fatalf("state after 3 failures = %q, want down", b1.State())
	}
	if b2.State() != pool.StateDraining {
		t.Fatalf("draining backend state changed to %q", b2.State())
	}

	// Bring b1 back up: 1 success is not enough (threshold = 2).
	mu.Lock()
	b1Up = true
	mu.Unlock()

	checker.ProbeOnce(ctx)
	if b1.State() != pool.StateDown {
		t.Fatalf("state after 1 success = %q, want down", b1.State())
	}

	// 2nd success restores b1 to healthy.
	checker.ProbeOnce(ctx)
	if b1.State() != pool.StateHealthy {
		t.Fatalf("state after 2 successes = %q, want healthy", b1.State())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 || events[0] != "b1:healthy->down" || events[1] != "b1:down->healthy" {
		t.Fatalf("unexpected state change events: %v", events)
	}
}

func TestPassiveCheckerEjectionAndCooldown(t *testing.T) {
	u1, _ := url.Parse("http://127.0.0.1:9001")
	b1, _ := pool.NewBackend("b1", u1, 1)
	reg, _ := pool.NewRegistry(b1)

	now := time.Unix(1000, 0)
	var mu sync.Mutex
	var transitions []string

	pc := NewPassiveChecker(reg, PassiveOptions{
		MaxFailures: 3,
		Cooldown:    5 * time.Second,
		Clock: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
		OnStateChange: func(id string, from, to pool.State) {
			transitions = append(transitions, id+":"+string(from)+"->"+string(to))
		},
	})

	// 2 failures followed by 1 success resets consecutive failures.
	pc.RecordFailure(b1)
	pc.RecordFailure(b1)
	if b1.State() != pool.StateHealthy {
		t.Fatalf("expected healthy after 2 failures")
	}
	pc.RecordSuccess(b1)

	// Now 3 consecutive failures should eject b1.
	pc.RecordFailure(b1)
	pc.RecordFailure(b1)
	if b1.State() != pool.StateHealthy {
		t.Fatalf("expected healthy after 2 failures post-reset")
	}
	pc.RecordFailure(b1)
	if b1.State() != pool.StateDown {
		t.Fatalf("expected down after 3 consecutive failures, got %q", b1.State())
	}

	// Before cooldown elapses, RecoverDue does nothing.
	mu.Lock()
	now = now.Add(4 * time.Second)
	mu.Unlock()
	pc.RecoverDue()
	if b1.State() != pool.StateDown {
		t.Fatalf("expected still down before cooldown expires")
	}

	// After cooldown elapses, b1 recovers to healthy (half-open).
	mu.Lock()
	now = now.Add(2 * time.Second)
	mu.Unlock()
	pc.RecoverDue()
	if b1.State() != pool.StateHealthy {
		t.Fatalf("expected healthy after cooldown, got %q", b1.State())
	}

	// Immediate failure after cooldown re-ejects immediately.
	pc.RecordFailure(b1)
	if b1.State() != pool.StateDown {
		t.Fatalf("expected immediate re-ejection on half-open failure")
	}

	if len(transitions) != 3 {
		t.Fatalf("expected 3 transitions, got %v", transitions)
	}
}

func TestCheckersRunCancelCleanly(t *testing.T) {
	u1, _ := url.Parse("http://127.0.0.1:9001")
	b1, _ := pool.NewBackend("b1", u1, 1)
	reg, _ := pool.NewRegistry(b1)

	ctx, cancel := context.WithCancel(context.Background())

	ac := NewActiveChecker(reg, ActiveOptions{
		Interval: 10 * time.Millisecond,
		Timeout:  10 * time.Millisecond,
		Client: &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("ok")),
					Header:     make(http.Header),
				}, nil
			}),
		},
	})
	pc := NewPassiveChecker(reg, PassiveOptions{
		MaxFailures: 2,
		Cooldown:    20 * time.Millisecond,
	})

	done := make(chan struct{}, 2)
	go func() { ac.Run(ctx); done <- struct{}{} }()
	go func() { pc.Run(ctx); done <- struct{}{} }()

	time.Sleep(25 * time.Millisecond)
	cancel()

	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("health checker goroutine did not stop after context cancel")
		}
	}
}
