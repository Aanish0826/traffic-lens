package metrics

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"traffic-lens/internal/pool"
)

func TestMetricsExposeExpectedSeriesAndHygiene(t *testing.T) {
	u1, _ := url.Parse("http://127.0.0.1:9001")
	u2, _ := url.Parse("http://127.0.0.1:9002")
	b1, _ := pool.NewBackend("backend-1", u1, 1)
	b2, _ := pool.NewBackend("backend-2", u2, 1)
	_ = b2.SetState(pool.StateDown)
	b1.IncActiveConns()
	reg, _ := pool.NewRegistry(b1, b2)

	m := New()
	m.ObserveRequest("backend-1", http.StatusOK, 12*time.Millisecond)
	m.ObserveRequest("backend-2", http.StatusBadGateway, 5*time.Millisecond)
	m.IncRetry()
	m.IncRateLimited()
	m.IncNoHealthyBackend()

	h := m.Handler(func() {
		m.Sync(reg, 7, 2)
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	expected := []string{
		`requests_total{backend="backend-1",status="200"} 1`,
		`requests_total{backend="backend-2",status="502"} 1`,
		`request_duration_seconds_count{backend="backend-1"} 1`,
		`active_connections{backend="backend-1"} 1`,
		`backend_up{backend="backend-1"} 1`,
		`backend_up{backend="backend-2"} 0`,
		`rate_limited_total 1`,
		`no_healthy_backend_total 1`,
		`event_bus_dropped_total 7`,
		`websocket_clients 2`,
		`retries_total 1`,
	}
	for _, want := range expected {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %q in /metrics output:\n%s", want, body)
		}
	}

	// Enforce low-cardinality label hygiene across all gathered metric families.
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	allowedLabels := map[string]bool{
		"backend": true,
		"status":  true,
	}
	for _, fam := range families {
		for _, metric := range fam.GetMetric() {
			for _, lp := range metric.GetLabel() {
				if !allowedLabels[lp.GetName()] {
					t.Fatalf("forbidden high-cardinality label %q on metric %q", lp.GetName(), fam.GetName())
				}
			}
		}
	}
}
