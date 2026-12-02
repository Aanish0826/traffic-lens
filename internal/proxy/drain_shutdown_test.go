package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"log/slog"
	"traffic-lens/internal/admin"
	"traffic-lens/internal/balancer"
	"traffic-lens/internal/events"
	"traffic-lens/internal/metrics"
	"traffic-lens/internal/pool"
	"traffic-lens/internal/ratelimit"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestDrainingExcludedFromInitialAndRetryAndInFlightCompletes(t *testing.T) {
	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var b1Hits, b2Hits atomic.Int64

	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := b1Hits.Add(1)
		if hit == 1 {
			close(inFlightStarted)
			<-releaseInFlight
		}
		w.Header().Set("X-Backend-Id", "b1")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv1.Close)

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b2Hits.Add(1)
		w.Header().Set("X-Backend-Id", "b2")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv2.Close)

	u1, _ := url.Parse(srv1.URL)
	u2, _ := url.Parse(srv2.URL)
	b1, _ := pool.NewBackend("b1", u1, 1)
	b2, _ := pool.NewBackend("b2", u2, 1)
	reg, _ := pool.NewRegistry(b1, b2)

	sw, _ := balancer.NewSwitcher(reg, "round_robin", balancer.ConsistentHashConfig{})
	bus := events.NewBus(64, 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go bus.Run(ctx)

	adm := admin.NewHandler(admin.Options{
		Registry:     reg,
		Switcher:     sw,
		Bus:          bus,
		AdminKey:     "k",
		DrainTimeout: 5 * time.Second,
		ShutdownCtx:  ctx,
	})
	defer adm.Wait()

	proxyHandler := NewHandler(sw, Options{
		Registry:       reg,
		Bus:            bus,
		DialTimeout:    time.Second,
		RequestTimeout: 5 * time.Second,
		MaxRetries:     2,
	})
	proxySrv := httptest.NewServer(proxyHandler)
	t.Cleanup(proxySrv.Close)

	// Start slow request that lands on b1.
	slowDone := make(chan int, 1)
	go func() {
		resp, err := proxySrv.Client().Get(proxySrv.URL + "/slow")
		if err != nil {
			slowDone <- 0
			return
		}
		_ = resp.Body.Close()
		slowDone <- resp.StatusCode
	}()

	<-inFlightStarted

	// Trigger drain on b1 while slow request is in-flight.
	drainReq := httptest.NewRequest(http.MethodPost, "/api/backends/b1/drain", nil)
	drainReq.Header.Set("Authorization", "Bearer k")
	drainRec := httptest.NewRecorder()
	adm.ServeHTTP(drainRec, drainReq)
	if drainRec.Code != http.StatusOK {
		t.Fatalf("drain status = %d", drainRec.Code)
	}

	// Send 20 more requests; none may reach draining b1.
	for i := 0; i < 20; i++ {
		resp, err := proxySrv.Client().Get(proxySrv.URL + "/fast")
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Backend-Id") != "b2" {
			t.Fatalf("req %d went to %q status=%d, want b2/200", i, resp.Header.Get("X-Backend-Id"), resp.StatusCode)
		}
	}
	if b1Hits.Load() != 1 {
		t.Fatalf("draining b1 received extra hits: %d", b1Hits.Load())
	}

	// Verify draining/drained backends are also excluded from retry selection.
	_ = b2.SetState(pool.StateDrained)
	tried := map[string]struct{}{}
	if _, err := proxyHandler.nextUntriedBackend(httptest.NewRequest(http.MethodGet, "/", nil), tried); err == nil {
		t.Fatal("expected error when only draining/drained backends exist")
	}

	// Release slow in-flight request on b1; it should finish 200 OK and b1 -> drained.
	close(releaseInFlight)
	if code := <-slowDone; code != http.StatusOK {
		t.Fatalf("slow in-flight request status = %d, want 200", code)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && b1.State() != pool.StateDrained {
		time.Sleep(10 * time.Millisecond)
	}
	if b1.State() != pool.StateDrained {
		t.Fatalf("b1 state = %q, want drained", b1.State())
	}
}

func TestProxyRateLimitingMetricsAndLogLevels(t *testing.T) {
	_, b1 := startUpstream(t, "b1", 0)
	reg, _ := pool.NewRegistry(b1)
	lim, err := ratelimit.NewLimiter(ratelimit.Options{
		Rate:       1,
		Burst:      2,
		IdleTTL:    time.Minute,
		MaxBuckets: 100,
		Clock:      func() time.Time { return time.Unix(1000, 0) },
	})
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}

	m := metrics.New()
	bus := events.NewBus(32, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, unsub := bus.Subscribe()
	defer unsub()
	go bus.Run(ctx)

	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	handler := NewHandler(balancer.NewRoundRobin(reg), Options{
		Registry: reg,
		Limiter:  lim,
		Metrics:  m,
		Bus:      bus,
		Logger:   logger,
	})

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "198.51.100.10:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if i < 2 && rec.Code != http.StatusOK {
			t.Fatalf("req %d status = %d, want 200", i, rec.Code)
		}
		if i == 2 {
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("req 2 status = %d, want 429", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("expected Retry-After header on 429")
			}
		}
	}

	if handler.RateLimited() != 1 {
		t.Fatalf("RateLimited = %d, want 1", handler.RateLimited())
	}

	// Successful 200s must NOT log at Info level (logged at Debug only).
	logText := logBuf.String()
	if strings.Contains(logText, "proxy request completed") {
		t.Fatalf("successful request logged at Info level: %s", logText)
	}
	if !strings.Contains(logText, `"status":429`) {
		t.Fatalf("expected 429 logged at Info level, got: %s", logText)
	}

	// Verify rate_limited event arrived on bus.
	var sawRateLimited bool
	deadline := time.After(500 * time.Millisecond)
loop:
	for {
		select {
		case ev := <-sub:
			if ev.Type == events.TypeRateLimited && ev.Status == http.StatusTooManyRequests {
				sawRateLimited = true
				break loop
			}
		case <-deadline:
			break loop
		}
	}
	if !sawRateLimited {
		t.Fatal("expected rate_limited event on bus")
	}

	// Verify /metrics reflects requests and rate limits.
	recM := httptest.NewRecorder()
	m.Handler(func() { m.Sync(reg, 0, 0) }).ServeHTTP(recM, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(recM.Body.String(), "rate_limited_total 1") ||
		!strings.Contains(recM.Body.String(), `requests_total{backend="b1",status="200"} 2`) {
		t.Fatalf("unexpected /metrics output:\n%s", recM.Body.String())
	}
}

func TestGracefulShutdownCompletesInFlightRequests(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("done"))
	}))
	t.Cleanup(upstream.Close)

	u, _ := url.Parse(upstream.URL)
	b, _ := pool.NewBackend("b1", u, 1)
	reg, _ := pool.NewRegistry(b)

	bus := events.NewBus(16, 16)
	busCtx, cancelBus := context.WithCancel(context.Background())
	go bus.Run(busCtx)
	sub, unsub := bus.Subscribe()
	defer unsub()

	handler := NewHandler(balancer.NewRoundRobin(reg), Options{
		Registry:       reg,
		Bus:            bus,
		RequestTimeout: 5 * time.Second,
	})

	proxySrv := httptest.NewServer(handler)
	defer proxySrv.Close()

	var wg sync.WaitGroup
	var status int
	var body string
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp, err := proxySrv.Client().Get(proxySrv.URL + "/inflight")
		if err != nil {
			t.Errorf("in-flight request failed on shutdown: %v", err)
			return
		}
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		status = resp.StatusCode
		body = string(data)
	}()

	<-started

	// Begin server shutdown while request is in-flight.
	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutdownDone <- proxySrv.Config.Shutdown(ctx)
	}()

	time.Sleep(40 * time.Millisecond)
	close(release)
	wg.Wait()

	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}
	if status != http.StatusOK || body != "done" {
		t.Fatalf("in-flight result = (%d, %q), want (200, done)", status, body)
	}

	cancelBus()
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), time.Second)
	defer cancelFlush()
	bus.WaitFlush(flushCtx)

	select {
	case ev := <-sub:
		if ev.Type != events.TypeRequest || ev.Status != http.StatusOK {
			t.Fatalf("unexpected flushed event: %+v", ev)
		}
	default:
		t.Fatal("expected request event flushed on shutdown")
	}
}
