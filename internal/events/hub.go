package events

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	defaultClientSendBuf = 128
	writeWait            = 5 * time.Second
	pongWait             = 60 * time.Second
	pingPeriod           = 25 * time.Second
)

// SnapshotFunc produces a current snapshot Event for newly connected clients
// and periodic telemetry broadcasts.
type SnapshotFunc func() Event

// HubOptions configures optional WebSocket Hub behavior.
type HubOptions struct {
	AllowedOrigins []string
}

// Hub broadcasts Bus events to connected WebSocket clients using bounded per-client
// queues so slow consumers never block the proxy hot path.
type Hub struct {
	bus          *Bus
	snapshotFn   SnapshotFunc
	clientBuf    int
	upgrader     websocket.Upgrader
	droppedTotal atomic.Uint64

	mu      sync.RWMutex
	clients map[*wsClient]struct{}
	done    chan struct{}
}

type wsClient struct {
	hub  *Hub
	conn *websocket.Conn
	send chan []byte
	once sync.Once
}

// NewHub constructs a WebSocket Hub subscribed to bus.
func NewHub(bus *Bus, snapshotFn SnapshotFunc, opts ...HubOptions) *Hub {
	var allowed []string
	for _, o := range opts {
		for _, origin := range o.AllowedOrigins {
			if trimmed := strings.TrimSpace(origin); trimmed != "" {
				allowed = append(allowed, trimmed)
			}
		}
	}

	return &Hub{
		bus:        bus,
		snapshotFn: snapshotFn,
		clientBuf:  defaultClientSendBuf,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin: func(r *http.Request) bool {
				return isOriginAllowed(r, allowed)
			},
		},
		clients: make(map[*wsClient]struct{}),
		done:    make(chan struct{}),
	}
}

func isOriginAllowed(r *http.Request, allowed []string) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		// Non-browser clients (e.g. CLI/Go dialer) do not send an Origin header.
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	for _, entry := range allowed {
		if strings.EqualFold(origin, entry) {
			return true
		}
	}
	return false
}

// Run reads events from the Bus and broadcasts them to all connected clients,
// plus emits periodic snapshots until ctx is canceled.
func (h *Hub) Run(ctx context.Context, snapshotInterval time.Duration) {
	defer close(h.done)
	if snapshotInterval <= 0 {
		snapshotInterval = time.Second
	}

	evCh, unsub := h.bus.Subscribe()
	defer unsub()

	ticker := time.NewTicker(snapshotInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Drain any remaining events flushed by the bus before closing clients.
			for {
				select {
				case ev, ok := <-evCh:
					if !ok {
						h.closeAll()
						return
					}
					h.broadcastEvent(ev)
				default:
					h.closeAll()
					return
				}
			}
		case ev, ok := <-evCh:
			if !ok {
				h.closeAll()
				return
			}
			h.broadcastEvent(ev)
		case <-ticker.C:
			if h.snapshotFn != nil && h.ClientCount() > 0 {
				snap := sanitizePublicSnapshot(h.snapshotFn())
				snap.DroppedEvents = h.Dropped()
				snap.DroppedTotal = snap.DroppedEvents + snap.RejectedNoHealthy + snap.RateLimited
				h.broadcastEvent(snap)
			}
		}
	}
}

// WaitClosed waits for the Hub loop and client cleanup to finish.
func (h *Hub) WaitClosed(ctx context.Context) {
	select {
	case <-h.done:
	case <-ctx.Done():
	}
}

// ServeWS upgrades an HTTP connection to WebSocket and streams events to the client.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	client := &wsClient{
		hub:  h,
		conn: conn,
		send: make(chan []byte, h.clientBuf),
	}

	h.mu.Lock()
	h.clients[client] = struct{}{}
	h.mu.Unlock()

	if h.snapshotFn != nil {
		snap := sanitizePublicSnapshot(h.snapshotFn())
		snap.DroppedEvents = h.Dropped()
		snap.DroppedTotal = snap.DroppedEvents + snap.RejectedNoHealthy + snap.RateLimited
		if payload, err := json.Marshal(snap); err == nil {
			select {
			case client.send <- payload:
			default:
				h.droppedTotal.Add(1)
			}
		}
	}

	go client.writePump()
	client.readPump()
}

// ClientCount returns the number of currently connected WebSocket clients.
func (h *Hub) ClientCount() int {
	h.mu.RLock()
	n := len(h.clients)
	h.mu.RUnlock()
	return n
}

// Dropped returns the total number of events dropped across the Bus and WebSocket client queues.
func (h *Hub) Dropped() uint64 {
	return bDropped(h.bus) + h.droppedTotal.Load()
}

func bDropped(b *Bus) uint64 {
	if b == nil {
		return 0
	}
	return b.Dropped()
}

// sanitizePublicSnapshot guarantees internal backend URLs are never broadcast
// over the public WebSocket feed.
func sanitizePublicSnapshot(ev Event) Event {
	if len(ev.Backends) == 0 {
		return ev
	}
	redacted := make([]BackendTelemetry, len(ev.Backends))
	copy(redacted, ev.Backends)
	for i := range redacted {
		redacted[i].URL = ""
	}
	ev.Backends = redacted
	return ev
}

func (h *Hub) broadcastEvent(ev Event) {
	h.mu.RLock()
	hasClients := len(h.clients) > 0
	h.mu.RUnlock()
	if !hasClients {
		return
	}

	if ev.Type == TypeSnapshot {
		ev = sanitizePublicSnapshot(ev)
	}

	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}

	h.mu.RLock()
	for c := range h.clients {
		select {
		case c.send <- payload:
		default:
			h.droppedTotal.Add(1)
		}
	}
	h.mu.RUnlock()
}

func (h *Hub) removeClient(c *wsClient) {
	c.once.Do(func() {
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
		close(c.send)
		_ = c.conn.Close()
	})
}

func (h *Hub) closeAll() {
	h.mu.Lock()
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	for _, c := range clients {
		h.removeClient(c)
	}
}

func (c *wsClient) readPump() {
	defer c.hub.removeClient(c)
	c.conn.SetReadLimit(4096)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})
	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			return
		}
	}
}

func (c *wsClient) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.hub.removeClient(c)
	}()

	for {
		select {
		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
