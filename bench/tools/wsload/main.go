package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

func main() {
	wsURL := flag.String("url", "ws://127.0.0.1:18081/ws", "WebSocket URL")
	clients := flag.Int("clients", 10, "Number of concurrent WebSocket clients")
	duration := flag.Duration("duration", 0, "Optional run duration (0 = run until signal)")
	flag.Parse()

	parsed, err := url.Parse(*wsURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid url: %v\n", err)
		os.Exit(1)
	}
	originScheme := "http"
	if parsed.Scheme == "wss" {
		originScheme = "https"
	}
	hdr := http.Header{}
	hdr.Set("Origin", fmt.Sprintf("%s://%s", originScheme, parsed.Host))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}

	var (
		connected atomic.Int64
		messages  atomic.Int64
		dialErrs  atomic.Int64
		wg        sync.WaitGroup
	)

	for i := 0; i < *clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, _, err := websocket.DefaultDialer.DialContext(ctx, *wsURL, hdr)
			if err != nil {
				dialErrs.Add(1)
				return
			}
			connected.Add(1)
			defer conn.Close()

			go func() {
				<-ctx.Done()
				_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
				_ = conn.Close()
			}()

			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				messages.Add(1)
			}
		}()
	}

	<-ctx.Done()
	wg.Wait()

	_ = json.NewEncoder(os.Stdout).Encode(map[string]int64{
		"requested_clients": int64(*clients),
		"connected_clients": connected.Load(),
		"dial_errors":       dialErrs.Load(),
		"messages_received": messages.Load(),
	})
}
