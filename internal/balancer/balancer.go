package balancer

import (
	"errors"
	"net/http"

	"traffic-lens/internal/pool"
)

// ErrNoHealthyBackends is returned when no backend in the pool is currently healthy.
var ErrNoHealthyBackends = errors.New("no healthy backends available")

// Strategy selects the next upstream backend for an incoming HTTP request.
type Strategy interface {
	Next(req *http.Request) (*pool.Backend, error)
}
