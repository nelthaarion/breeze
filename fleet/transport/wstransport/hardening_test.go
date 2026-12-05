package wstransport

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// silentServer accepts connections and answers nothing: the handshake never completes.
func silentServer(t *testing.T, onConn func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if onConn != nil {
					onConn(c)
					return
				}
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	return "ws://" + ln.Addr().String() + "/fleet/ws"
}

// The Tracer gives each export two seconds and shares one goroutine between exports and
// heartbeats. The transport used to apply its own ten-second timeout to every step
// regardless, so one unresponsive aggregator stalled both for far longer than the
// aggregator's heartbeat deadline.
func TestPublishHonoursTheContextDeadline(t *testing.T) {
	url := silentServer(t, nil)
	tr := New(Config{AggregatorWSURL: url, Timeout: 10 * time.Second})
	defer tr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := tr.ExportSpans(ctx, "", testSpans())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("an export to a server that never answers succeeded")
	}
	if elapsed > 2*time.Second {
		t.Errorf("the export held its goroutine for %v despite a 300ms deadline", elapsed)
	}
}

// The deadline covers the whole operation — dial, authenticate, write — not each step: a
// server that answers slowly at every step must not be able to add them up.
func TestTheDeadlineIsSharedByEveryStep(t *testing.T) {
	url := silentServer(t, func(c net.Conn) {
		// Accept the upgrade, then go quiet before the auth reply.
		buf := make([]byte, 4096)
		n, _ := c.Read(buf)
		key := ""
		for _, line := range strings.Split(string(buf[:n]), "\r\n") {
			if strings.HasPrefix(strings.ToLower(line), "sec-websocket-key:") {
				key = strings.TrimSpace(line[len("sec-websocket-key:"):])
			}
		}
		_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + acceptKey(key) + "\r\n\r\n"))
		time.Sleep(5 * time.Second)
	})
	tr := New(Config{AggregatorWSURL: url, Timeout: 10 * time.Second})
	defer tr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := tr.ExportSpans(ctx, "", testSpans()); err == nil {
		t.Fatal("expected a timeout waiting for the auth reply")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v for a 400ms deadline", elapsed)
	}
}

func TestAnAlreadyExpiredDeadlineFailsAtOnce(t *testing.T) {
	url := silentServer(t, nil)
	tr := New(Config{AggregatorWSURL: url})
	defer tr.Close()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := tr.ExportSpans(ctx, "", testSpans()); err == nil {
		t.Error("an export with an expired deadline succeeded")
	}
}

// Whatever answers on a wrong address must not be able to make the dialer buffer without
// limit while it reads the upgrade response.
func TestHandshakeResponseIsBounded(t *testing.T) {
	cases := map[string]func(net.Conn){
		"an endless header line": func(c net.Conn) {
			buf := make([]byte, 4096)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nX-Junk: "))
			chunk := []byte(strings.Repeat("a", 4096))
			for i := 0; i < 2000; i++ { // 8 MB, far more than a line may be
				if _, err := c.Write(chunk); err != nil {
					return
				}
			}
		},
		"endless headers": func(c net.Conn) {
			buf := make([]byte, 4096)
			_, _ = c.Read(buf)
			_, _ = c.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n"))
			for i := 0; i < 5000; i++ {
				if _, err := c.Write([]byte("X-H: v\r\n")); err != nil {
					return
				}
			}
		},
	}
	for name, behave := range cases {
		t.Run(name, func(t *testing.T) {
			url := silentServer(t, behave)
			tr := New(Config{AggregatorWSURL: url, Timeout: 5 * time.Second})
			defer tr.Close()
			start := time.Now()
			err := tr.ExportSpans(context.Background(), "", testSpans())
			if err == nil {
				t.Fatal("a hostile handshake response was accepted")
			}
			if !strings.Contains(err.Error(), "too long") && !strings.Contains(err.Error(), "more than") {
				t.Errorf("error does not say the response was refused for its size: %v", err)
			}
			if time.Since(start) > 3*time.Second {
				t.Errorf("took %v: the dialer kept reading", time.Since(start))
			}
		})
	}
}
