package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"traffic-lens/internal/balancer"
	"traffic-lens/internal/events"
	"traffic-lens/internal/metrics"
	"traffic-lens/internal/pool"
)

type stubProxyStats struct {
	noHealthy   uint64
	rateLimited uint64
}

func (s stubProxyStats) RejectedNoHealthy() uint64 { return s.noHealthy }
func (s stubProxyStats) RateLimited() uint64       { return s.rateLimited }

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

func newTestAdminHandler(t *testing.T, adminKey string, drainTimeout time.Duration) (*Handler, *pool.Registry, *balancer.Switcher, *events.Bus, *syncBuffer, context.CancelFunc) {
	t.Helper()
	u1, _ := url.Parse("http://10.99.0.10:9001")
	b1, _ := pool.NewBackend("b1", u1, 1)
	reg, _ := pool.NewRegistry(b1)
	sw, err := balancer.NewSwitcher(reg, "round_robin", balancer.ConsistentHashConfig{})
	if err != nil {
		t.Fatalf("NewSwitcher: %v", err)
	}

	bus := events.NewBus(64, 32)
	ctx, cancel := context.WithCancel(context.Background())
	go bus.Run(ctx)

	logBuf := &syncBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	m := metrics.New()
	h := NewHandler(Options{
		Registry:     reg,
		Switcher:     sw,
		Bus:          bus,
		ProxyStats:   stubProxyStats{noHealthy: 3, rateLimited: 2},
		Metrics:      m,
		AdminKey:     adminKey,
		DrainTimeout: drainTimeout,
		Logger:       logger,
		ShutdownCtx:  ctx,
	})
	t.Cleanup(func() {
		cancel()
		h.Wait()
	})
	return h, reg, sw, bus, logBuf, cancel
}

func TestAdminAuthURLRedactionAndLogSafety(t *testing.T) {
	const secretKey = "super-secret-admin-key-1234"
	wrongSameLen := "super-secret-admin-key-9999"

	h, reg, sw, _, logBuf, _ := newTestAdminHandler(t, secretKey, 2*time.Second)

	// Public endpoints succeed without auth AND redact internal backend URLs.
	for _, path := range []string{"/api/state", "/api/backends"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s without key = %d, want 200", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "10.99.0.10") {
			t.Fatalf("GET %s leaked internal backend URL to unauthenticated caller: %s", path, rec.Body.String())
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("unexpected permissive CORS header %q on %s", got, path)
		}
	}

	// Public /metrics succeeds without leaking internal URLs.
	recMetrics := httptest.NewRecorder()
	h.ServeHTTP(recMetrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recMetrics.Code != http.StatusOK || strings.Contains(recMetrics.Body.String(), "10.99.0.10") {
		t.Fatalf("/metrics failed or leaked URL: code=%d", recMetrics.Code)
	}

	// Authenticated GET /api/state includes full backend URLs.
	authStateReq := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	authStateReq.Header.Set("Authorization", "Bearer "+secretKey)
	recAuthState := httptest.NewRecorder()
	h.ServeHTTP(recAuthState, authStateReq)
	if recAuthState.Code != http.StatusOK {
		t.Fatalf("authenticated GET /api/state = %d", recAuthState.Code)
	}
	if !strings.Contains(recAuthState.Body.String(), "http://10.99.0.10:9001") {
		t.Fatalf("expected full backend URL for authenticated caller, got %s", recAuthState.Body.String())
	}
	var st StateResponse
	if err := json.Unmarshal(recAuthState.Body.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	if !st.AuthRequired || !st.Authenticated || st.RejectedNoHealthy != 3 || st.RateLimited != 2 || st.DroppedTotal != 5 {
		t.Fatalf("unexpected state response: %+v", st)
	}

	// Mutating endpoints must reject missing, malformed, and same-length wrong keys with 401.
	mutations := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/backends", `{"id":"b2","url":"http://127.0.0.1:9002"}`},
		{http.MethodDelete, "/api/backends/b1", ""},
		{http.MethodPost, "/api/backends/b1/weight", `{"weight":5}`},
		{http.MethodPost, "/api/backends/b1/drain", ""},
		{http.MethodPost, "/api/backends/b1/activate", ""},
		{http.MethodPost, "/api/algorithm", `{"algorithm":"least_connections"}`},
	}

	for _, m := range mutations {
		for _, authHeader := range []string{"", "Basic abc", "Bearer " + wrongSameLen} {
			req := httptest.NewRequest(m.method, m.path, bytes.NewBufferString(m.body))
			if authHeader != "" {
				req.Header.Set("Authorization", authHeader)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with auth=%q: status = %d, want 401", m.method, m.path, authHeader, rec.Code)
			}
		}
	}

	// Valid Bearer key succeeds on mutations.
	reqAdd := httptest.NewRequest(http.MethodPost, "/api/backends", bytes.NewBufferString(`{"id":"b2","url":"http://127.0.0.1:9002","weight":2}`))
	reqAdd.Header.Set("Authorization", "Bearer "+secretKey)
	recAdd := httptest.NewRecorder()
	h.ServeHTTP(recAdd, reqAdd)
	if recAdd.Code != http.StatusCreated {
		t.Fatalf("authenticated POST /api/backends = %d, body=%s", recAdd.Code, recAdd.Body.String())
	}

	reqWeight := httptest.NewRequest(http.MethodPost, "/api/backends/b2/weight", bytes.NewBufferString(`{"weight":7}`))
	reqWeight.Header.Set("Authorization", "Bearer "+secretKey)
	recWeight := httptest.NewRecorder()
	h.ServeHTTP(recWeight, reqWeight)
	if recWeight.Code != http.StatusOK {
		t.Fatalf("authenticated weight update = %d", recWeight.Code)
	}
	b2, _ := reg.Get("b2")
	if b2.Weight() != 7 {
		t.Fatalf("Weight = %d, want 7", b2.Weight())
	}

	reqAlg := httptest.NewRequest(http.MethodPost, "/api/algorithm", bytes.NewBufferString(`{"algorithm":"least_connections"}`))
	reqAlg.Header.Set("Authorization", "Bearer "+secretKey)
	recAlg := httptest.NewRecorder()
	h.ServeHTTP(recAlg, reqAlg)
	if recAlg.Code != http.StatusOK || sw.Algorithm() != "least_connections" {
		t.Fatalf("algorithm switch failed: status=%d alg=%q", recAlg.Code, sw.Algorithm())
	}

	// Admin key must NEVER appear in logs.
	if strings.Contains(logBuf.String(), secretKey) {
		t.Fatalf("secret admin key leaked into logs: %s", logBuf.String())
	}
}

func TestAsyncDrainRemoveIdempotentAndReactivateCancel(t *testing.T) {
	const secretKey = "test-key"
	h, reg, _, bus, _, _ := newTestAdminHandler(t, secretKey, 500*time.Millisecond)
	sub, unsub := bus.Subscribe()
	defer unsub()

	b1, _ := reg.Get("b1")
	// Simulate an active in-flight connection on b1.
	b1.IncActiveConns()

	// DELETE returns 202 Accepted immediately without blocking on active connection.
	start := time.Now()
	delReq := httptest.NewRequest(http.MethodDelete, "/api/backends/b1", nil)
	delReq.Header.Set("Authorization", "Bearer "+secretKey)
	recDel := httptest.NewRecorder()
	h.ServeHTTP(recDel, delReq)
	if recDel.Code != http.StatusAccepted {
		t.Fatalf("DELETE status = %d, want 202", recDel.Code)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("DELETE blocked for %v; expected immediate 202", time.Since(start))
	}
	if b1.State() != pool.StateDraining {
		t.Fatalf("state = %q, want draining", b1.State())
	}

	// Second DELETE on same backend is idempotent.
	delReq2 := httptest.NewRequest(http.MethodDelete, "/api/backends/b1", nil)
	delReq2.Header.Set("Authorization", "Bearer "+secretKey)
	recDel2 := httptest.NewRecorder()
	h.ServeHTTP(recDel2, delReq2)
	if recDel2.Code != http.StatusAccepted {
		t.Fatalf("second DELETE status = %d, want 202", recDel2.Code)
	}

	// Re-activating mid-drain cancels the drain-and-remove goroutine.
	actReq := httptest.NewRequest(http.MethodPost, "/api/backends/b1/activate", nil)
	actReq.Header.Set("Authorization", "Bearer "+secretKey)
	recAct := httptest.NewRecorder()
	h.ServeHTTP(recAct, actReq)
	if recAct.Code != http.StatusOK || b1.State() != pool.StateHealthy {
		t.Fatalf("activate failed: status=%d state=%q", recAct.Code, b1.State())
	}

	// Finish in-flight request and ensure b1 stays in registry because remove was canceled.
	b1.DecActiveConns()
	time.Sleep(60 * time.Millisecond)
	if _, ok := reg.Get("b1"); !ok {
		t.Fatal("b1 was removed even though it was re-activated mid-drain")
	}

	// Now delete again with an in-flight connection and let it drain cleanly -> drained -> removed.
	b1.IncActiveConns()
	delReq3 := httptest.NewRequest(http.MethodDelete, "/api/backends/b1", nil)
	delReq3.Header.Set("Authorization", "Bearer "+secretKey)
	recDel3 := httptest.NewRecorder()
	h.ServeHTTP(recDel3, delReq3)
	if recDel3.Code != http.StatusAccepted {
		t.Fatalf("third DELETE status = %d, want 202", recDel3.Code)
	}

	time.Sleep(40 * time.Millisecond)
	b1.DecActiveConns()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := reg.Get("b1"); !ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := reg.Get("b1"); ok {
		t.Fatal("expected b1 to be removed after draining completed")
	}

	// Verify draining -> drained -> removed events were emitted.
	var states []pool.State
	drainEventsDeadline := time.After(300 * time.Millisecond)
collect:
	for {
		select {
		case ev := <-sub:
			if ev.Type == events.TypeBackendState {
				states = append(states, ev.ToState)
			}
		case <-drainEventsDeadline:
			break collect
		}
	}
	var sawDraining, sawDrained, sawRemoved bool
	for _, s := range states {
		if s == pool.StateDraining {
			sawDraining = true
		}
		if s == pool.StateDrained {
			sawDrained = true
		}
		if s == "removed" {
			sawRemoved = true
		}
	}
	if !sawDraining || !sawDrained || !sawRemoved {
		t.Fatalf("expected draining, drained, removed events; got %v", states)
	}
}

func TestAsyncDrainTimeoutForcesRemoval(t *testing.T) {
	const secretKey = "test-key"
	h, reg, _, _, logBuf, _ := newTestAdminHandler(t, secretKey, 60*time.Millisecond)

	b1, _ := reg.Get("b1")
	b1.IncActiveConns() // never decremented -> forces drain timeout

	delReq := httptest.NewRequest(http.MethodDelete, "/api/backends/b1", nil)
	delReq.Header.Set("Authorization", "Bearer "+secretKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, delReq)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("DELETE status = %d, want 202", rec.Code)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := reg.Get("b1"); !ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := reg.Get("b1"); ok {
		t.Fatal("expected b1 to be forcibly removed after drain timeout")
	}

	h.Wait()
	logDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(logDeadline) && !strings.Contains(logBuf.String(), "drain timeout exceeded") {
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(logBuf.String(), "drain timeout exceeded") {
		t.Fatalf("expected drain timeout warning log, got: %s", logBuf.String())
	}
}
