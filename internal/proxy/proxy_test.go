package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"traffic-lens/internal/balancer"
	"traffic-lens/internal/events"
	"traffic-lens/internal/health"
	"traffic-lens/internal/pool"
)

func startUpstream(t *testing.T, id string, delay time.Duration) (*httptest.Server, *pool.Backend) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(delay):
			}
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Backend-Id", id)
		w.Header().Set("X-Echo-XFF", r.Header.Get("X-Forwarded-For"))
		w.Header().Set("X-Echo-Body", string(bodyBytes))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(id))
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse(%s): %v", srv.URL, err)
	}
	b, err := pool.NewBackend(id, u, 1)
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	return srv, b
}

func deadBackend(t *testing.T, id string) *pool.Backend {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	closedURL, _ := url.Parse(srv.URL)
	srv.Close()
	b, err := pool.NewBackend(id, closedURL, 1)
	if err != nil {
		t.Fatalf("NewBackend(%s): %v", id, err)
	}
	return b
}

func TestProxyEvenSplit300Requests(t *testing.T) {
	_, b1 := startUpstream(t, "backend-1", 0)
	_, b2 := startUpstream(t, "backend-2", 0)
	_, b3 := startUpstream(t, "backend-3", 0)

	reg, err := pool.NewRegistry(b1, b2, b3)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	handler := NewHandler(balancer.NewRoundRobin(reg), Options{
		Registry:       reg,
		DialTimeout:    2 * time.Second,
		RequestTimeout: 5 * time.Second,
	})
	proxySrv := httptest.NewServer(handler)
	t.Cleanup(proxySrv.Close)

	counts := make(map[string]int)
	client := proxySrv.Client()
	for i := 0; i < 300; i++ {
		resp, err := client.Get(proxySrv.URL + "/api/test")
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		id := resp.Header.Get("X-Backend-Id")
		if id == "" || string(body) != id {
			t.Fatalf("unexpected backend id=%q body=%q", id, string(body))
		}
		counts[id]++
	}

	for _, id := range []string{"backend-1", "backend-2", "backend-3"} {
		if counts[id] != 100 {
			t.Fatalf("counts[%s] = %d, want 100 (all=%v)", id, counts[id], counts)
		}
	}

	for _, b := range []*pool.Backend{b1, b2, b3} {
		snap := b.Snapshot()
		if snap.ActiveConns != 0 {
			t.Fatalf("%s active conns = %d, want 0", snap.ID, snap.ActiveConns)
		}
		if snap.Latency.Count != 100 {
			t.Fatalf("%s latency count = %d, want 100", snap.ID, snap.Latency.Count)
		}
	}
}

func TestProxyXForwardedForAndStatusCodes(t *testing.T) {
	t.Run("sets and appends X-Forwarded-For", func(t *testing.T) {
		_, b1 := startUpstream(t, "b1", 0)
		reg, _ := pool.NewRegistry(b1)
		handler := NewHandler(balancer.NewRoundRobin(reg), Options{Registry: reg})

		req := httptest.NewRequest(http.MethodGet, "http://example.com/hello", nil)
		req.RemoteAddr = "192.0.2.10:12345"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("X-Echo-XFF"); got != "192.0.2.10" {
			t.Fatalf("X-Forwarded-For = %q, want 192.0.2.10", got)
		}

		req2 := httptest.NewRequest(http.MethodGet, "http://example.com/hello", nil)
		req2.RemoteAddr = "192.0.2.20:54321"
		req2.Header.Set("X-Forwarded-For", "198.51.100.1")
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, req2)

		if got := rec2.Header().Get("X-Echo-XFF"); !strings.Contains(got, "198.51.100.1") || !strings.Contains(got, "192.0.2.20") {
			t.Fatalf("X-Forwarded-For = %q, expected appended client IP", got)
		}
	})

	t.Run("returns 503 when no healthy backend exists", func(t *testing.T) {
		u, _ := url.Parse("http://127.0.0.1:9999")
		b1, _ := pool.NewBackend("b1", u, 1)
		_ = b1.SetState(pool.StateDown)
		reg, _ := pool.NewRegistry(b1)
		handler := NewHandler(balancer.NewRoundRobin(reg), Options{Registry: reg})

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("propagates timeout and returns 504", func(t *testing.T) {
		_, b1 := startUpstream(t, "slow", 200*time.Millisecond)
		reg, _ := pool.NewRegistry(b1)
		handler := NewHandler(balancer.NewRoundRobin(reg), Options{
			Registry:       reg,
			DialTimeout:    500 * time.Millisecond,
			RequestTimeout: 40 * time.Millisecond,
		})

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusGatewayTimeout {
			t.Fatalf("status = %d, want 504", rec.Code)
		}
		if b1.ActiveConns() != 0 {
			t.Fatalf("ActiveConns = %d, want 0 after timeout", b1.ActiveConns())
		}
	})

	t.Run("returns 502 on upstream dial error when healthy backend still exists", func(t *testing.T) {
		b1 := deadBackend(t, "dead")
		reg, _ := pool.NewRegistry(b1)
		handler := NewHandler(balancer.NewRoundRobin(reg), Options{
			Registry:    reg,
			DialTimeout: 500 * time.Millisecond,
			MaxRetries:  2,
		})

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", rec.Code)
		}
	})
}

func TestProxyRetriesAndPassiveHealth(t *testing.T) {
	tests := []struct {
		name               string
		method             string
		body               string
		retryNonIdempotent bool
		wantStatus         int
		wantBackend        string
	}{
		{
			name:        "GET retries onto healthy backend",
			method:      http.MethodGet,
			wantStatus:  http.StatusOK,
			wantBackend: "alive",
		},
		{
			name:        "PUT with body retries and replays body",
			method:      http.MethodPut,
			body:        `{"item":"ok"}`,
			wantStatus:  http.StatusOK,
			wantBackend: "alive",
		},
		{
			name:       "POST does not retry by default",
			method:     http.MethodPost,
			body:       `{"action":"charge"}`,
			wantStatus: http.StatusBadGateway,
		},
		{
			name:               "POST retries when RetryNonIdempotent enabled",
			method:             http.MethodPost,
			body:               `{"action":"safe"}`,
			retryNonIdempotent: true,
			wantStatus:         http.StatusOK,
			wantBackend:        "alive",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dead := deadBackend(t, "dead")
			_, alive := startUpstream(t, "alive", 0)
			reg, _ := pool.NewRegistry(dead, alive)

			handler := NewHandler(balancer.NewRoundRobin(reg), Options{
				Registry:           reg,
				DialTimeout:        500 * time.Millisecond,
				MaxRetries:         2,
				RetryNonIdempotent: tc.retryNonIdempotent,
			})

			var bodyReader io.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			}
			req := httptest.NewRequest(tc.method, "/items", bodyReader)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantBackend != "" {
				if got := rec.Header().Get("X-Backend-Id"); got != tc.wantBackend {
					t.Fatalf("X-Backend-Id = %q, want %q", got, tc.wantBackend)
				}
				if tc.body != "" && rec.Header().Get("X-Echo-Body") != tc.body {
					t.Fatalf("replayed body = %q, want %q", rec.Header().Get("X-Echo-Body"), tc.body)
				}
			}
		})
	}

	t.Run("passive health ejects dead backend and returns 503 only when none healthy", func(t *testing.T) {
		dead := deadBackend(t, "dead")
		reg, _ := pool.NewRegistry(dead)
		pc := health.NewPassiveChecker(reg, health.PassiveOptions{
			MaxFailures: 2,
			Cooldown:    time.Minute,
		})
		handler := NewHandler(balancer.NewRoundRobin(reg), Options{
			Registry:    reg,
			Passive:     pc,
			DialTimeout: 500 * time.Millisecond,
			MaxRetries:  1,
		})

		// First failure keeps dead in healthy (threshold=2) -> 502.
		rec1 := httptest.NewRecorder()
		handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec1.Code != http.StatusBadGateway {
			t.Fatalf("first status = %d, want 502", rec1.Code)
		}

		// Second failure ejects dead -> no healthy backends remain -> 503.
		rec2 := httptest.NewRecorder()
		handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec2.Code != http.StatusServiceUnavailable {
			t.Fatalf("second status = %d, want 503", rec2.Code)
		}
		if dead.State() != pool.StateDown {
			t.Fatalf("dead backend state = %q, want down", dead.State())
		}
		if handler.RejectedNoHealthy() != 1 {
			t.Fatalf("RejectedNoHealthy = %d, want 1", handler.RejectedNoHealthy())
		}
	})
}

func TestProxyEmitsRequestEvents(t *testing.T) {
	_, b1 := startUpstream(t, "b1", 0)
	reg, _ := pool.NewRegistry(b1)
	sw, _ := balancer.NewSwitcher(reg, "round_robin", balancer.ConsistentHashConfig{})
	bus := events.NewBus(16, 16)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, unsub := bus.Subscribe()
	defer unsub()
	go bus.Run(ctx)

	handler := NewHandler(sw, Options{
		Registry:        reg,
		Bus:             bus,
		ClientKeyHeader: "X-Client-Id",
	})

	req := httptest.NewRequest(http.MethodGet, "/items", nil)
	req.Header.Set("X-Client-Id", "alice")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	select {
	case ev := <-sub:
		if ev.Type != events.TypeRequest || ev.ClientKey != "alice" || ev.BackendID != "b1" || ev.Status != 200 || ev.Algorithm != "round_robin" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for request event")
	}
}
