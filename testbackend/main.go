package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"time"
)

func newHandler(id string, latency time.Duration, errorRate float64, hang bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if hang {
			<-r.Context().Done()
			return
		}
		w.Header().Set("X-Backend-Id", id)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":     "ok",
			"backend_id": id,
		})
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if hang {
			<-r.Context().Done()
			return
		}
		w.Header().Set("X-Backend-Id", id)
		w.Header().Set("Content-Type", "application/json")

		if latency > 0 {
			timer := time.NewTimer(latency)
			select {
			case <-r.Context().Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}

		if errorRate > 0 && rand.Float64() < errorRate {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":      "simulated backend error",
				"backend_id": id,
			})
			return
		}

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"backend_id": id,
			"method":     r.Method,
			"path":       r.URL.Path,
			"xff":        r.Header.Get("X-Forwarded-For"),
		})
	})

	return mux
}

func main() {
	defaultPort := 9001
	if v := os.Getenv("PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			defaultPort = p
		}
	}
	defaultID := os.Getenv("BACKEND_ID")
	if defaultID == "" {
		defaultID = "backend-1"
	}

	port := flag.Int("port", defaultPort, "HTTP listen port")
	latency := flag.Duration("latency", 0, "Artificial response latency (e.g. 25ms)")
	errorRate := flag.Float64("error-rate", 0, "Simulated error rate between 0.0 and 1.0")
	id := flag.String("id", defaultID, "Backend identifier returned in X-Backend-Id header")
	hang := flag.Bool("hang", false, "Hang all requests until client disconnects")
	flag.Parse()

	if *errorRate < 0 || *errorRate > 1 {
		log.Fatalf("error-rate must be between 0.0 and 1.0, got %v", *errorRate)
	}

	addr := fmt.Sprintf(":%d", *port)
	log.Printf("testbackend %q listening on %s (latency=%s, error_rate=%.2f, hang=%v)", *id, addr, *latency, *errorRate, *hang)
	srv := &http.Server{
		Addr:              addr,
		Handler:           newHandler(*id, *latency, *errorRate, *hang),
		ReadHeaderTimeout: 5 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}
}
