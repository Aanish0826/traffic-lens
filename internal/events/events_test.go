package events

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"traffic-lens/internal/pool"
)

func TestBusNonBlockingDropOnSlowConsumer(t *testing.T) {
	bus := NewBus(8, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slowCh, unsubSlow := bus.Subscribe()
	defer unsubSlow()
	_ = slowCh

	go bus.Run(ctx)

	done := make(chan struct{})
	go func() {
		for i := 0; i < 200; i++ {
			bus.Publish(Event{
				Type:      TypeRequest,
				ClientKey: "10.0.0.1",
				BackendID: "b1",
				LatencyMs: 1.5,
				Status:    200,
				Algorithm: "round_robin",
			})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Publish blocked on full/slow consumer buffer")
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && bus.Dropped() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if bus.Dropped() == 0 {
		t.Fatal("expected dropped events when subscriber buffer is full")
	}
}

func TestBusWaitFlushOnShutdown(t *testing.T) {
	bus := NewBus(64, 64)
	sub, unsub := bus.Subscribe()
	defer unsub()

	ctx, cancel := context.WithCancel(context.Background())
	go bus.Run(ctx)

	for i := 0; i < 10; i++ {
		bus.Publish(Event{Type: TypeRequest, BackendID: "b1", Status: 200})
	}
	cancel()

	flushCtx, flushCancel := context.WithTimeout(context.Background(), time.Second)
	defer flushCancel()
	bus.WaitFlush(flushCtx)

	received := 0
	for {
		select {
		case <-sub:
			received++
		default:
			if received != 10 {
				t.Fatalf("received %d flushed events, want 10", received)
			}
			return
		}
	}
}

func TestHubWebSocketBroadcastOriginAndRedaction(t *testing.T) {
	bus := NewBus(64, 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go bus.Run(ctx)

	hub := NewHub(bus, func() Event {
		return Event{
			Type:      TypeSnapshot,
			Timestamp: time.Now().UTC(),
			Algorithm: "round_robin",
			Backends: []BackendTelemetry{
				{ID: "backend-1", URL: "http://10.0.1.50:9001", Weight: 1, State: pool.StateHealthy},
			},
		}
	}, HubOptions{
		AllowedOrigins: []string{"http://localhost:5173"},
	})
	go hub.Run(ctx, 100*time.Millisecond)

	srv := httptest.NewServer(httpHandlerFunc(hub.ServeWS))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Cross-origin request not in allowlist must be rejected with 403.
	badHdr := http.Header{}
	badHdr.Set("Origin", "https://evil.example.com")
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL, badHdr); err == nil {
		t.Fatal("expected cross-origin WebSocket dial to fail")
	} else if resp != nil && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", resp.StatusCode)
	}

	// Allowlisted origin succeeds and receives snapshot with backend URL redacted.
	goodHdr := http.Header{}
	goodHdr.Set("Origin", "http://localhost:5173")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, goodHdr)
	if err != nil {
		t.Fatalf("Dial(%s): %v", wsURL, err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage snapshot: %v", err)
	}
	if strings.Contains(string(raw), "10.0.1.50") {
		t.Fatalf("public WS snapshot leaked internal backend URL: %s", string(raw))
	}
	var snap Event
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("Unmarshal snapshot: %v", err)
	}
	if snap.Type != TypeSnapshot || snap.Algorithm != "round_robin" || len(snap.Backends) != 1 || snap.Backends[0].URL != "" {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}

	bus.Publish(Event{
		Type:      TypeRequest,
		ClientKey: "127.0.0.1",
		BackendID: "backend-1",
		LatencyMs: 3.25,
		Status:    200,
		Algorithm: "round_robin",
	})
	bus.Publish(Event{
		Type:      TypeBackendState,
		BackendID: "backend-1",
		FromState: pool.StateHealthy,
		ToState:   pool.StateDown,
	})

	var sawReq, sawState bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (!sawReq || !sawState) {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage event: %v", err)
		}
		var ev Event
		if err := json.Unmarshal(msg, &ev); err != nil {
			t.Fatalf("Unmarshal event: %v", err)
		}
		switch ev.Type {
		case TypeRequest:
			if ev.BackendID == "backend-1" && ev.Status == 200 {
				sawReq = true
			}
		case TypeBackendState:
			if ev.BackendID == "backend-1" && ev.ToState == pool.StateDown {
				sawState = true
			}
		}
	}
	if !sawReq || !sawState {
		t.Fatalf("missing expected events: sawReq=%v sawState=%v", sawReq, sawState)
	}
}

type httpHandlerFunc func(w http.ResponseWriter, r *http.Request)

func (f httpHandlerFunc) ServeHTTP(w http.ResponseWriter, r *http.Request) { f(w, r) }
