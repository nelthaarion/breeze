package breeze

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"testing"
)

func BenchmarkPRE02UDPLoopback(b *testing.B) {
	for _, implementation := range []string{"NetUDPConn", "Breeze"} {
		b.Run(implementation, func(b *testing.B) {
			probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
			if err != nil {
				b.Fatal(err)
			}
			address := probe.LocalAddr().String()
			_ = probe.Close()
			var stop func()
			if implementation == "NetUDPConn" {
				conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: probe.LocalAddr().(*net.UDPAddr).Port})
				if err != nil {
					b.Fatal(err)
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					buf := make([]byte, 2048)
					for {
						n, src, err := conn.ReadFromUDP(buf)
						if err != nil {
							return
						}
						_, _ = conn.WriteToUDP(buf[:n], src)
					}
				}()
				stop = func() { _ = conn.Close(); <-done }
			} else {
				server, err := NewUDPServer(UDPConfig{Addresses: []string{address}}, DatagramHandlerFunc(func(src netip.AddrPort, p []byte, reply UDPSender) { _ = reply.SendTo(src, p) }))
				if err != nil {
					b.Fatal(err)
				}
				server.initChannels()
				done := make(chan error, 1)
				go func() { done <- server.Run() }()
				<-server.booted
				stop = func() { _ = server.Stop(context.Background()); <-done }
			}
			defer stop()
			dst, _ := net.ResolveUDPAddr("udp4", address)
			client, err := net.DialUDP("udp4", nil, dst)
			if err != nil {
				b.Fatal(err)
			}
			defer client.Close()
			payload := bytes.Repeat([]byte("u"), 32)
			received := make([]byte, 64)
			b.SetBytes(32)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := client.Write(payload); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(client, received[:32]); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkPRE02TCPSmallFrame(b *testing.B) {
	for _, implementation := range []string{"WebSocketBinary", "BreezeTCP"} {
		b.Run(implementation, func(b *testing.B) {
			port := wsBenchPort(b)
			address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
			var stop func()
			if implementation == "BreezeTCP" {
				server, err := NewTCPServer(TCPConfig{Addresses: []string{address}}, mustTCPFramerB(b), tcpEchoProtocol(binary.BigEndian))
				if err != nil {
					b.Fatal(err)
				}
				server.initChannels()
				done := make(chan error, 1)
				go func() { done <- server.Run() }()
				<-server.booted
				stop = func() { _ = server.Stop(context.Background()); <-done }
			} else {
				app := New(NewRouter(), NewEventLoopWorkerPool(1))
				app.WebSocketWithOptions("/ws", &WSHandlerFunc{Message: func(c *WSConn, op byte, p []byte) { _ = c.Send(op, p) }}, WSOptions{Inline: true})
				app.initShutdownState()
				done := make(chan error, 1)
				go func() { done <- app.RunOn("127.0.0.1", port, false) }()
				<-app.booted
				stop = func() { ctx := context.Background(); _ = app.Stop(ctx); app.Pool.Shutdown(ctx); <-done }
			}
			defer stop()
			conn, err := net.Dial("tcp4", address)
			if err != nil {
				b.Fatal(err)
			}
			defer conn.Close()
			var request, response []byte
			reader := bufio.NewReader(conn)
			if implementation == "BreezeTCP" {
				request, _ = AppendLengthPrefix(nil, bytes.Repeat([]byte("t"), 32), binary.BigEndian, 2)
				response = make([]byte, len(request))
			} else {
				fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						b.Fatal(err)
					}
					if line == "\r\n" {
						break
					}
				}
				request = buildWSFrameMasked(wsOpBinary, bytes.Repeat([]byte("t"), 32))
				response = make([]byte, len(buildWSFrame(wsOpBinary, make([]byte, 32))))
			}
			b.SetBytes(32)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := conn.Write(request); err != nil {
					b.Fatal(err)
				}
				if _, err := io.ReadFull(reader, response); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func mustTCPFramerB(b *testing.B) Framer {
	b.Helper()
	framer, err := NewLengthPrefixFramer(binary.BigEndian, 2)
	if err != nil {
		b.Fatal(err)
	}
	return framer
}
