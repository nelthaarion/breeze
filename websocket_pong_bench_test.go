package breeze

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// BenchmarkWSPong isolates automatic Ping/Pong writes: no application callback is
// installed, so the inline case measures the loop-safe direct protocol write rather
// than inline dispatch. The queued case retains AsyncWrite.
func BenchmarkWSPong(b *testing.B)       { benchmarkWSPong(b, false) }
func BenchmarkWSPongInline(b *testing.B) { benchmarkWSPong(b, true) }

func benchmarkWSPong(b *testing.B, inline bool) {
	for _, depth := range []int{1, 64} {
		b.Run(fmt.Sprintf("depth%d", depth), func(b *testing.B) {
			port := wsBenchPort(b)
			app := New(NewRouter(), NewEventLoopWorkerPool(runtime.NumCPU()))
			app.WebSocketWithOptions("/ws", &WSHandlerFunc{}, WSOptions{Inline: inline})
			app.initShutdownState()
			runErr := make(chan error, 1)
			go func() { runErr <- app.RunOn("127.0.0.1", port, false) }()
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = app.Stop(ctx)
				app.Pool.Shutdown(ctx)
			}()
			select {
			case <-app.booted:
			case err := <-runErr:
				b.Fatal(err)
			case <-time.After(20 * time.Second):
				b.Fatal("pong benchmark server did not boot")
			}

			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
			nc, err := net.Dial("tcp", addr)
			if err != nil {
				b.Fatal(err)
			}
			defer nc.Close()
			fmt.Fprintf(nc, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
				"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
			br := bufio.NewReader(nc)
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					b.Fatal(err)
				}
				if line == "\r\n" {
					break
				}
			}

			one := buildWSFrameMasked(wsOpPing, bytes.Repeat([]byte("p"), 16))
			batch := bytes.Repeat(one, depth)
			sink := make([]byte, len(buildWSFrame(wsOpPong, make([]byte, 16)))*depth)
			b.ResetTimer()
			for i := 0; i < b.N; i += depth {
				if _, err := nc.Write(batch); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(br, sink); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
		})
	}
}
