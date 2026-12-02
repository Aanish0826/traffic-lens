package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"traffic-lens/internal/admin"
	"traffic-lens/internal/balancer"
	"traffic-lens/internal/config"
	"traffic-lens/internal/events"
	"traffic-lens/internal/health"
	"traffic-lens/internal/metrics"
	"traffic-lens/internal/pool"
	"traffic-lens/internal/proxy"
	"traffic-lens/internal/ratelimit"
)

func main() {
	defaultConfigPath := os.Getenv("TRAFFICLENS_CONFIG")
	configPath := flag.String("config", defaultConfigPath, "Path to YAML configuration file")
	dashboardDir := flag.String("dashboard-dir", os.Getenv("TRAFFICLENS_DASHBOARD_DIR"), "Optional directory containing built dashboard static files")
	insecureDev := flag.Bool("insecure-dev", false, "Allow starting without TRAFFICLENS_ADMIN_KEY (unauthenticated admin API)")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load configuration: %v\n", err)
		os.Exit(1)
	}

	logger := newLogger(cfg.LogLevel, os.Stdout)
	if err := validateStartupAuth(cfg.AdminKey, *insecureDev, logger); err != nil {
		logger.Error("startup refused", slog.String("error", err.Error()))
		os.Exit(1)
	}

	if err := run(cfg, *dashboardDir, *insecureDev, logger); err != nil {
		logger.Error("server exited with error", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func validateStartupAuth(adminKey string, insecureDev bool, logger *slog.Logger) error {
	if adminKey != "" {
		return nil
	}
	if !insecureDev {
		return errors.New("TRAFFICLENS_ADMIN_KEY is required (or pass --insecure-dev for local development)")
	}
	if logger != nil {
		logger.Warn("INSECURE DEV MODE ENABLED: admin endpoints are unauthenticated because TRAFFICLENS_ADMIN_KEY is empty")
	}
	return nil
}

func newLogger(levelStr string, out io.Writer) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: lvl}))
}

func run(cfg config.Config, dashboardDir string, insecureDev bool, logger *slog.Logger) error {
	registry, err := buildRegistry(cfg.Backends)
	if err != nil {
		return fmt.Errorf("initialize backend pool: %w", err)
	}

	switcher, err := balancer.NewSwitcher(registry, cfg.Algorithm, balancer.ConsistentHashConfig{
		Header:       cfg.ConsistentHash.Header,
		VirtualNodes: cfg.ConsistentHash.VirtualNodes,
	})
	if err != nil {
		return fmt.Errorf("initialize balancer switcher: %w", err)
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	workerCtx, cancelWorkers := context.WithCancel(context.Background())
	defer cancelWorkers()

	busCtx, cancelBus := context.WithCancel(context.Background())
	defer cancelBus()

	hubCtx, cancelHub := context.WithCancel(context.Background())
	defer cancelHub()

	bus := events.NewBus(2048, 256)
	go bus.Run(busCtx)

	promMetrics := metrics.New()

	var limiter *ratelimit.Limiter
	if cfg.RateLimit.Enabled {
		limiter, err = ratelimit.NewLimiter(ratelimit.Options{
			Rate:           cfg.RateLimit.Rate,
			Burst:          cfg.RateLimit.Burst,
			IdleTTL:        cfg.RateLimit.IdleTTL,
			MaxBuckets:     cfg.RateLimit.MaxBuckets,
			TrustedProxies: cfg.RateLimit.TrustedProxies,
		})
		if err != nil {
			return fmt.Errorf("initialize rate limiter: %w", err)
		}
		go limiter.Run(workerCtx)
	}

	emitStateChange := func(source string) health.StateChangeFunc {
		return func(id string, from, to pool.State) {
			logger.Info("backend health state changed",
				slog.String("source", source),
				slog.String("backend_id", id),
				slog.String("from_state", string(from)),
				slog.String("to_state", string(to)),
			)
			bus.Publish(events.Event{
				Type:      events.TypeBackendState,
				Timestamp: time.Now().UTC(),
				BackendID: id,
				FromState: from,
				ToState:   to,
			})
		}
	}

	var passive *health.PassiveChecker
	if cfg.HealthCheck.Passive.Enabled {
		passive = health.NewPassiveChecker(registry, health.PassiveOptions{
			MaxFailures:   cfg.HealthCheck.Passive.MaxFailures,
			Cooldown:      cfg.HealthCheck.Passive.Cooldown,
			OnStateChange: emitStateChange("passive_health"),
		})
		go passive.Run(workerCtx)
	}

	if cfg.HealthCheck.Active.Enabled {
		active := health.NewActiveChecker(registry, health.ActiveOptions{
			Path:               cfg.HealthCheck.Active.Path,
			Interval:           cfg.HealthCheck.Active.Interval,
			Timeout:            cfg.HealthCheck.Active.Timeout,
			UnhealthyThreshold: cfg.HealthCheck.Active.UnhealthyThreshold,
			HealthyThreshold:   cfg.HealthCheck.Active.HealthyThreshold,
			OnStateChange:      emitStateChange("active_health"),
		})
		go active.Run(workerCtx)
	}

	proxyHandler := proxy.NewHandler(switcher, proxy.Options{
		DialTimeout:        cfg.DialTimeout,
		RequestTimeout:     cfg.RequestTimeout,
		Registry:           registry,
		Passive:            passive,
		Bus:                bus,
		Limiter:            limiter,
		Metrics:            promMetrics,
		Logger:             logger,
		AlgorithmName:      switcher.Algorithm,
		ClientKeyHeader:    cfg.ConsistentHash.Header,
		MaxRetries:         cfg.Retry.MaxRetries,
		RetryNonIdempotent: cfg.Retry.RetryNonIdempotent,
	})

	hub := events.NewHub(bus, func() events.Event {
		return admin.BuildSnapshot(registry, switcher, false, proxyHandler)
	}, events.HubOptions{
		AllowedOrigins: cfg.WSAllowedOrigins,
	})
	go hub.Run(hubCtx, 500*time.Millisecond)

	adminHandler := admin.NewHandler(admin.Options{
		Registry:      registry,
		Switcher:      switcher,
		Bus:           bus,
		Hub:           hub,
		ProxyStats:    proxyHandler,
		Metrics:       promMetrics,
		AdminKey:      cfg.AdminKey,
		AllowInsecure: insecureDev,
		DrainTimeout:  cfg.DrainTimeout,
		Logger:        logger,
		ShutdownCtx:   workerCtx,
		DashboardDir:  dashboardDir,
	})

	proxySrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           proxyHandler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	adminSrv := &http.Server{
		Addr:              cfg.AdminAddr,
		Handler:           adminHandler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 2)
	var srvWG sync.WaitGroup
	srvWG.Add(2)

	go func() {
		defer srvWG.Done()
		logger.Info("proxy server listening",
			slog.String("addr", cfg.ListenAddr),
			slog.String("algorithm", cfg.Algorithm),
			slog.Int("backends", len(cfg.Backends)),
		)
		if err := proxySrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("proxy server: %w", err)
		}
	}()

	go func() {
		defer srvWG.Done()
		logger.Info("admin server listening",
			slog.String("addr", cfg.AdminAddr),
			slog.Bool("auth_enabled", cfg.AdminKey != ""),
		)
		if err := adminSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("admin server: %w", err)
		}
	}()

	select {
	case <-sigCtx.Done():
		logger.Info("shutdown signal received; draining connections")
	case err := <-errCh:
		cancelWorkers()
		cancelBus()
		cancelHub()
		return err
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()

	// 1. Stop accepting new proxy connections and wait for in-flight proxy requests to finish.
	if err := proxySrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("proxy server shutdown error", slog.String("error", err.Error()))
	}

	// 2. Stop background health checkers, rate-limiter eviction, and pending drain goroutines.
	cancelWorkers()
	adminHandler.Wait()

	// 3. Flush queued events on the bus, then close WebSocket hub and admin HTTP server.
	cancelBus()
	bus.WaitFlush(shutdownCtx)
	cancelHub()
	hub.WaitClosed(shutdownCtx)

	if err := adminSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("admin server shutdown error", slog.String("error", err.Error()))
	}

	srvWG.Wait()
	logger.Info("shutdown complete")
	return nil
}

func buildRegistry(backends []config.BackendConfig) (*pool.Registry, error) {
	items := make([]*pool.Backend, 0, len(backends))
	for _, b := range backends {
		parsed, err := url.Parse(b.URL)
		if err != nil {
			return nil, fmt.Errorf("parse backend %q URL: %w", b.ID, err)
		}
		backend, err := pool.NewBackend(b.ID, parsed, b.Weight)
		if err != nil {
			return nil, err
		}
		items = append(items, backend)
	}
	return pool.NewRegistry(items...)
}
