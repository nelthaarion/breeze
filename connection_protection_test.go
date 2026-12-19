package breeze

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2/gnetcfg"
)

func TestProxyProtocolV1V2(t *testing.T) {
	v1 := []byte("PROXY TCP4 198.51.100.1 192.0.2.2 12345 80\r\nGET")
	header, consumed, err := parseProxyProtocol(v1)
	if err != nil || consumed != len(v1)-3 || header.source.String() != "198.51.100.1:12345" {
		t.Fatalf("v1 = %+v, %d, %v", header, consumed, err)
	}
	if _, _, err := parseProxyProtocol([]byte("PROXY TCP4 2001:db8::1 192.0.2.2 1 2\r\n")); err == nil {
		t.Fatal("v1 accepted a TCP6 address in TCP4")
	}
	for i := 1; i < len(v1)-3; i++ {
		_, _, _ = parseProxyProtocol(v1[:i]) // every split is safe; most are incomplete
	}
	v2 := append([]byte(nil), proxyV2Signature...)
	v2 = append(v2, 0x21, 0x11, 0, 12)
	v2 = append(v2, 198, 51, 100, 9, 192, 0, 2, 10)
	var ports [4]byte
	binary.BigEndian.PutUint16(ports[:2], 4242)
	binary.BigEndian.PutUint16(ports[2:], 80)
	v2 = append(v2, ports[:]...)
	v2 = append(v2, 'x')
	header, consumed, err = parseProxyProtocol(v2)
	if err != nil || consumed != len(v2)-1 || header.source.String() != "198.51.100.9:4242" {
		t.Fatalf("v2 = %+v, %d, %v", header, consumed, err)
	}
	local := append([]byte(nil), proxyV2Signature...)
	local = append(local, 0x20, 0, 0, 0)
	header, consumed, err = parseProxyProtocol(local)
	if err != nil || !header.local || consumed != len(local) {
		t.Fatalf("LOCAL = %+v, %d, %v", header, consumed, err)
	}
}

func FuzzProxyProtocol(f *testing.F) {
	f.Add([]byte("PROXY UNKNOWN\r\n"))
	f.Add([]byte("PROXY TCP6 2001:db8::1 2001:db8::2 1 2\r\n"))
	f.Add(proxyV2Signature)
	f.Fuzz(func(t *testing.T, data []byte) {
		_, consumed, err := parseProxyProtocol(data)
		if consumed < 0 || consumed > len(data) {
			t.Fatalf("consumed %d of %d", consumed, len(data))
		}
		if err == nil && consumed == 0 && len(data) > 65551 {
			t.Fatal("unbounded incomplete header")
		}
	})
}

func TestTrustedProxyResolverSpoofing(t *testing.T) {
	resolver, err := NewTrustedProxyResolver([]string{"127.0.0.0/8", "10.0.0.0/8", "2001:db8:ffff::/48"})
	if err != nil {
		t.Fatal(err)
	}
	peer := netip.MustParseAddrPort("203.0.113.5:1234")
	if got := resolver.Resolve(peer, "", "198.51.100.8"); got != peer.Addr() {
		t.Fatalf("untrusted peer spoofed %s", got)
	}
	peer = netip.MustParseAddrPort("127.0.0.1:1234")
	chain := "198.51.100.7, 203.0.113.9, 10.0.0.2"
	if got := resolver.Resolve(peer, "", chain).String(); got != "203.0.113.9" {
		t.Fatalf("trust boundary = %s", got)
	}
	forwarded := `for=198.51.100.8;proto=https, for="[2001:db8::7]:444"`
	if got := resolver.Resolve(peer, forwarded, "192.0.2.99").String(); got != "2001:db8::7" {
		t.Fatalf("Forwarded = %s", got)
	}
	if got := resolver.Resolve(peer, `for="unterminated`, "198.51.100.8"); got != peer.Addr() {
		t.Fatalf("malformed header = %s", got)
	}
}

func TestConnectionGuardCapsAndRate(t *testing.T) {
	guard, err := newConnectionProtection(ConnectionProtectionConfig{MaxConnections: 1, MaxConnectionsPerIP: 1, AcceptRate: 1, AcceptBurst: 1})
	if err != nil {
		t.Fatal(err)
	}
	ip := netip.MustParseAddr("192.0.2.1")
	if !guard.admit(ip) {
		t.Fatal("first connection rejected")
	}
	if guard.admit(ip) {
		t.Fatal("second connection exceeded caps/rate")
	}
	guard.release(ip)
	if guard.admit(ip) {
		t.Fatal("release unexpectedly refilled the accept-rate bucket")
	}
	guard.mu.Lock()
	guard.lastRate = time.Now().Add(-2 * time.Second)
	guard.mu.Unlock()
	if !guard.admit(ip) {
		t.Fatal("release did not free capacity after tokens refilled")
	}
	guard.release(ip)
}

func TestTCPProxyProtocolLiveAndStrict(t *testing.T) {
	address := tcpTestAddress(t, "tcp4")
	var frames atomic.Int64
	clients := make(chan string, 1)
	protocol := TCPProtocolFuncs{Frame: func(conn *TCPConn, frame []byte) error {
		frames.Add(1)
		clients <- conn.ClientAddr().String()
		wire, _ := AppendLengthPrefix(nil, frame, binary.BigEndian, 2)
		return conn.Send(wire)
	}}
	startTCPTestServer(t, TCPConfig{Addresses: []string{address}, Protection: ConnectionProtectionConfig{
		ProxyProtocol: ProxyProtocolConfig{Enabled: true, TrustedSources: []string{"127.0.0.0/8"}},
	}}, mustTCPFramer(t), protocol)
	conn, err := net.Dial("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	proxy := "PROXY TCP4 198.51.100.9 192.0.2.1 4242 80\r\n"
	for i := range proxy {
		if _, err := conn.Write([]byte{proxy[i]}); err != nil {
			t.Fatal(err)
		}
	}
	wire, _ := AppendLengthPrefix(nil, []byte("ok"), binary.BigEndian, 2)
	if _, err := conn.Write(wire); err != nil {
		t.Fatal(err)
	}
	if got := string(readTCPFrame(t, conn, binary.BigEndian)); got != "ok" {
		t.Fatalf("echo = %q", got)
	}
	if got := <-clients; got != "198.51.100.9:4242" {
		t.Fatalf("client = %q", got)
	}
	_ = conn.Close()
	plain, err := net.Dial("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	_, _ = plain.Write(wire)
	_ = plain.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.ReadAll(plain)
	if frames.Load() != 1 {
		t.Fatal("strict listener framed a connection without PROXY")
	}
}

func TestHTTPProxyClientIPAndHandshakeTimeout(t *testing.T) {
	router := NewRouter()
	router.Handle(GET, "/ip", func(ctx *Context) error { return ctx.WriteString(ctx.ClientIP().String()) })
	app := New(router, NewEventLoopWorkerPool(1))
	if err := app.SetConnectionProtection(ConnectionProtectionConfig{
		ProxyProtocol:  ProxyProtocolConfig{Enabled: true, TrustedSources: []string{"127.0.0.0/8"}},
		TrustedProxies: []string{"198.51.100.0/24"}, HandshakeTimeout: 40 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	app.SetEngineConfig(gnetcfg.Config{EventLoops: 1, TickInterval: 10 * time.Millisecond})
	port := wsTestPort(t)
	done := make(chan error, 1)
	go func() { done <- app.RunOn("127.0.0.1", port, false) }()
	wsWaitForListener(t, port)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := app.Stop(ctx); err != nil {
			t.Errorf("Stop: %v", err)
		}
		<-done
	}()
	conn, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	request := "PROXY TCP4 198.51.100.8 192.0.2.1 1234 80\r\n" +
		"GET /ip HTTP/1.1\r\nHost: test\r\nX-Forwarded-For: 203.0.113.77\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	response, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if !strings.HasSuffix(string(response), "203.0.113.77") {
		t.Fatalf("response = %q", response)
	}
	silent, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	_ = silent.SetReadDeadline(time.Now().Add(3 * time.Second))
	start := time.Now()
	_, _ = io.ReadAll(silent)
	if time.Since(start) > 2*time.Second {
		t.Fatal("pre-auth handshake timeout did not close silent connection")
	}
}

func TestProxyUnspecAndStrictWhitespace(t *testing.T) {
	unspec := append([]byte(nil), proxyV2Signature...)
	unspec = append(unspec, 0x21, 0x00, 0, 0)
	header, consumed, err := parseProxyProtocol(unspec)
	if err != nil || !header.local || consumed != len(unspec) {
		t.Fatalf("UNSPEC = %+v, %d, %v", header, consumed, err)
	}
	if _, _, err := parseProxyProtocol([]byte("PROXY  TCP4 198.51.100.1 192.0.2.2 1 2\r\n")); err == nil {
		t.Fatal("strict v1 accepted doubled whitespace")
	}
}
