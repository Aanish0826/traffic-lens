package balancer

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"

	"traffic-lens/internal/pool"
)

const defaultVirtualNodes = 150

type ringNode struct {
	hash    uint64
	backend *pool.Backend
}

// ConsistentHashConfig configures key extraction and virtual node count.
type ConsistentHashConfig struct {
	Header       string
	VirtualNodes int
}

// ConsistentHash distributes requests across healthy backends using a hash ring
// with virtual nodes, keyed on a configurable header or client IP.
type ConsistentHash struct {
	registry     *pool.Registry
	header       string
	virtualNodes int

	mu        sync.RWMutex
	cachedIDs []string
	ring      []ringNode
}

// NewConsistentHash constructs a ConsistentHash strategy backed by registry.
func NewConsistentHash(registry *pool.Registry, cfg ConsistentHashConfig) *ConsistentHash {
	vnodes := cfg.VirtualNodes
	if vnodes <= 0 {
		vnodes = defaultVirtualNodes
	}
	return &ConsistentHash{
		registry:     registry,
		header:       strings.TrimSpace(cfg.Header),
		virtualNodes: vnodes,
	}
}

// Next maps req to a healthy backend on the consistent hash ring.
func (c *ConsistentHash) Next(req *http.Request) (*pool.Backend, error) {
	healthy := c.registry.Healthy()
	if len(healthy) == 0 {
		return nil, ErrNoHealthyBackends
	}

	key := c.extractKey(req)
	targetHash := hashString(key)

	c.mu.RLock()
	if c.matchesHealthy(healthy) && len(c.ring) > 0 {
		b := c.lookup(targetHash)
		c.mu.RUnlock()
		return b, nil
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.matchesHealthy(healthy) {
		c.rebuildRing(healthy)
	}
	if len(c.ring) == 0 {
		return nil, ErrNoHealthyBackends
	}
	return c.lookup(targetHash), nil
}

func (c *ConsistentHash) extractKey(req *http.Request) string {
	if req == nil {
		return ""
	}
	if c.header != "" {
		if val := strings.TrimSpace(req.Header.Get(c.header)); val != "" {
			return val
		}
	}
	if xff := strings.TrimSpace(req.Header.Get("X-Forwarded-For")); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		if ip := strings.TrimSpace(first); ip != "" {
			return ip
		}
	}
	if host, _, err := net.SplitHostPort(req.RemoteAddr); err == nil && host != "" {
		return host
	}
	return req.RemoteAddr
}

func (c *ConsistentHash) matchesHealthy(healthy []*pool.Backend) bool {
	if len(c.cachedIDs) != len(healthy) {
		return false
	}
	for i, b := range healthy {
		if c.cachedIDs[i] != b.ID() {
			return false
		}
	}
	return true
}

func (c *ConsistentHash) rebuildRing(healthy []*pool.Backend) {
	ids := make([]string, len(healthy))
	ring := make([]ringNode, 0, len(healthy)*c.virtualNodes)

	for i, b := range healthy {
		ids[i] = b.ID()
		for v := 0; v < c.virtualNodes; v++ {
			vkey := fmt.Sprintf("%s#%d", b.ID(), v)
			ring = append(ring, ringNode{
				hash:    hashString(vkey),
				backend: b,
			})
		}
	}

	slices.SortFunc(ring, func(a, b ringNode) int {
		if a.hash < b.hash {
			return -1
		}
		if a.hash > b.hash {
			return 1
		}
		return strings.Compare(a.backend.ID(), b.backend.ID())
	})

	c.cachedIDs = ids
	c.ring = ring
}

func (c *ConsistentHash) lookup(h uint64) *pool.Backend {
	idx := sort.Search(len(c.ring), func(i int) bool {
		return c.ring[i].hash >= h
	})
	if idx == len(c.ring) {
		idx = 0
	}
	return c.ring[idx].backend
}

func hashString(s string) uint64 {
	sum := sha256.Sum256([]byte(s))
	return binary.BigEndian.Uint64(sum[:8])
}
