package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"traffic-lens/internal/pool"
)

// Metrics owns an isolated Prometheus registry exposing Traffic-Lens series
// with strictly low-cardinality labels (backend, status).
type Metrics struct {
	registry              *prometheus.Registry
	requestsTotal         *prometheus.CounterVec
	requestDuration       *prometheus.HistogramVec
	activeConnections     *prometheus.GaugeVec
	backendUp             *prometheus.GaugeVec
	rateLimitedTotal      prometheus.Counter
	noHealthyBackendTotal prometheus.Counter
	eventBusDroppedTotal  prometheus.Gauge
	websocketClients      prometheus.Gauge
	retriesTotal          prometheus.Counter
}

// New constructs a Metrics instance backed by a dedicated non-global Prometheus registry.
func New() *Metrics {
	reg := prometheus.NewRegistry()

	m := &Metrics{
		registry: reg,
		requestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "requests_total",
			Help: "Total HTTP requests processed by backend and status code.",
		}, []string{"backend", "status"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "request_duration_seconds",
			Help:    "Upstream request duration in seconds per backend.",
			Buckets: prometheus.DefBuckets,
		}, []string{"backend"}),
		activeConnections: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "active_connections",
			Help: "Current number of in-flight requests per backend.",
		}, []string{"backend"}),
		backendUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "backend_up",
			Help: "Whether a backend is healthy (1) or unavailable (0).",
		}, []string{"backend"}),
		rateLimitedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "rate_limited_total",
			Help: "Total requests rejected with HTTP 429 due to rate limiting.",
		}),
		noHealthyBackendTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "no_healthy_backend_total",
			Help: "Total requests rejected with HTTP 503 because no healthy backend existed.",
		}),
		eventBusDroppedTotal: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "event_bus_dropped_total",
			Help: "Total telemetry events dropped by the bounded event bus and WebSocket hub.",
		}),
		websocketClients: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "websocket_clients",
			Help: "Current number of connected dashboard WebSocket clients.",
		}),
		retriesTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "retries_total",
			Help: "Total upstream request retry attempts.",
		}),
	}

	reg.MustRegister(
		m.requestsTotal,
		m.requestDuration,
		m.activeConnections,
		m.backendUp,
		m.rateLimitedTotal,
		m.noHealthyBackendTotal,
		m.eventBusDroppedTotal,
		m.websocketClients,
		m.retriesTotal,
	)

	return m
}

// ObserveRequest records a completed request attempt against a backend.
func (m *Metrics) ObserveRequest(backendID string, status int, duration time.Duration) {
	if backendID == "" {
		backendID = "none"
	}
	m.requestsTotal.WithLabelValues(backendID, strconv.Itoa(status)).Inc()
	m.requestDuration.WithLabelValues(backendID).Observe(duration.Seconds())
}

// IncRetry increments retries_total.
func (m *Metrics) IncRetry() {
	m.retriesTotal.Inc()
}

// IncRateLimited increments rate_limited_total.
func (m *Metrics) IncRateLimited() {
	m.rateLimitedTotal.Inc()
}

// IncNoHealthyBackend increments no_healthy_backend_total.
func (m *Metrics) IncNoHealthyBackend() {
	m.noHealthyBackendTotal.Inc()
}

// Sync refreshes gauge series from live pool, event bus/hub, and WebSocket counts.
func (m *Metrics) Sync(poolReg *pool.Registry, droppedEvents uint64, wsClients int) {
	m.eventBusDroppedTotal.Set(float64(droppedEvents))
	m.websocketClients.Set(float64(wsClients))

	if poolReg == nil {
		return
	}
	m.activeConnections.Reset()
	m.backendUp.Reset()
	for _, snap := range poolReg.Snapshots() {
		m.activeConnections.WithLabelValues(snap.ID).Set(float64(snap.ActiveConns))
		up := 0.0
		if snap.State == pool.StateHealthy {
			up = 1.0
		}
		m.backendUp.WithLabelValues(snap.ID).Set(up)
	}
}

// Registry returns the underlying isolated Prometheus registry.
func (m *Metrics) Registry() *prometheus.Registry {
	return m.registry
}

// Handler returns an HTTP handler that syncs live gauges before rendering Prometheus metrics.
func (m *Metrics) Handler(syncFn func()) http.Handler {
	promHandler := promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if syncFn != nil {
			syncFn()
		}
		promHandler.ServeHTTP(w, r)
	})
}
