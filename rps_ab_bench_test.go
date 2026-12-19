package breeze

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkHTTPRPS measures real end-to-end HTTP/1.1 requests-per-second over
// loopback TCP against a live Breeze + gnetplus server.
func BenchmarkHTTPRPS(b *testing.B) {
	cases := []struct {
		name      string
		req       []byte
		pipeline  int
		zeroCopy  bool
		clients   int
		checkResp []byte
	}{
		{
			name:      "StaticText/KeepAlive/ZeroCopy",
			req:       []byte("GET / HTTP/1.1\r\nHost: 127.0.0.1\r\nUser-Agent: bench\r\nAccept: */*\r\nConnection: keep-alive\r\n\r\n"),
			pipeline:  1,
			zeroCopy:  true,
			clients:   32,
			checkResp: []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nok"),
		},
		{
			name:      "StaticText/Pipelined16/ZeroCopy",
			req:       []byte("GET / HTTP/1.1\r\nHost: 127.0.0.1\r\nUser-Agent: bench\r\nAccept: */*\r\nConnection: keep-alive\r\n\r\n"),
			pipeline:  16,
			zeroCopy:  true,
			clients:   32,
			checkResp: []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nok"),
		},
		{
			name:      "ParamRoute/Pipelined16/ZeroCopy",
			req:       []byte("GET /user/42 HTTP/1.1\r\nHost: 127.0.0.1\r\nUser-Agent: bench\r\nAccept: */*\r\nConnection: keep-alive\r\n\r\n"),
			pipeline:  16,
			zeroCopy:  true,
			clients:   32,
			checkResp: []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\n42"),
		},
		{
			name:      "ParamJSON/Pipelined16/ZeroCopy",
			req:       []byte("GET /json/42 HTTP/1.1\r\nHost: 127.0.0.1\r\nUser-Agent: bench\r\nAccept: */*\r\nConnection: keep-alive\r\n\r\n"),
			pipeline:  16,
			zeroCopy:  true,
			clients:   32,
			checkResp: []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 26\r\n\r\n{\"id\":\"42\",\"name\":\"Alice\"}"),
		},
		{
			name:      "StaticText/Pipelined16/Owned",
			req:       []byte("GET / HTTP/1.1\r\nHost: 127.0.0.1\r\nUser-Agent: bench\r\nAccept: */*\r\nConnection: keep-alive\r\n\r\n"),
			pipeline:  16,
			zeroCopy:  false,
			clients:   32,
			checkResp: []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nok"),
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			port := wsBenchPort(b)
			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

			r := NewRouter()
			r.autoServeRoot = false
			r.Handle(GET, "/", func(ctx *Context) error {
				return ctx.WriteString("ok")
			})
			r.Handle(GET, "/user/:id", func(ctx *Context) error {
				return ctx.WriteString(ctx.Param("id"))
			})
			type jsonResp struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			r.Handle(GET, "/json/:id", func(ctx *Context) error {
				return ctx.JSON(jsonResp{ID: ctx.Param("id"), Name: "Alice"})
			})

			pool := NewEventLoopWorkerPool(runtime.NumCPU())
			app := New(r, pool)
			app.SetZeroCopyHeaders(tc.zeroCopy)
			app.SetPollYield(PollYieldNever)
			app.initShutdownState()

			done := make(chan error, 1)
			go func() { done <- app.RunOn("127.0.0.1", port, true) }()
			<-app.booted
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = app.Stop(ctx)
				pool.Shutdown(ctx)
				<-done
			}()

			conns := make([]net.Conn, tc.clients)
			for i := 0; i < tc.clients; i++ {
				c, err := net.Dial("tcp4", addr)
				if err != nil {
					b.Fatal(err)
				}
				if tcpc, ok := c.(*net.TCPConn); ok {
					_ = tcpc.SetNoDelay(true)
				}
				conns[i] = c
			}
			defer func() {
				for _, c := range conns {
					_ = c.Close()
				}
			}()

			batchReq := bytes.Repeat(tc.req, tc.pipeline)
			expectLen := len(tc.checkResp) * tc.pipeline

			if _, err := conns[0].Write(batchReq); err != nil {
				b.Fatal(err)
			}
			got := make([]byte, expectLen)
			if _, err := io.ReadFull(conns[0], got); err != nil {
				b.Fatal(err)
			}
			if !bytes.HasPrefix(got, tc.checkResp) {
				b.Fatalf("unexpected resp:\ngot:  %q\nwant: %q", got[:min(len(got), len(tc.checkResp))], tc.checkResp)
			}

			var totalBatches atomic.Int64
			target := int64(b.N)
			b.ReportAllocs()
			start := time.Now()
			b.ResetTimer()

			var wg sync.WaitGroup
			wg.Add(tc.clients)
			for i := 0; i < tc.clients; i++ {
				c := conns[i]
				go func() {
					defer wg.Done()
					rd := bufio.NewReaderSize(c, max(expectLen*2, 4096))
					buf := make([]byte, expectLen)
					for {
						if totalBatches.Add(1) > target {
							return
						}
						if _, err := c.Write(batchReq); err != nil {
							b.Error(err)
							return
						}
						if _, err := io.ReadFull(rd, buf); err != nil {
							b.Error(err)
							return
						}
					}
				}()
			}
			wg.Wait()
			b.StopTimer()
			elapsed := time.Since(start)
			totalReqs := float64(b.N) * float64(tc.pipeline)
			b.ReportMetric(totalReqs/elapsed.Seconds(), "req/s")
			b.ReportMetric(elapsed.Seconds()*1e9/totalReqs, "ns/req")
		})
	}
}

// BenchmarkTCPThroughput measures pipelined raw TCP frame throughput (frames/sec)
// over loopback with multiple concurrent connections.
func BenchmarkTCPThroughput(b *testing.B) {
	for _, pipeline := range []int{1, 16} {
		name := "Pipeline" + strconv.Itoa(pipeline)
		b.Run(name, func(b *testing.B) {
			port := wsBenchPort(b)
			addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
			server, err := NewTCPServer(TCPConfig{
				Addresses:  []string{addr},
				EventLoops: runtime.NumCPU(),
				ReusePort:  true,
			}, mustTCPFramerB(b), TCPProtocolFuncs{Frame: func(c *TCPConn, frame []byte) error {
				wire, err := AppendLengthPrefix(nil, frame, binary.BigEndian, 2)
				if err != nil {
					return err
				}
				// The same harness builds against revisions before SendOnLoop.
				if sender, ok := any(c).(interface{ SendOnLoop([]byte) error }); ok {
					return sender.SendOnLoop(wire)
				}
				return c.SendOwned(wire)
			}})
			if err != nil {
				b.Fatal(err)
			}
			server.initChannels()
			done := make(chan error, 1)
			go func() { done <- server.Run() }()
			<-server.booted
			defer func() {
				_ = server.Stop(context.Background())
				<-done
			}()

			const clients = 16
			conns := make([]net.Conn, clients)
			for i := 0; i < clients; i++ {
				c, err := net.Dial("tcp4", addr)
				if err != nil {
					b.Fatal(err)
				}
				if tcpc, ok := c.(*net.TCPConn); ok {
					_ = tcpc.SetNoDelay(true)
				}
				conns[i] = c
			}
			defer func() {
				for _, c := range conns {
					_ = c.Close()
				}
			}()

			oneFrame, _ := AppendLengthPrefix(nil, bytes.Repeat([]byte("t"), 32), binary.BigEndian, 2)
			batch := bytes.Repeat(oneFrame, pipeline)
			expectLen := len(batch)

			var count atomic.Int64
			target := int64(b.N)
			b.ReportAllocs()
			start := time.Now()
			b.ResetTimer()

			var wg sync.WaitGroup
			wg.Add(clients)
			for i := 0; i < clients; i++ {
				c := conns[i]
				go func() {
					defer wg.Done()
					rd := bufio.NewReaderSize(c, max(expectLen*2, 4096))
					buf := make([]byte, expectLen)
					for {
						if count.Add(1) > target {
							return
						}
						if _, err := c.Write(batch); err != nil {
							b.Error(err)
							return
						}
						if _, err := io.ReadFull(rd, buf); err != nil {
							b.Error(err)
							return
						}
					}
				}()
			}
			wg.Wait()
			b.StopTimer()
			elapsed := time.Since(start)
			totalFrames := float64(b.N) * float64(pipeline)
			b.ReportMetric(totalFrames/elapsed.Seconds(), "frames/s")
		})
	}
}

// BenchmarkUDPThroughput measures concurrent UDP echo throughput (datagrams/sec)
// across multiple event loops.
func BenchmarkUDPThroughput(b *testing.B) { benchUDPThroughput(b, 1) }

// BenchmarkUDPBurstThroughput lets eight packets queue per client before reading
// replies, so the run exercises the receive loop's batching path.
func BenchmarkUDPBurstThroughput(b *testing.B) { benchUDPThroughput(b, 8) }

func benchUDPThroughput(b *testing.B, burst int) {
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		b.Fatal(err)
	}
	addr := probe.LocalAddr().String()
	_ = probe.Close()

	server, err := NewUDPServer(UDPConfig{
		Addresses:  []string{addr},
		EventLoops: runtime.NumCPU(),
		ReusePort:  true,
	}, DatagramHandlerFunc(func(src netip.AddrPort, p []byte, reply UDPSender) {
		_ = reply.SendTo(src, p)
	}))
	if err != nil {
		b.Fatal(err)
	}
	server.initChannels()
	done := make(chan error, 1)
	go func() { done <- server.Run() }()
	<-server.booted
	defer func() {
		_ = server.Stop(context.Background())
		<-done
	}()

	const clients = 16
	dst, _ := net.ResolveUDPAddr("udp4", addr)
	conns := make([]*net.UDPConn, clients)
	for i := 0; i < clients; i++ {
		c, err := net.DialUDP("udp4", nil, dst)
		if err != nil {
			b.Fatal(err)
		}
		conns[i] = c
		if err := c.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
			b.Fatal(err)
		}
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	payload := bytes.Repeat([]byte("u"), 32)
	var count atomic.Int64
	target := int64(b.N)
	b.ReportAllocs()
	start := time.Now()
	b.ResetTimer()

	var wg sync.WaitGroup
	wg.Add(clients)
	for i := 0; i < clients; i++ {
		c := conns[i]
		go func() {
			defer wg.Done()
			buf := make([]byte, 64)
			for {
				if count.Add(1) > target {
					return
				}
				for j := 0; j < burst; j++ {
					if _, err := c.Write(payload); err != nil {
						b.Error(err)
						return
					}
				}
				for j := 0; j < burst; j++ {
					n, err := c.Read(buf)
					if err != nil {
						b.Error(err)
						return
					}
					if n != len(payload) {
						b.Errorf("UDP reply was %d bytes, want %d", n, len(payload))
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
	elapsed := time.Since(start)
	b.ReportMetric(float64(b.N)*float64(burst)/elapsed.Seconds(), "pkt/s")
}

// BenchmarkUDPSourceLimiter measures the SourceTokenBucket concurrency hot path.
func BenchmarkUDPSourceLimiter(b *testing.B) {
	limiter, err := NewSourceTokenBucket(1e9, 1e9)
	if err != nil {
		b.Fatal(err)
	}
	addrs := []netip.AddrPort{
		netip.MustParseAddrPort("192.0.2.1:1000"),
		netip.MustParseAddrPort("192.0.2.2:1001"),
		netip.MustParseAddrPort("[2001:db8::1]:1002"),
		netip.MustParseAddrPort("198.51.100.4:1003"),
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_ = limiter.Allow(addrs[i&3])
			i++
		}
	})
}
