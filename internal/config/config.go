package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	AlgorithmRoundRobin         = "round_robin"
	AlgorithmWeightedRoundRobin = "weighted_round_robin"
	AlgorithmLeastConnections   = "least_connections"
	AlgorithmConsistentHash     = "consistent_hash"
)

// Config holds the runtime configuration for Traffic-Lens.
type Config struct {
	ListenAddr       string               `yaml:"listen_addr"`
	AdminAddr        string               `yaml:"admin_addr"`
	AdminKey         string               `yaml:"admin_key"`
	WSAllowedOrigins []string             `yaml:"ws_allowed_origins"`
	Algorithm        string               `yaml:"algorithm"`
	LogLevel         string               `yaml:"log_level"`
	RequestTimeout   time.Duration        `yaml:"request_timeout"`
	DialTimeout      time.Duration        `yaml:"dial_timeout"`
	DrainTimeout     time.Duration        `yaml:"drain_timeout"`
	ConsistentHash   ConsistentHashConfig `yaml:"consistent_hash"`
	HealthCheck      HealthCheckConfig    `yaml:"health_check"`
	Retry            RetryConfig          `yaml:"retry"`
	RateLimit        RateLimitConfig      `yaml:"rate_limit"`
	Backends         []BackendConfig      `yaml:"backends"`
}

// ConsistentHashConfig configures consistent hashing key extraction and ring density.
type ConsistentHashConfig struct {
	Header       string `yaml:"header"`
	VirtualNodes int    `yaml:"virtual_nodes"`
}

// HealthCheckConfig configures active and passive health checking.
type HealthCheckConfig struct {
	Active  ActiveHealthConfig  `yaml:"active"`
	Passive PassiveHealthConfig `yaml:"passive"`
}

// ActiveHealthConfig configures periodic HTTP health probes.
type ActiveHealthConfig struct {
	Enabled            bool          `yaml:"enabled"`
	Path               string        `yaml:"path"`
	Interval           time.Duration `yaml:"interval"`
	Timeout            time.Duration `yaml:"timeout"`
	UnhealthyThreshold int           `yaml:"unhealthy_threshold"`
	HealthyThreshold   int           `yaml:"healthy_threshold"`
}

// PassiveHealthConfig configures failure-based circuit ejection and cooldown.
type PassiveHealthConfig struct {
	Enabled     bool          `yaml:"enabled"`
	MaxFailures int           `yaml:"max_failures"`
	Cooldown    time.Duration `yaml:"cooldown"`
}

// RetryConfig configures automatic upstream request retries.
type RetryConfig struct {
	MaxRetries         int  `yaml:"max_retries"`
	RetryNonIdempotent bool `yaml:"retry_non_idempotent"`
}

// RateLimitConfig configures per-client IP token-bucket rate limiting.
type RateLimitConfig struct {
	Enabled        bool          `yaml:"enabled"`
	Rate           float64       `yaml:"rate"`
	Burst          int           `yaml:"burst"`
	IdleTTL        time.Duration `yaml:"idle_ttl"`
	MaxBuckets     int           `yaml:"max_buckets"`
	TrustedProxies []string      `yaml:"trusted_proxies"`
}

// BackendConfig defines a single upstream backend server.
type BackendConfig struct {
	ID     string `yaml:"id"`
	URL    string `yaml:"url"`
	Weight int    `yaml:"weight"`
}

// Default returns a Config populated with sensible defaults.
func Default() Config {
	return Config{
		ListenAddr:     ":8080",
		AdminAddr:      "127.0.0.1:8081",
		Algorithm:      AlgorithmRoundRobin,
		LogLevel:       "info",
		RequestTimeout: 10 * time.Second,
		DialTimeout:    2 * time.Second,
		DrainTimeout:   30 * time.Second,
		ConsistentHash: ConsistentHashConfig{
			VirtualNodes: 150,
		},
		HealthCheck: HealthCheckConfig{
			Active: ActiveHealthConfig{
				Enabled:            true,
				Path:               "/health",
				Interval:           5 * time.Second,
				Timeout:            2 * time.Second,
				UnhealthyThreshold: 3,
				HealthyThreshold:   2,
			},
			Passive: PassiveHealthConfig{
				Enabled:     true,
				MaxFailures: 3,
				Cooldown:    10 * time.Second,
			},
		},
		Retry: RetryConfig{
			MaxRetries:         2,
			RetryNonIdempotent: false,
		},
		RateLimit: RateLimitConfig{
			Enabled:    false,
			Rate:       100,
			Burst:      200,
			IdleTTL:    5 * time.Minute,
			MaxBuckets: 10000,
		},
	}
}

// Load reads configuration from a YAML file (when path is non-empty),
// applies environment variable overrides, and validates the result.
func Load(path string) (Config, error) {
	cfg := Default()

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read config file %q: %w", path, err)
		}
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config file %q: %w", path, err)
		}
	}

	if err := applyEnvOverrides(&cfg); err != nil {
		return Config{}, err
	}

	for i := range cfg.Backends {
		if cfg.Backends[i].ID == "" {
			cfg.Backends[i].ID = fmt.Sprintf("backend-%d", i+1)
		}
		if cfg.Backends[i].Weight == 0 {
			cfg.Backends[i].Weight = 1
		}
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func applyEnvOverrides(cfg *Config) error {
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_LISTEN_ADDR")); v != "" {
		cfg.ListenAddr = v
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_ADMIN_ADDR")); v != "" {
		cfg.AdminAddr = v
	}
	if v := os.Getenv("TRAFFICLENS_ADMIN_KEY"); v != "" {
		cfg.AdminKey = v
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_WS_ALLOWED_ORIGINS")); v != "" {
		cfg.WSAllowedOrigins = splitCSV(v)
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_ALGORITHM")); v != "" {
		cfg.Algorithm = v
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_LOG_LEVEL")); v != "" {
		cfg.LogLevel = strings.ToLower(v)
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_REQUEST_TIMEOUT")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_REQUEST_TIMEOUT %q: %w", v, err)
		}
		cfg.RequestTimeout = d
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_DIAL_TIMEOUT")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_DIAL_TIMEOUT %q: %w", v, err)
		}
		cfg.DialTimeout = d
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_DRAIN_TIMEOUT")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_DRAIN_TIMEOUT %q: %w", v, err)
		}
		cfg.DrainTimeout = d
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_HASH_HEADER")); v != "" {
		cfg.ConsistentHash.Header = v
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_MAX_RETRIES")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_MAX_RETRIES %q: %w", v, err)
		}
		cfg.Retry.MaxRetries = n
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_ACTIVE_HEALTH_ENABLED")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_ACTIVE_HEALTH_ENABLED %q: %w", v, err)
		}
		cfg.HealthCheck.Active.Enabled = b
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_PASSIVE_HEALTH_ENABLED")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_PASSIVE_HEALTH_ENABLED %q: %w", v, err)
		}
		cfg.HealthCheck.Passive.Enabled = b
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_RATE_LIMIT_ENABLED")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_RATE_LIMIT_ENABLED %q: %w", v, err)
		}
		cfg.RateLimit.Enabled = b
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_RATE_LIMIT_RATE")); v != "" {
		r, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_RATE_LIMIT_RATE %q: %w", v, err)
		}
		cfg.RateLimit.Rate = r
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_RATE_LIMIT_BURST")); v != "" {
		b, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_RATE_LIMIT_BURST %q: %w", v, err)
		}
		cfg.RateLimit.Burst = b
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_RATE_LIMIT_MAX_BUCKETS")); v != "" {
		m, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_RATE_LIMIT_MAX_BUCKETS %q: %w", v, err)
		}
		cfg.RateLimit.MaxBuckets = m
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_TRUSTED_PROXIES")); v != "" {
		cfg.RateLimit.TrustedProxies = splitCSV(v)
	}
	if v := strings.TrimSpace(os.Getenv("TRAFFICLENS_BACKENDS")); v != "" {
		backends, err := parseBackendsEnv(v)
		if err != nil {
			return fmt.Errorf("invalid TRAFFICLENS_BACKENDS: %w", err)
		}
		cfg.Backends = backends
	}
	return nil
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseBackendsEnv parses a comma-separated list of backend specs:
// [id=]url[@weight], e.g. "b1=http://localhost:9001@2,b2=http://localhost:9002".
func parseBackendsEnv(raw string) ([]BackendConfig, error) {
	parts := strings.Split(raw, ",")
	backends := make([]BackendConfig, 0, len(parts))
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}

		var id string
		spec := part
		if eqIdx := strings.Index(part, "="); eqIdx != -1 {
			id = strings.TrimSpace(part[:eqIdx])
			spec = strings.TrimSpace(part[eqIdx+1:])
		}

		weight := 1
		if atIdx := strings.LastIndex(spec, "@"); atIdx != -1 {
			afterAt := spec[atIdx+1:]
			if !strings.Contains(afterAt, "/") && !strings.Contains(afterAt, ":") {
				w, err := strconv.Atoi(afterAt)
				if err != nil {
					return nil, fmt.Errorf("invalid weight in %q: %w", part, err)
				}
				weight = w
				spec = spec[:atIdx]
			}
		}

		if id == "" {
			id = fmt.Sprintf("backend-%d", i+1)
		}
		backends = append(backends, BackendConfig{
			ID:     id,
			URL:    spec,
			Weight: weight,
		})
	}
	return backends, nil
}

// Validate checks that the configuration values are well-formed.
func (c Config) Validate() error {
	if strings.TrimSpace(c.ListenAddr) == "" {
		return errors.New("listen_addr must not be empty")
	}
	if strings.TrimSpace(c.AdminAddr) == "" {
		return errors.New("admin_addr must not be empty")
	}
	switch c.Algorithm {
	case AlgorithmRoundRobin, AlgorithmWeightedRoundRobin, AlgorithmLeastConnections, AlgorithmConsistentHash:
	default:
		return fmt.Errorf("unsupported algorithm %q", c.Algorithm)
	}
	switch strings.ToLower(c.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("unsupported log_level %q", c.LogLevel)
	}
	if c.RequestTimeout <= 0 {
		return errors.New("request_timeout must be positive")
	}
	if c.DialTimeout <= 0 {
		return errors.New("dial_timeout must be positive")
	}
	if c.DrainTimeout <= 0 {
		return errors.New("drain_timeout must be positive")
	}
	if c.ConsistentHash.VirtualNodes < 1 {
		return errors.New("consistent_hash.virtual_nodes must be >= 1")
	}
	if c.HealthCheck.Active.Enabled {
		if !strings.HasPrefix(c.HealthCheck.Active.Path, "/") {
			return errors.New("health_check.active.path must start with '/'")
		}
		if c.HealthCheck.Active.Interval <= 0 {
			return errors.New("health_check.active.interval must be positive")
		}
		if c.HealthCheck.Active.Timeout <= 0 {
			return errors.New("health_check.active.timeout must be positive")
		}
		if c.HealthCheck.Active.UnhealthyThreshold < 1 {
			return errors.New("health_check.active.unhealthy_threshold must be >= 1")
		}
		if c.HealthCheck.Active.HealthyThreshold < 1 {
			return errors.New("health_check.active.healthy_threshold must be >= 1")
		}
	}
	if c.HealthCheck.Passive.Enabled {
		if c.HealthCheck.Passive.MaxFailures < 1 {
			return errors.New("health_check.passive.max_failures must be >= 1")
		}
		if c.HealthCheck.Passive.Cooldown <= 0 {
			return errors.New("health_check.passive.cooldown must be positive")
		}
	}
	if c.Retry.MaxRetries < 0 {
		return errors.New("retry.max_retries must be >= 0")
	}
	if c.RateLimit.Enabled {
		if c.RateLimit.Rate <= 0 {
			return errors.New("rate_limit.rate must be positive")
		}
		if c.RateLimit.Burst < 1 {
			return errors.New("rate_limit.burst must be >= 1")
		}
		if c.RateLimit.IdleTTL <= 0 {
			return errors.New("rate_limit.idle_ttl must be positive")
		}
		if c.RateLimit.MaxBuckets < 1 {
			return errors.New("rate_limit.max_buckets must be >= 1")
		}
	}
	for _, raw := range c.RateLimit.TrustedProxies {
		if _, err := ParseTrustedProxy(raw); err != nil {
			return fmt.Errorf("invalid rate_limit.trusted_proxies entry %q: %w", raw, err)
		}
	}

	seenIDs := make(map[string]struct{}, len(c.Backends))
	for i, b := range c.Backends {
		if strings.TrimSpace(b.ID) == "" {
			return fmt.Errorf("backend[%d] id must not be empty", i)
		}
		if _, exists := seenIDs[b.ID]; exists {
			return fmt.Errorf("duplicate backend id %q", b.ID)
		}
		seenIDs[b.ID] = struct{}{}

		u, err := url.Parse(b.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("backend %q has invalid URL %q", b.ID, b.URL)
		}
		if b.Weight < 1 {
			return fmt.Errorf("backend %q weight must be >= 1, got %d", b.ID, b.Weight)
		}
	}

	return nil
}

// ParseTrustedProxy parses either an IP address (converted to /32 or /128) or a CIDR prefix.
func ParseTrustedProxy(raw string) (netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "/") {
		return netip.ParsePrefix(raw)
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}
