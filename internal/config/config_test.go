package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoad(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		env     map[string]string
		wantErr bool
		check   func(t *testing.T, cfg Config)
	}{
		{
			name: "valid yaml with defaults",
			yaml: `
backends:
  - url: http://localhost:9001
  - id: custom-2
    url: https://localhost:9002
    weight: 3
`,
			check: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.ListenAddr != ":8080" {
					t.Fatalf("ListenAddr = %q, want :8080", cfg.ListenAddr)
				}
				if cfg.AdminAddr != "127.0.0.1:8081" {
					t.Fatalf("AdminAddr = %q, want 127.0.0.1:8081", cfg.AdminAddr)
				}
				if cfg.DrainTimeout != 30*time.Second {
					t.Fatalf("DrainTimeout = %v, want 30s", cfg.DrainTimeout)
				}
				if cfg.LogLevel != "info" {
					t.Fatalf("LogLevel = %q, want info", cfg.LogLevel)
				}
				if cfg.Algorithm != AlgorithmRoundRobin {
					t.Fatalf("Algorithm = %q, want %q", cfg.Algorithm, AlgorithmRoundRobin)
				}
				if cfg.ConsistentHash.VirtualNodes != 150 {
					t.Fatalf("VirtualNodes = %d, want 150", cfg.ConsistentHash.VirtualNodes)
				}
				if !cfg.HealthCheck.Active.Enabled || !cfg.HealthCheck.Passive.Enabled {
					t.Fatalf("expected active and passive health checks enabled by default")
				}
				if cfg.Retry.MaxRetries != 2 || cfg.Retry.RetryNonIdempotent {
					t.Fatalf("unexpected retry defaults: %+v", cfg.Retry)
				}
				if len(cfg.Backends) != 2 {
					t.Fatalf("len(Backends) = %d, want 2", len(cfg.Backends))
				}
			},
		},
		{
			name: "env overrides yaml",
			yaml: `
listen_addr: ":8080"
admin_addr: "127.0.0.1:8081"
algorithm: round_robin
request_timeout: 5s
dial_timeout: 1s
backends:
  - id: b1
    url: http://localhost:9001
`,
			env: map[string]string{
				"TRAFFICLENS_LISTEN_ADDR":            ":9090",
				"TRAFFICLENS_ADMIN_ADDR":             "0.0.0.0:9091",
				"TRAFFICLENS_ADMIN_KEY":              "super-secret-key",
				"TRAFFICLENS_LOG_LEVEL":              "debug",
				"TRAFFICLENS_DRAIN_TIMEOUT":          "45s",
				"TRAFFICLENS_ALGORITHM":              AlgorithmLeastConnections,
				"TRAFFICLENS_REQUEST_TIMEOUT":        "15s",
				"TRAFFICLENS_DIAL_TIMEOUT":           "3s",
				"TRAFFICLENS_HASH_HEADER":            "X-User-Id",
				"TRAFFICLENS_MAX_RETRIES":            "4",
				"TRAFFICLENS_ACTIVE_HEALTH_ENABLED":  "false",
				"TRAFFICLENS_PASSIVE_HEALTH_ENABLED": "false",
				"TRAFFICLENS_RATE_LIMIT_ENABLED":     "true",
				"TRAFFICLENS_RATE_LIMIT_RATE":        "50",
				"TRAFFICLENS_RATE_LIMIT_BURST":       "100",
				"TRAFFICLENS_RATE_LIMIT_MAX_BUCKETS": "5000",
				"TRAFFICLENS_TRUSTED_PROXIES":        "127.0.0.1,10.0.0.0/8",
				"TRAFFICLENS_WS_ALLOWED_ORIGINS":     "http://localhost:5173",
				"TRAFFICLENS_BACKENDS":               "a=http://127.0.0.1:9001@2,b=http://127.0.0.1:9002@5",
			},
			check: func(t *testing.T, cfg Config) {
				t.Helper()
				if cfg.ListenAddr != ":9090" || cfg.AdminAddr != "0.0.0.0:9091" {
					t.Fatalf("unexpected addrs: listen=%q admin=%q", cfg.ListenAddr, cfg.AdminAddr)
				}
				if cfg.AdminKey != "super-secret-key" || cfg.LogLevel != "debug" || cfg.DrainTimeout != 45*time.Second {
					t.Fatalf("unexpected phase 4 overrides: %+v", cfg)
				}
				if !cfg.RateLimit.Enabled || cfg.RateLimit.Rate != 50 || cfg.RateLimit.Burst != 100 || cfg.RateLimit.MaxBuckets != 5000 {
					t.Fatalf("unexpected rate limit overrides: %+v", cfg.RateLimit)
				}
				if len(cfg.RateLimit.TrustedProxies) != 2 || len(cfg.WSAllowedOrigins) != 1 {
					t.Fatalf("unexpected trusted proxies / origins: %+v %+v", cfg.RateLimit.TrustedProxies, cfg.WSAllowedOrigins)
				}
			},
		},
		{
			name:    "unsupported log level",
			yaml:    "log_level: trace\n",
			wantErr: true,
		},
		{
			name:    "invalid trusted proxy",
			yaml:    "rate_limit:\n  trusted_proxies:\n    - not-an-ip\n",
			wantErr: true,
		},
		{
			name:    "invalid rate limit max_buckets",
			yaml:    "rate_limit:\n  enabled: true\n  rate: 10\n  burst: 5\n  idle_ttl: 1m\n  max_buckets: 0\n",
			wantErr: true,
		},
		{
			name:    "unsupported algorithm",
			yaml:    "algorithm: random\n",
			wantErr: true,
		},
		{
			name:    "invalid env timeout",
			yaml:    "listen_addr: ':8080'\n",
			env:     map[string]string{"TRAFFICLENS_REQUEST_TIMEOUT": "notaduration"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write temp config: %v", err)
			}

			cfg, err := Load(path)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.check != nil {
				tc.check(t, cfg)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}
