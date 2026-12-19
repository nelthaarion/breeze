package rpc

import (
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProxyProtocolLiveStrict(t *testing.T) {
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	registry := NewRegistry()
	var calls atomic.Int64
	registry.Register("echo", func(ctx *Context) { calls.Add(1); ctx.Result("ok") })
	server := NewServer(registry)
	if err := server.SetProxyProtocol(true, []string{"127.0.0.0/8"}); err != nil {
		t.Fatal(err)
	}
	if err := server.beginRun(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.RunOn("127.0.0.1", port, false) }()
	select {
	case <-server.booted:
	case <-time.After(5 * time.Second):
		t.Fatal("no boot")
	}
	defer func() { _ = server.Stop(context.Background()); <-done }()
	address := probe.Addr().String()
	conn, err := net.Dial("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	header := "PROXY TCP4 198.51.100.1 192.0.2.1 1234 80\r\n"
	for i := range header {
		_, _ = conn.Write([]byte{header[i]})
	}
	_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"echo"}`))
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), `"ok"`) {
		t.Fatalf("response = %q, %v", buf[:n], err)
	}
	_ = conn.Close()
	plain, err := net.Dial("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	_, _ = plain.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"echo"}`))
	_ = plain.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.ReadAll(plain)
	if calls.Load() != 1 {
		t.Fatalf("method calls = %d", calls.Load())
	}
}
