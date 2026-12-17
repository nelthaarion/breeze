package breeze

// websocket_bench_test.go — micro-benchmarks for the WebSocket hot paths.
//
// They use only what both the current code and the code before the 2026 WebSocket
// work expose (newWSHub, register, Broadcast, parseWSFrameWithMask, buildWSFrame),
// so the same file can be run against either to compare.

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nelthaarion/gnetplus/v2"
)

// wsNopConn is a transport that accepts every write and does nothing with it.
type wsNopConn struct{}

func (wsNopConn) AsyncWrite([]byte, gnetplus.AsyncCallback) error { return nil }
func (wsNopConn) Close() error                                    { return nil }
func (wsNopConn) RemoteAddr() net.Addr                            { return nil }

func BenchmarkParseWSFrame(b *testing.B) {
	for _, n := range []int{16, 125, 1024, 65536} {
		wire := buildWSFrameMasked(wsOpBinary, bytes.Repeat([]byte("p"), n))
		b.Run(fmt.Sprintf("%dB", n), func(b *testing.B) {
			b.SetBytes(int64(n))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				f, _ := parseWSFrameWithMask(wire, 1<<20, true)
				f.release()
			}
		})
	}
}

func BenchmarkBuildWSFrame(b *testing.B) {
	for _, n := range []int{16, 125, 1024, 65536} {
		payload := bytes.Repeat([]byte("p"), n)
		b.Run(fmt.Sprintf("%dB", n), func(b *testing.B) {
			b.SetBytes(int64(n))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = buildWSFrame(wsOpText, payload)
			}
		})
	}
}

func BenchmarkUTF8CheckOfAMessage(b *testing.B) {
	for _, n := range []int{16, 1024, 65536} {
		ascii := bytes.Repeat([]byte("a"), n)
		mixed := bytes.Repeat([]byte("aé€😀"), n/10+1)[:n/2*2]
		b.Run(fmt.Sprintf("ascii/%dB", n), func(b *testing.B) {
			b.SetBytes(int64(n))
			for i := 0; i < b.N; i++ {
				_ = utf8.Valid(ascii)
			}
		})
		b.Run(fmt.Sprintf("mixed/%dB", n), func(b *testing.B) {
			b.SetBytes(int64(len(mixed)))
			for i := 0; i < b.N; i++ {
				_ = utf8.Valid(mixed)
			}
		})
	}
}

// BenchmarkHubBroadcast sends one 100-byte message to N registered connections.
func BenchmarkHubBroadcast(b *testing.B) {
	for _, n := range []int{1, 10, 100, 1000, 10000} {
		h := newWSHub(nil)
		for i := 0; i < n; i++ {
			h.register(&WSConn{conn: wsNopConn{}})
		}
		msg := bytes.Repeat([]byte("m"), 100)
		b.Run(fmt.Sprintf("%dconns", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				h.Broadcast(wsOpText, msg)
			}
		})
	}
}

// BenchmarkWSEchoConnections measures one real loopback echo on every client in
// one batch. Connection setup and teardown are outside the timed region. With
// -benchtime=1x, ns/op is the whole N-message batch, not a per-message latency.
func BenchmarkWSEchoConnections(b *testing.B) {
	for _, inline := range []bool{false, true} {
		mode := "queued"
		if inline {
			mode = "inline"
		}
		for _, n := range []int{1, 100, 10000} {
			b.Run(fmt.Sprintf("%s/%dconns", mode, n), func(b *testing.B) {
				port := wsBenchPort(b)
				app := New(NewRouter(), NewEventLoopWorkerPool(runtime.NumCPU()))
				app.WebSocketWithOptions("/ws", wsEchoHandler(), WSOptions{Inline: inline})
				app.initShutdownState()
				runErr := make(chan error, 1)
				go func() { runErr <- app.RunOn("127.0.0.1", port, false) }()
				defer func() {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					_ = app.Stop(ctx)
					app.Pool.Shutdown(ctx)
				}()
				select {
				case <-app.booted:
				case err := <-runErr:
					b.Fatal(err)
				case <-time.After(20 * time.Second):
					b.Fatal("connection benchmark server did not boot")
				}

				type benchClient struct {
					nc net.Conn
					br *bufio.Reader
				}
				clients := make([]benchClient, 0, n)
				defer func() {
					for _, client := range clients {
						_ = client.nc.Close()
					}
				}()
				addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
				for i := 0; i < n; i++ {
					nc, err := net.DialTimeout("tcp", addr, 20*time.Second)
					if err != nil {
						b.Fatalf("dial %d/%d: %v", i, n, err)
					}
					fmt.Fprintf(nc, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
						"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
					br := bufio.NewReader(nc)
					for {
						line, err := br.ReadString('\n')
						if err != nil {
							b.Fatalf("handshake %d/%d: %v", i, n, err)
						}
						if line == "\r\n" {
							break
						}
					}
					clients = append(clients, benchClient{nc: nc, br: br})
				}

				wire := buildWSFrameMasked(wsOpBinary, bytes.Repeat([]byte("e"), 32))
				sink := make([]byte, len(buildWSFrame(wsOpBinary, make([]byte, 32))))
				b.SetBytes(int64(32 * n))
				b.ResetTimer()
				for iteration := 0; iteration < b.N; iteration++ {
					for _, client := range clients {
						if _, err := client.nc.Write(wire); err != nil {
							b.Fatal(err)
						}
						if _, err := io.ReadFull(client.br, sink); err != nil {
							b.Fatal(err)
						}
					}
				}
				b.StopTimer()
			})
		}
	}
}

var wsBenchPortSeq atomic.Int32

func wsBenchPort(b *testing.B) int {
	b.Helper()
	for attempt := 0; attempt < 200; attempt++ {
		port := 33000 + int(wsBenchPortSeq.Add(1))
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			_ = ln.Close()
			return port
		}
	}
	b.Fatal("no free port")
	return 0
}

// BenchmarkWSEcho measures a whole server round trip over loopback: a masked frame in,
// the same message echoed back by a handler. depth is how many messages are in flight
// at once — 1 is latency, 64 is closer to throughput.
func BenchmarkWSEcho(b *testing.B)       { benchmarkWSEcho(b, false) }
func BenchmarkWSEchoInline(b *testing.B) { benchmarkWSEcho(b, true) }

func benchmarkWSEcho(b *testing.B, inline bool) {
	for _, size := range []int{32, 1024, 65536} {
		for _, depth := range []int{1, 64} {
			b.Run(fmt.Sprintf("%dB/depth%d", size, depth), func(b *testing.B) {
				port := wsBenchPort(b)
				app := New(NewRouter(), NewEventLoopWorkerPool(runtime.NumCPU()))
				app.WebSocketWithOptions("/ws", &WSHandlerFunc{
					Message: func(c *WSConn, op byte, p []byte) { _ = c.Send(op, p) },
				}, WSOptions{Inline: inline})
				app.initShutdownState()
				runErr := make(chan error, 1)
				go func() { runErr <- app.RunOn("127.0.0.1", port, false) }()
				select {
				case <-app.booted:
				case err := <-runErr:
					b.Fatalf("WebSocket benchmark server: %v", err)
				case <-time.After(20 * time.Second):
					b.Fatal("WebSocket benchmark server did not boot")
				}
				defer func() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = app.Stop(ctx)
					app.Pool.Shutdown(ctx)
				}()

				var nc net.Conn
				var err error
				addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
				for i := 0; i < 2000; i++ {
					if nc, err = net.Dial("tcp", addr); err == nil {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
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

				one := buildWSFrameMasked(wsOpBinary, bytes.Repeat([]byte("e"), size))
				batch := bytes.Repeat(one, depth)
				echoLen := len(buildWSFrame(wsOpBinary, make([]byte, size))) * depth
				sink := make([]byte, echoLen)

				b.SetBytes(int64(size))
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
}
