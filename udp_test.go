package breeze

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

func udpTestAddress(t *testing.T, network string) string {
	t.Helper()
	ip := net.ParseIP("127.0.0.1")
	if network == "udp6" {
		ip = net.ParseIP("::1")
	}
	conn, err := net.ListenUDP(network, &net.UDPAddr{IP: ip, Port: 0})
	if err != nil {
		if network == "udp6" {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		t.Fatal(err)
	}
	address := conn.LocalAddr().String()
	_ = conn.Close()
	return address
}

func startUDPTestServer(t *testing.T, cfg UDPConfig, handler DatagramHandler) (*UDPServer, chan error) {
	t.Helper()
	server, err := NewUDPServer(cfg, handler)
	if err != nil {
		t.Fatal(err)
	}
	server.initChannels()
	done := make(chan error, 1)
	go func() { done <- server.Run() }()
	select {
	case <-server.booted:
	case err := <-done:
		t.Fatalf("UDP Run ended during boot: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("UDP server did not boot")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Stop(ctx); err != nil && !errors.Is(err, ErrNotRunning) {
			t.Errorf("UDP Stop: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("UDP Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("UDP Run did not return")
		}
	})
	return server, done
}

func udpTestClient(t *testing.T, network string) *net.UDPConn {
	t.Helper()
	var local *net.UDPAddr
	if network == "udp6" {
		local = &net.UDPAddr{IP: net.ParseIP("::1")}
	}
	conn, err := net.ListenUDP(network, local)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func udpExchange(t *testing.T, client *net.UDPConn, address string, payload []byte) []byte {
	t.Helper()
	dst, err := net.ResolveUDPAddr(client.LocalAddr().Network(), address)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.WriteToUDP(payload, dst); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65536)
	n, _, err := client.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), buf[:n]...)
}

func TestUDPLoopbackEchoAfterCallback(t *testing.T) {
	for _, network := range []string{"udp4", "udp6"} {
		t.Run(network, func(t *testing.T) {
			address := udpTestAddress(t, network)
			handler := DatagramHandlerFunc(func(src netip.AddrPort, p []byte, reply UDPSender) {
				owned := append([]byte(nil), p...)
				go func() { _ = reply.SendTo(src, owned) }()
			})
			server, _ := startUDPTestServer(t, UDPConfig{Addresses: []string{address}, EventLoops: 2, ReusePort: true}, handler)
			client := udpTestClient(t, network)
			if got := string(udpExchange(t, client, address, []byte("echo"))); got != "echo" {
				t.Fatalf("echo = %q", got)
			}
			// The client can read the echo the moment the send syscall has handed it over,
			// before the sender has counted it, so the transmit counters are waited for
			// rather than read. The receive side is counted before the handler runs.
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
				stats := server.Stats()
				if stats.RXDatagrams == 1 && stats.TXDatagrams == 1 && stats.RXBytes == 4 && stats.TXBytes == 4 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("unexpected stats: %+v", stats)
				}
			}
		})
	}
}

func TestUDPMultiplePortsOversizePanicAndBatch(t *testing.T) {
	address1, address2 := udpTestAddress(t, "udp4"), udpTestAddress(t, "udp4")
	handler := DatagramHandlerFunc(func(src netip.AddrPort, p []byte, reply UDPSender) {
		switch string(p) {
		case "panic":
			panic("contained")
		default:
			_ = reply.SendBatch([]Datagram{{Dst: src, Payload: p}, {Dst: src, Payload: p}})
		}
	})
	server, _ := startUDPTestServer(t, UDPConfig{Addresses: []string{address1, address2}, MaxDatagramSize: 32, PoisonBuffers: true}, handler)
	client := udpTestClient(t, "udp4")
	for _, address := range []string{address1, address2} {
		if got := string(udpExchange(t, client, address, []byte("one"))); got != "one" {
			t.Fatalf("first batch response = %q", got)
		}
		_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
		buf := make([]byte, 32)
		n, _, err := client.ReadFromUDP(buf)
		if err != nil || string(buf[:n]) != "one" {
			t.Fatalf("second batch response = %q, err=%v", buf[:n], err)
		}
	}
	dst, _ := net.ResolveUDPAddr("udp4", address1)
	_, _ = client.WriteToUDP([]byte("this datagram is larger than thirty-two bytes"), dst)
	_ = client.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	_, _, err := client.ReadFromUDP(make([]byte, 64))
	if err == nil {
		t.Fatal("oversize datagram unexpectedly answered")
	}
	_, _ = client.WriteToUDP([]byte("panic"), dst)
	if got := string(udpExchange(t, client, address1, []byte("alive"))); got != "alive" {
		t.Fatalf("panic containment failed: %q", got)
	}
	stats := server.Stats()
	if stats.Oversize != 1 || stats.Panics != 1 || stats.Drops != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

type udpPoisonProbe struct {
	mu     sync.Mutex
	stored []byte
	result chan bool
}

func (h *udpPoisonProbe) OnDatagram(_ netip.AddrPort, p []byte, _ UDPSender) {
	h.mu.Lock()
	h.stored = p
	h.mu.Unlock()
}

func (h *udpPoisonProbe) OnTick(time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stored == nil || h.result == nil {
		return
	}
	for _, b := range h.stored {
		if b != 0 {
			h.result <- false
			h.result = nil
			return
		}
	}
	h.result <- true
	h.result = nil
}

func TestUDPPoisonAfterCallback(t *testing.T) {
	address := udpTestAddress(t, "udp4")
	handler := &udpPoisonProbe{result: make(chan bool, 1)}
	result := handler.result // Never read the mutable field after the tick starts.
	startUDPTestServer(t, UDPConfig{Addresses: []string{address}, PoisonBuffers: true, TickInterval: 10 * time.Millisecond}, handler)
	client := udpTestClient(t, "udp4")
	dst, _ := net.ResolveUDPAddr("udp4", address)
	if _, err := client.WriteToUDP([]byte("borrowed"), dst); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("retained payload was not poisoned after OnDatagram returned")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("poison check did not run")
	}
}
