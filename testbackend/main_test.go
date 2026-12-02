package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTestBackendHandler(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		errorRate  float64
		latency    time.Duration
		wantStatus int
	}{
		{name: "ok response", path: "/", errorRate: 0, wantStatus: http.StatusOK},
		{name: "always error", path: "/", errorRate: 1, wantStatus: http.StatusInternalServerError},
		{name: "health ignores error rate", path: "/health", errorRate: 1, wantStatus: http.StatusOK},
		{name: "adds latency", path: "/", latency: 15 * time.Millisecond, wantStatus: http.StatusOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandler("tb-1", tc.latency, tc.errorRate, false)
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			rec := httptest.NewRecorder()

			start := time.Now()
			h.ServeHTTP(rec, req)
			elapsed := time.Since(start)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := rec.Header().Get("X-Backend-Id"); got != "tb-1" {
				t.Fatalf("X-Backend-Id = %q, want tb-1", got)
			}
			if tc.latency > 0 && elapsed < tc.latency {
				t.Fatalf("elapsed = %v, want >= %v", elapsed, tc.latency)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("invalid json body: %v", err)
			}
			if body["backend_id"] != "tb-1" {
				t.Fatalf("body backend_id = %q, want tb-1", body["backend_id"])
			}
		})
	}

	t.Run("hang mode waits for context cancellation", func(t *testing.T) {
		h := newHandler("tb-hang", 0, 0, true)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		rec := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			h.ServeHTTP(rec, req)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("hanging handler did not exit on context cancellation")
		}
	})
}
