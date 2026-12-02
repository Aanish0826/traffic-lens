package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"traffic-lens/internal/balancer"
	"traffic-lens/internal/events"
	"traffic-lens/internal/health"
	"traffic-lens/internal/metrics"
	"traffic-lens/internal/pool"
	"traffic-lens/internal/ratelimit"
)

const maxRetryBodyBytes = 10 << 20 // 10 MiB cap for buffering retryable request bodies.

var errAllHealthyTried = errors.New("all healthy backends already tried")

type (
	backendContextKey struct{}
	attemptContextKey struct{}
)

type attemptState struct {
	canRetry bool
	failed   bool
	err      error
}

type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusWriter) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	if !s.wroteHeader {
		s.status = http.StatusOK
		s.wroteHeader = true
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusWriter) Flush() {
	if fl, ok := s.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (s *statusWriter) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

// Options configures the reverse proxy handler.
type Options struct {
	DialTimeout        time.Duration
	RequestTimeout     time.Duration
	Transport          http.RoundTripper
	Registry           *pool.Registry
	Passive            *health.PassiveChecker
	Bus                *events.Bus
	Limiter            *ratelimit.Limiter
	Metrics            *metrics.Metrics
	Logger             *slog.Logger
	AlgorithmName      func() string
	ClientKeyHeader    string
	MaxRetries         int
	RetryNonIdempotent bool
}

// Handler proxies incoming HTTP requests to backends selected by a balancer.Strategy,
// with rate limiting, retries on idempotent methods, passive health reporting, metrics,
// structured logging, and non-blocking event emission.
type Handler struct {
	strategy           balancer.Strategy
	registry           *pool.Registry
	passive            *health.PassiveChecker
	bus                *events.Bus
	limiter            *ratelimit.Limiter
	metrics            *metrics.Metrics
	logger             *slog.Logger
	algorithmName      func() string
	clientKeyHeader    string
	requestTimeout     time.Duration
	maxRetries         int
	retryNonIdempotent bool
	rejectedNoHealthy  atomic.Uint64
	rateLimited        atomic.Uint64
	reqSeq             atomic.Uint64
	rp                 *httputil.ReverseProxy
}

// RejectedNoHealthy returns the count of requests rejected with 503 because no healthy backend existed.
func (h *Handler) RejectedNoHealthy() uint64 {
	return h.rejectedNoHealthy.Load()
}

// RateLimited returns the count of requests rejected with 429 by rate limiting.
func (h *Handler) RateLimited() uint64 {
	return h.rateLimited.Load()
}

// NewHandler creates a reverse proxy Handler with a custom Transport and ErrorHandler.
func NewHandler(strategy balancer.Strategy, opts Options) *Handler {
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 2 * time.Second
	}

	transport := opts.Transport
	if transport == nil {
		transport = &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   dialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          256,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}

	maxRetries := opts.MaxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}

	algFn := opts.AlgorithmName
	if algFn == nil {
		if sw, ok := strategy.(*balancer.Switcher); ok {
			algFn = sw.Algorithm
		} else {
			algFn = func() string { return "custom" }
		}
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}

	h := &Handler{
		strategy:           strategy,
		registry:           opts.Registry,
		passive:            opts.Passive,
		bus:                opts.Bus,
		limiter:            opts.Limiter,
		metrics:            opts.Metrics,
		logger:             logger,
		algorithmName:      algFn,
		clientKeyHeader:    strings.TrimSpace(opts.ClientKeyHeader),
		requestTimeout:     opts.RequestTimeout,
		maxRetries:         maxRetries,
		retryNonIdempotent: opts.RetryNonIdempotent,
	}

	h.rp = &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			backend, ok := pr.In.Context().Value(backendContextKey{}).(*pool.Backend)
			if !ok || backend == nil {
				return
			}
			pr.SetURL(backend.URL())
			if prior := pr.In.Header.Values("X-Forwarded-For"); len(prior) > 0 {
				pr.Out.Header["X-Forwarded-For"] = append([]string(nil), prior...)
			}
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if state, ok := r.Context().Value(attemptContextKey{}).(*attemptState); ok && state != nil {
				state.failed = true
				state.err = err
				if state.canRetry {
					return
				}
			}
			writeUpstreamError(w, r, err)
		},
	}

	return h
}

// ServeHTTP enforces rate limiting, selects a healthy backend, propagates context/timeouts,
// retries failed retryable requests on another healthy backend, tracks connections/latency,
// updates Prometheus metrics, logs structured fields, and emits telemetry events.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reqStart := time.Now()
	reqID := "req-" + strconv.FormatUint(h.reqSeq.Add(1), 36)
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	sw.Header().Set("X-Request-Id", reqID)

	var selectedBackendID string
	eventType := events.TypeRequest

	defer func() {
		elapsed := time.Since(reqStart)
		latencyMs := float64(elapsed.Microseconds()) / 1000.0

		if h.bus != nil {
			h.bus.Publish(events.Event{
				Type:      eventType,
				Timestamp: time.Now().UTC(),
				ClientKey: extractClientKey(r, h.clientKeyHeader),
				BackendID: selectedBackendID,
				LatencyMs: latencyMs,
				Status:    sw.status,
				Algorithm: h.algorithmName(),
			})
		}

		// Keep hot-path logging minimal: successful requests log at Debug only;
		// 429s, 503s, and errors log at Info/Warn.
		if sw.status >= http.StatusInternalServerError {
			h.logger.Warn("proxy request failed",
				slog.String("request_id", reqID),
				slog.String("backend_id", selectedBackendID),
				slog.Int("status", sw.status),
				slog.Float64("latency_ms", latencyMs),
			)
		} else if sw.status == http.StatusTooManyRequests || sw.status >= http.StatusBadRequest {
			h.logger.Info("proxy request rejected",
				slog.String("request_id", reqID),
				slog.String("backend_id", selectedBackendID),
				slog.Int("status", sw.status),
				slog.Float64("latency_ms", latencyMs),
			)
		} else if h.logger.Enabled(r.Context(), slog.LevelDebug) {
			h.logger.Debug("proxy request completed",
				slog.String("request_id", reqID),
				slog.String("backend_id", selectedBackendID),
				slog.Int("status", sw.status),
				slog.Float64("latency_ms", latencyMs),
			)
		}
	}()

	// Apply per-client rate limiting before backend selection.
	if h.limiter != nil {
		if allowed, retryAfter, _ := h.limiter.Allow(r); !allowed {
			eventType = events.TypeRateLimited
			h.rateLimited.Add(1)
			if h.metrics != nil {
				h.metrics.IncRateLimited()
				h.metrics.ObserveRequest("none", http.StatusTooManyRequests, time.Since(reqStart))
			}
			secs := int(math.Ceil(retryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			sw.Header().Set("Retry-After", strconv.Itoa(secs))
			http.Error(sw, "too many requests", http.StatusTooManyRequests)
			return
		}
	}

	ctx := r.Context()
	if h.requestTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.requestTimeout)
		defer cancel()
	}

	req := r.WithContext(ctx)

	maxAttempts := 1
	if h.maxRetries > 0 && (isIdempotentMethod(r.Method) || h.retryNonIdempotent) {
		maxAttempts = 1 + h.maxRetries
	}

	bodyBytes, canReplayBody, err := captureReplayBody(r, maxAttempts > 1)
	if err != nil {
		http.Error(sw, "failed to read request body", http.StatusBadRequest)
		return
	}
	if maxAttempts > 1 && !canReplayBody {
		maxAttempts = 1
	}

	tried := make(map[string]struct{}, maxAttempts)
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			if lastErr != nil {
				writeUpstreamError(sw, req, lastErr)
			} else {
				writeUpstreamError(sw, req, ctx.Err())
			}
			if h.metrics != nil {
				h.metrics.ObserveRequest(selectedBackendID, sw.status, time.Since(reqStart))
			}
			return
		}

		backend, err := h.nextUntriedBackend(req, tried)
		if err != nil {
			if attempt == 0 {
				if errors.Is(err, balancer.ErrNoHealthyBackends) {
					h.recordNoHealthy(sw, time.Since(reqStart))
					return
				}
				http.Error(sw, "bad gateway", http.StatusBadGateway)
				if h.metrics != nil {
					h.metrics.ObserveRequest("none", sw.status, time.Since(reqStart))
				}
				return
			}
			if h.noHealthyBackends() {
				h.recordNoHealthy(sw, time.Since(reqStart))
				return
			}
			writeUpstreamError(sw, req, lastErr)
			if h.metrics != nil {
				h.metrics.ObserveRequest(selectedBackendID, sw.status, time.Since(reqStart))
			}
			return
		}

		if attempt > 0 && h.metrics != nil {
			h.metrics.IncRetry()
		}

		selectedBackendID = backend.ID()

		attemptReq := req.Clone(ctx)
		if canReplayBody && bodyBytes != nil {
			attemptReq.Body = io.NopCloser(bytes.NewReader(bodyBytes))
			attemptReq.ContentLength = int64(len(bodyBytes))
		}

		state := &attemptState{
			canRetry: attempt < maxAttempts-1,
		}
		attemptCtx := context.WithValue(ctx, backendContextKey{}, backend)
		attemptCtx = context.WithValue(attemptCtx, attemptContextKey{}, state)
		attemptReq = attemptReq.WithContext(attemptCtx)

		backend.IncActiveConns()
		attemptStart := time.Now()
		h.rp.ServeHTTP(sw, attemptReq)
		attemptDur := time.Since(attemptStart)
		backend.DecActiveConns()
		backend.RecordLatency(attemptDur)
		backend.RecordRequest()

		if !state.failed {
			if h.passive != nil {
				h.passive.RecordSuccess(backend)
			}
			if h.metrics != nil {
				h.metrics.ObserveRequest(backend.ID(), sw.status, attemptDur)
			}
			return
		}

		if errors.Is(r.Context().Err(), context.Canceled) {
			return
		}

		if h.passive != nil {
			h.passive.RecordFailure(backend)
		}

		tried[backend.ID()] = struct{}{}
		lastErr = state.err

		if !state.canRetry {
			if h.metrics != nil {
				h.metrics.ObserveRequest(backend.ID(), sw.status, attemptDur)
			}
			return
		}
	}
}

func (h *Handler) recordNoHealthy(sw *statusWriter, dur time.Duration) {
	h.rejectedNoHealthy.Add(1)
	http.Error(sw, "service unavailable: no healthy backends", http.StatusServiceUnavailable)
	if h.metrics != nil {
		h.metrics.IncNoHealthyBackend()
		h.metrics.ObserveRequest("none", http.StatusServiceUnavailable, dur)
	}
}

// nextUntriedBackend selects a healthy, untried backend. Draining, drained, and
// down backends are strictly excluded from both initial and retry selection.
func (h *Handler) nextUntriedBackend(req *http.Request, tried map[string]struct{}) (*pool.Backend, error) {
	b, err := h.strategy.Next(req)
	if err != nil {
		return nil, err
	}
	if b.IsHealthy() {
		if _, seen := tried[b.ID()]; !seen {
			return b, nil
		}
	}
	if h.registry == nil {
		return nil, errAllHealthyTried
	}

	healthy := h.registry.Healthy()
	if len(healthy) == 0 {
		return nil, balancer.ErrNoHealthyBackends
	}

	for i := 0; i < len(healthy); i++ {
		cand, err := h.strategy.Next(req)
		if err != nil {
			return nil, err
		}
		if !cand.IsHealthy() {
			continue
		}
		if _, seen := tried[cand.ID()]; !seen {
			return cand, nil
		}
	}

	for _, cand := range healthy {
		if !cand.IsHealthy() {
			continue
		}
		if _, seen := tried[cand.ID()]; !seen {
			return cand, nil
		}
	}
	return nil, errAllHealthyTried
}

func (h *Handler) noHealthyBackends() bool {
	if h.registry != nil {
		return len(h.registry.Healthy()) == 0
	}
	return false
}

func extractClientKey(r *http.Request, header string) string {
	if header != "" {
		if v := strings.TrimSpace(r.Header.Get(header)); v != "" {
			return v
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func writeUpstreamError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && errors.Is(r.Context().Err(), context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
		return
	}
	http.Error(w, "bad gateway", http.StatusBadGateway)
}

func isIdempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func captureReplayBody(r *http.Request, wantReplay bool) ([]byte, bool, error) {
	if !wantReplay {
		return nil, false, nil
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil, true, nil
	}
	if r.ContentLength > maxRetryBodyBytes {
		return nil, false, nil
	}
	limited := io.LimitReader(r.Body, maxRetryBodyBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxRetryBodyBytes {
		r.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(data), r.Body),
			Closer: r.Body,
		}
		return nil, false, nil
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(data))
	return data, true, nil
}
