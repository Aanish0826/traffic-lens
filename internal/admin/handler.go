package admin

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"traffic-lens/internal/balancer"
	"traffic-lens/internal/events"
	"traffic-lens/internal/metrics"
	"traffic-lens/internal/pool"
)

const defaultDrainTimeout = 30 * time.Second

// ProxyStatsProvider exposes proxy-level rejection counters for telemetry snapshots.
type ProxyStatsProvider interface {
	RejectedNoHealthy() uint64
	RateLimited() uint64
}

// Options configures the control and live telemetry HTTP handler.
type Options struct {
	Registry      *pool.Registry
	Switcher      *balancer.Switcher
	Bus           *events.Bus
	Hub           *events.Hub
	ProxyStats    ProxyStatsProvider
	Metrics       *metrics.Metrics
	AdminKey      string
	AllowInsecure bool
	DrainTimeout  time.Duration
	Logger        *slog.Logger
	ShutdownCtx   context.Context
	DashboardDir  string
}

type drainTask struct {
	cancel      context.CancelFunc
	removeAfter bool
}

// StateResponse wraps events.Event with authentication status for the dashboard.
type StateResponse struct {
	events.Event
	AuthRequired  bool `json:"auth_required"`
	Authenticated bool `json:"authenticated"`
}

// Handler serves runtime control endpoints (/api/*), Prometheus metrics (/metrics),
// and the WebSocket stream (/ws).
type Handler struct {
	registry      *pool.Registry
	switcher      *balancer.Switcher
	bus           *events.Bus
	hub           *events.Hub
	proxyStats    ProxyStatsProvider
	metrics       *metrics.Metrics
	adminKey      string
	allowInsecure bool
	drainTimeout  time.Duration
	logger        *slog.Logger
	baseCtx       context.Context
	mux           *http.ServeMux

	drainMu  sync.Mutex
	draining map[string]drainTask
	wg       sync.WaitGroup
}

// NewHandler constructs the control/dashboard HTTP handler.
func NewHandler(opts Options) *Handler {
	drainTimeout := opts.DrainTimeout
	if drainTimeout <= 0 {
		drainTimeout = defaultDrainTimeout
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	baseCtx := opts.ShutdownCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	h := &Handler{
		registry:      opts.Registry,
		switcher:      opts.Switcher,
		bus:           opts.Bus,
		hub:           opts.Hub,
		proxyStats:    opts.ProxyStats,
		metrics:       opts.Metrics,
		adminKey:      opts.AdminKey,
		allowInsecure: opts.AllowInsecure,
		drainTimeout:  drainTimeout,
		logger:        logger,
		baseCtx:       baseCtx,
		mux:           http.NewServeMux(),
		draining:      make(map[string]drainTask),
	}

	// Public read-only endpoints (backend URLs are redacted unless authenticated).
	h.mux.HandleFunc("GET /api/state", h.handleState)
	h.mux.HandleFunc("GET /api/backends", h.handleListBackends)

	if h.hub != nil {
		h.mux.HandleFunc("GET /ws", h.hub.ServeWS)
	}
	if h.metrics != nil {
		h.mux.Handle("GET /metrics", h.metrics.Handler(func() {
			var dropped uint64
			var wsClients int
			if h.hub != nil {
				dropped = h.hub.Dropped()
				wsClients = h.hub.ClientCount()
			} else if h.bus != nil {
				dropped = h.bus.Dropped()
			}
			h.metrics.Sync(h.registry, dropped, wsClients)
		}))
	}

	// Mutating endpoints require valid Bearer auth (fail-closed unless AllowInsecure).
	h.mux.HandleFunc("POST /api/backends", h.requireAuth(h.handleAddBackend))
	h.mux.HandleFunc("DELETE /api/backends/{id}", h.requireAuth(h.handleRemoveBackend))
	h.mux.HandleFunc("POST /api/backends/{id}/weight", h.requireAuth(h.handleSetWeight))
	h.mux.HandleFunc("PUT /api/backends/{id}/weight", h.requireAuth(h.handleSetWeight))
	h.mux.HandleFunc("POST /api/backends/{id}/drain", h.requireAuth(h.handleDrainBackend))
	h.mux.HandleFunc("POST /api/backends/{id}/activate", h.requireAuth(h.handleActivateBackend))
	h.mux.HandleFunc("POST /api/algorithm", h.requireAuth(h.handleSetAlgorithm))

	if opts.DashboardDir != "" {
		if info, err := os.Stat(opts.DashboardDir); err == nil && info.IsDir() {
			h.mux.Handle("/", spaFileServer(opts.DashboardDir))
		}
	}

	return h
}

// ServeHTTP dispatches admin, metrics, WebSocket, and optional dashboard static routes
// without permissive CORS headers.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

// Wait blocks until all background drain/remove goroutines have exited.
func (h *Handler) Wait() {
	h.wg.Wait()
}

func (h *Handler) hasValidKey(r *http.Request) bool {
	if h.adminKey == "" {
		return false
	}
	auth := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok {
		return false
	}
	if len(token) != len(h.adminKey) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(h.adminKey)) == 1
}

func (h *Handler) canMutate(r *http.Request) bool {
	if h.adminKey != "" {
		return h.hasValidKey(r)
	}
	return h.allowInsecure
}

func (h *Handler) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.canMutate(r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

// BuildSnapshot constructs a snapshot Event from the current registry and switcher.
// Backend URLs are omitted unless includeURLs is true.
func BuildSnapshot(registry *pool.Registry, switcher *balancer.Switcher, includeURLs bool, stats ...ProxyStatsProvider) events.Event {
	snaps := registry.Snapshots()
	backends := make([]events.BackendTelemetry, len(snaps))
	for i, s := range snaps {
		bt := events.BackendTelemetry{
			ID:            s.ID,
			Weight:        s.Weight,
			State:         s.State,
			ActiveConns:   s.ActiveConns,
			RPS:           s.RPS,
			AvgLatencyMs:  float64(s.Latency.Avg.Microseconds()) / 1000.0,
			P50LatencyMs:  float64(s.Latency.P50.Microseconds()) / 1000.0,
			P95LatencyMs:  float64(s.Latency.P95.Microseconds()) / 1000.0,
			TotalRequests: s.Latency.Count,
		}
		if includeURLs {
			bt.URL = s.URL
		}
		backends[i] = bt
	}
	alg := ""
	if switcher != nil {
		alg = switcher.Algorithm()
	}
	var rejectedNoHealthy, rateLimited uint64
	for _, st := range stats {
		if st != nil {
			rejectedNoHealthy += st.RejectedNoHealthy()
			rateLimited += st.RateLimited()
		}
	}
	return events.Event{
		Type:              events.TypeSnapshot,
		Timestamp:         time.Now().UTC(),
		Algorithm:         alg,
		RejectedNoHealthy: rejectedNoHealthy,
		RateLimited:       rateLimited,
		DroppedTotal:      rejectedNoHealthy + rateLimited,
		Backends:          backends,
	}
}

func (h *Handler) handleState(w http.ResponseWriter, r *http.Request) {
	includeURLs := h.hasValidKey(r)
	snap := BuildSnapshot(h.registry, h.switcher, includeURLs, h.proxyStats)
	if h.hub != nil {
		snap.DroppedEvents = h.hub.Dropped()
	} else if h.bus != nil {
		snap.DroppedEvents = h.bus.Dropped()
	}
	snap.DroppedTotal = snap.DroppedEvents + snap.RejectedNoHealthy + snap.RateLimited

	writeJSON(w, http.StatusOK, StateResponse{
		Event:         snap,
		AuthRequired:  h.adminKey != "" || !h.allowInsecure,
		Authenticated: h.canMutate(r),
	})
}

func (h *Handler) handleListBackends(w http.ResponseWriter, r *http.Request) {
	includeURLs := h.hasValidKey(r)
	snap := BuildSnapshot(h.registry, h.switcher, includeURLs, h.proxyStats)
	writeJSON(w, http.StatusOK, map[string]any{
		"backends": snap.Backends,
	})
}

func (h *Handler) handleAddBackend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID     string `json:"id"`
		URL    string `json:"url"`
		Weight int    `json:"weight"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	body.ID = strings.TrimSpace(body.ID)
	body.URL = strings.TrimSpace(body.URL)
	if body.Weight == 0 {
		body.Weight = 1
	}

	parsed, err := url.Parse(body.URL)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid backend URL")
		return
	}
	backend, err := pool.NewBackend(body.ID, parsed, body.Weight)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.registry.Add(backend); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pool.ErrDuplicateBackend) {
			status = http.StatusConflict
		}
		writeJSONError(w, status, err.Error())
		return
	}

	h.publishStateChange(backend.ID(), "", pool.StateHealthy)
	writeJSON(w, http.StatusCreated, backend.Snapshot())
}

func (h *Handler) handleSetWeight(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, ok := h.registry.Get(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "backend not found")
		return
	}
	var body struct {
		Weight int `json:"weight"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if err := b.SetWeight(body.Weight); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.logger.Info("backend weight updated", slog.String("backend_id", id), slog.Int("weight", body.Weight))
	writeJSON(w, http.StatusOK, b.Snapshot())
}

// handleRemoveBackend starts an asynchronous, idempotent drain-then-remove
// workflow and immediately returns 202 Accepted.
func (h *Handler) handleRemoveBackend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.startAsyncDrain(id, true); err != nil {
		if errors.Is(err, pool.ErrBackendNotFound) {
			writeJSONError(w, http.StatusNotFound, "backend not found")
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{
		"status":     "draining",
		"backend_id": id,
	})
}

func (h *Handler) handleDrainBackend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := h.startAsyncDrain(id, false); err != nil {
		if errors.Is(err, pool.ErrBackendNotFound) {
			writeJSONError(w, http.StatusNotFound, "backend not found")
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	b, ok := h.registry.Get(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "backend not found")
		return
	}
	writeJSON(w, http.StatusOK, b.Snapshot())
}

func (h *Handler) handleActivateBackend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	h.drainMu.Lock()
	if task, exists := h.draining[id]; exists {
		task.cancel()
		delete(h.draining, id)
	}
	b, ok := h.registry.Get(id)
	if !ok {
		h.drainMu.Unlock()
		writeJSONError(w, http.StatusNotFound, "backend not found")
		return
	}
	prev := b.State()
	err := b.SetState(pool.StateHealthy)
	h.drainMu.Unlock()

	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if prev != pool.StateHealthy {
		h.publishStateChange(id, prev, pool.StateHealthy)
	}
	writeJSON(w, http.StatusOK, b.Snapshot())
}

func (h *Handler) startAsyncDrain(id string, removeAfter bool) error {
	h.drainMu.Lock()
	b, ok := h.registry.Get(id)
	if !ok {
		h.drainMu.Unlock()
		return pool.ErrBackendNotFound
	}

	if existing, running := h.draining[id]; running {
		if existing.removeAfter || !removeAfter {
			// Idempotent: drain-to-remove already running, or drain already running.
			h.drainMu.Unlock()
			return nil
		}
		// Upgrade drain-only task to drain-then-remove.
		existing.cancel()
		delete(h.draining, id)
	}

	prev := b.State()
	if prev != pool.StateDraining && prev != pool.StateDrained {
		if err := b.SetState(pool.StateDraining); err != nil {
			h.drainMu.Unlock()
			return err
		}
		h.publishStateChange(id, prev, pool.StateDraining)
	}

	drainCtx, cancel := context.WithCancel(h.baseCtx)
	h.draining[id] = drainTask{cancel: cancel, removeAfter: removeAfter}
	h.wg.Add(1)
	h.drainMu.Unlock()

	go h.runDrain(drainCtx, cancel, b, removeAfter)
	return nil
}

func (h *Handler) runDrain(ctx context.Context, selfCancel context.CancelFunc, b *pool.Backend, removeAfter bool) {
	defer h.wg.Done()
	defer selfCancel()

	id := b.ID()
	deadline := time.Now().Add(h.drainTimeout)
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()

	finish := func(forced bool) {
		h.drainMu.Lock()
		if ctx.Err() != nil {
			h.drainMu.Unlock()
			return
		}
		delete(h.draining, id)
		h.drainMu.Unlock()

		if !forced {
			prev := b.State()
			if prev != pool.StateDrained {
				_ = b.SetState(pool.StateDrained)
				h.publishStateChange(id, prev, pool.StateDrained)
			}
		} else {
			h.logger.Warn("drain timeout exceeded; forcibly removing backend",
				slog.String("backend_id", id),
				slog.Int64("active_conns", b.ActiveConns()),
			)
		}

		if removeAfter {
			cur := b.State()
			if err := h.registry.Remove(id); err == nil {
				h.publishStateChange(id, cur, "removed")
			}
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		if b.ActiveConns() <= 0 {
			finish(false)
			return
		}
		if time.Now().After(deadline) {
			if removeAfter {
				finish(true)
			} else {
				h.drainMu.Lock()
				delete(h.draining, id)
				h.drainMu.Unlock()
				h.logger.Warn("drain timeout exceeded while connections still active",
					slog.String("backend_id", id),
					slog.Int64("active_conns", b.ActiveConns()),
				)
			}
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (h *Handler) handleSetAlgorithm(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Algorithm string `json:"algorithm"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	alg := strings.TrimSpace(body.Algorithm)
	if err := h.switcher.SetAlgorithm(alg); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.logger.Info("balancing algorithm switched", slog.String("algorithm", alg))
	if h.bus != nil {
		h.bus.Publish(events.Event{
			Type:      events.TypeAlgorithm,
			Timestamp: time.Now().UTC(),
			Algorithm: alg,
		})
	}
	writeJSON(w, http.StatusOK, map[string]string{"algorithm": alg})
}

func (h *Handler) publishStateChange(id string, from, to pool.State) {
	h.logger.Info("backend state changed",
		slog.String("backend_id", id),
		slog.String("from_state", string(from)),
		slog.String("to_state", string(to)),
	)
	if h.bus != nil {
		h.bus.Publish(events.Event{
			Type:      events.TypeBackendState,
			Timestamp: time.Now().UTC(),
			BackendID: id,
			FromState: from,
			ToState:   to,
		})
	}
}

func spaFileServer(dir string) http.Handler {
	fs := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(filepath.Clean(r.URL.Path), string(filepath.Separator))
		target := filepath.Join(dir, rel)
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			fs.ServeHTTP(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, "index.html"))
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
