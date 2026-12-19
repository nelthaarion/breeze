package breeze

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func tcpTestAddress(t *testing.T, network string) string {
	t.Helper()
	address := "127.0.0.1:0"
	if network == "tcp6" {
		address = "[::1]:0"
	}
	listener, err := net.Listen(network, address)
	if err != nil {
		if network == "tcp6" {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		t.Fatal(err)
	}
	result := listener.Addr().String()
	_ = listener.Close()
	return result
}

func startTCPTestServer(t *testing.T, cfg TCPConfig, framer Framer, protocol TCPProtocol, configure ...func(*TCPServer)) *TCPServer {
	t.Helper()
	server, err := NewTCPServer(cfg, framer, protocol)
	if err != nil {
		t.Fatal(err)
	}
	server.initChannels()
	// Configuration is part of startup, not a post-launch control plane.
	for _, fn := range configure {
		fn(server)
	}
	done := make(chan error, 1)
	go func() { done <- server.Run() }()
	select {
	case <-server.booted:
	case err := <-done:
		t.Fatalf("TCP Run ended during boot: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("TCP server did not boot")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Stop(ctx); err != nil && !errors.Is(err, ErrNotRunning) {
			t.Errorf("TCP Stop: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("TCP Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("TCP Run did not return")
		}
	})
	return server
}

func tcpEchoProtocol(order binary.ByteOrder) TCPProtocol {
	return TCPProtocolFuncs{Frame: func(conn *TCPConn, frame []byte) error {
		wire, err := AppendLengthPrefix(nil, frame, order, 2)
		if err != nil {
			return err
		}
		// wire is freshly allocated and never used again, so ownership can be
		// transferred to the connection.
		return conn.SendOwned(wire)
	}}
}

func readTCPFrame(t *testing.T, conn net.Conn, order binary.ByteOrder) []byte {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var prefix [2]byte
	if _, err := io.ReadFull(conn, prefix[:]); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, order.Uint16(prefix[:]))
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestTCPLoopbackFragmentedPipelinedAndBlocking(t *testing.T) {
	for _, network := range []string{"tcp4", "tcp6"} {
		for _, inline := range []bool{true, false} {
			t.Run(network, func(t *testing.T) {
				address := tcpTestAddress(t, network)
				server := startTCPTestServer(t, TCPConfig{Addresses: []string{address}, EventLoops: 2, ReusePort: true},
					mustTCPFramer(t), tcpEchoProtocol(binary.BigEndian), func(server *TCPServer) {
						server.SetInlineExecution(inline)
						server.SetPool(NewEventLoopWorkerPool(2))
					})
				_ = server // Cleanup is owned by startTCPTestServer.
				conn, err := net.DialTimeout(network, address, 3*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				wire, _ := AppendLengthPrefix(nil, []byte("echo"), binary.BigEndian, 2)
				for _, b := range wire {
					if _, err := conn.Write([]byte{b}); err != nil {
						t.Fatal(err)
					}
				}
				if got := string(readTCPFrame(t, conn, binary.BigEndian)); got != "echo" {
					t.Fatalf("echo = %q", got)
				}
				batch := append([]byte(nil), wire...)
				batch = append(batch, wire...)
				if _, err := conn.Write(batch); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 2; i++ {
					if got := string(readTCPFrame(t, conn, binary.BigEndian)); got != "echo" {
						t.Fatalf("pipeline = %q", got)
					}
				}
			})
		}
	}
}

func mustTCPFramer(t *testing.T) Framer {
	t.Helper()
	framer, err := NewLengthPrefixFramer(binary.BigEndian, 2)
	if err != nil {
		t.Fatal(err)
	}
	return framer
}

func TestTCPOversizeMalformedAndFlood(t *testing.T) {
	t.Run("oversize", func(t *testing.T) {
		address := tcpTestAddress(t, "tcp4")
		server := startTCPTestServer(t, TCPConfig{Addresses: []string{address}, MaxFrameSize: 4}, mustTCPFramer(t), tcpEchoProtocol(binary.BigEndian))
		conn, err := net.Dial("tcp4", address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = conn.Write([]byte{0, 5, 'x'})
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadAll(conn); err != nil {
			t.Fatal(err)
		}
		if stats := server.Stats(); stats.Oversize != 1 {
			t.Fatalf("stats = %+v", stats)
		}
	})
	t.Run("malformed", func(t *testing.T) {
		address := tcpTestAddress(t, "tcp4")
		server := startTCPTestServer(t, TCPConfig{Addresses: []string{address}}, VarintFramer(), tcpEchoProtocol(binary.BigEndian))
		conn, err := net.Dial("tcp4", address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = conn.Write([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 1})
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.ReadAll(conn)
		if stats := server.Stats(); stats.Malformed != 1 {
			t.Fatalf("stats = %+v", stats)
		}
	})
	t.Run("flood", func(t *testing.T) {
		address := tcpTestAddress(t, "tcp4")
		startTCPTestServer(t, TCPConfig{Addresses: []string{address}, EventLoops: 2, ReusePort: true}, mustTCPFramer(t), tcpEchoProtocol(binary.BigEndian))
		conn, err := net.Dial("tcp4", address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		wire, _ := AppendLengthPrefix(nil, []byte("x"), binary.BigEndian, 2)
		batch := make([]byte, 0, len(wire)*100)
		for i := 0; i < 100; i++ {
			batch = append(batch, wire...)
		}
		if _, err := conn.Write(batch); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 100; i++ {
			if got := readTCPFrame(t, conn, binary.BigEndian); string(got) != "x" {
				t.Fatal("bad flood echo")
			}
		}
	})
}

func TestTCPUnlimitedPendingBytesStillStops(t *testing.T) {
	address := tcpTestAddress(t, "tcp4")
	startTCPTestServer(t, TCPConfig{Addresses: []string{address}, MaxPendingBytes: -1}, mustTCPFramer(t), tcpEchoProtocol(binary.BigEndian))
	conn, err := net.Dial("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	wire, _ := AppendLengthPrefix(nil, []byte("ok"), binary.BigEndian, 2)
	if _, err := conn.Write(wire); err != nil {
		t.Fatal(err)
	}
	if got := string(readTCPFrame(t, conn, binary.BigEndian)); got != "ok" {
		t.Fatalf("echo = %q", got)
	}
}

func TestTCPHandshakeTimeoutClosesSilentConnection(t *testing.T) {
	address := tcpTestAddress(t, "tcp4")
	server := startTCPTestServer(t, TCPConfig{
		Addresses: []string{address}, TickInterval: 10 * time.Millisecond, HandshakeTimeout: 50 * time.Millisecond,
	}, mustTCPFramer(t), tcpEchoProtocol(binary.BigEndian))
	conn, err := net.Dial("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadAll(conn); err != nil {
		t.Fatalf("silent connection did not close: %v", err)
	}
	if stats := server.Stats(); stats.HandshakeClosed != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestAppendLengthPrefixOneAllocationAndReusable(t *testing.T) {
	payload := []byte("0123456789")
	allocs := testing.AllocsPerRun(100, func() {
		if _, err := AppendLengthPrefix(nil, payload, binary.BigEndian, 2); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 1 {
		t.Fatalf("allocations per append = %v, want at most 1", allocs)
	}
	first, err := AppendLengthPrefix(nil, payload, binary.BigEndian, 2)
	if err != nil {
		t.Fatal(err)
	}
	second, err := AppendLengthPrefix(first[:0], payload, binary.BigEndian, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != len(first) || second[2:] == nil || string(second[2:]) != string(payload) {
		t.Fatalf("reused append = %q", second)
	}
}

func TestAppendLengthPrefixWithOverlappingPayload(t *testing.T) {
	buf := make([]byte, 3, 5)
	copy(buf, "abc")
	got, err := AppendLengthPrefix(buf[:0], buf, binary.BigEndian, 2)
	if err != nil || string(got) != "\x00\x03abc" {
		t.Fatalf("overlapping append: got %q, err=%v", got, err)
	}
}

func TestTCPSendOnLoopCopiesBeforeReturn(t *testing.T) {
	address := tcpTestAddress(t, "tcp4")
	startTCPTestServer(t, TCPConfig{Addresses: []string{address}}, mustTCPFramer(t), TCPProtocolFuncs{
		Frame: func(c *TCPConn, frame []byte) error {
			wire, err := AppendLengthPrefix(nil, frame, binary.BigEndian, 2)
			if err == nil {
				err = c.SendOnLoop(wire)
				clear(wire)
			}
			return err
		},
	})
	c, err := net.DialTimeout("tcp4", address, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var batch []byte
	for _, frame := range []string{"one", "two", "three"} {
		batch, err = AppendLengthPrefix(batch, []byte(frame), binary.BigEndian, 2)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Write(batch); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"one", "two", "three"} {
		if got := string(readTCPFrame(t, c, binary.BigEndian)); got != want {
			t.Fatalf("echo = %q, want %q", got, want)
		}
	}
}
