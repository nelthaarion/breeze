package rpc

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestServerStop(t *testing.T) {
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	server := newListenServer()
	if err := server.beginRun(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.RunOn("127.0.0.1", port, false) }()
	select {
	case <-server.booted:
	case <-time.After(5 * time.Second):
		t.Fatal("RPC server did not boot")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RPC RunOn did not return")
	}
	if err := server.Stop(ctx); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	if err := server.RunOn("127.0.0.1", port, false); !errors.Is(err, ErrServerStopped) {
		t.Fatalf("restart error = %v", err)
	}
}
