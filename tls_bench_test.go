package breeze

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"

	"github.com/nelthaarion/gnetplus/v2"
)

// tls_bench_test.go — what native TLS costs the server.
//
// BenchmarkTLSRecordPath is the event-loop work per request on an established
// connection — decrypt, the inner handler, encrypt, one flush — next to the same
// inner handler on plaintext. The benchmark goroutine plays the event loop; the
// client's records are produced while the timer is stopped, so only server work is
// timed and counted.
//
// BenchmarkTLSHandshake is one complete handshake plus a one-byte echo, client and
// server in the same process, through Breeze's TLS layer and through crypto/tls on a
// net.Conn (the standard-library baseline), per certificate type, full and resumed.
// Server-only CPU per handshake is measured out of process by perf/tlsbench.

// captureConn is the client's transport: the pipe during the handshake, then a
// buffer the benchmark feeds to the server itself.
type captureConn struct {
	net.Conn
	capture bool
	buf     []byte
}

func (c *captureConn) Write(p []byte) (int, error) {
	if !c.capture {
		return c.Conn.Write(p)
	}
	c.buf = append(c.buf, p...)
	return len(p), nil
}

// benchEcho echoes without recording anything.
type benchEcho struct{ gnetplus.BuiltinEventEngine }

func (*benchEcho) OnTraffic(c gnetplus.Conn) gnetplus.Action {
	if b, _ := c.Next(-1); len(b) > 0 {
		_, _ = c.Write(b)
	}
	return gnetplus.None
}

func newBenchBreeze() *Breeze {
	router := NewRouter()
	router.Handle(GET, "/hello", func(c *Context) error { return c.WriteString("hello, world") })
	return New(router, NewEventLoopWorkerPool(1))
}

var benchHTTPRequest = []byte("GET /hello HTTP/1.1\r\nHost: localhost\r\nUser-Agent: bench\r\nAccept: */*\r\n\r\n")

// onLoop runs f on l and waits for it.
func onLoop(l *memLoop, f func()) {
	done := make(chan struct{})
	l.post(func() {
		f()
		close(done)
	})
	<-done
}

type tlsBenchConn struct {
	h      gnetplus.EventHandler
	m      *memServer
	conn   *memConn
	client *tls.Conn
	cc     *captureConn
	inbuf  []byte
	bounds []int
}

// newTLSBenchConn completes a handshake over the in-memory loop, waits for the server's
// data phase and then hands the connection to the benchmark goroutine.
func newTLSBenchConn(b *testing.B, inner gnetplus.EventHandler, mod func(*TLSConfig), clientMod func(*tls.Config)) *tlsBenchConn {
	b.Helper()
	h := newTestTLSHandler(b, inner, mod)
	m := newMemServer(b, h, nil)
	cc := &captureConn{Conn: m.client}
	cfg := testCerts(b).clientConfig()
	if clientMod != nil {
		clientMod(cfg)
	}
	client := tls.Client(cc, cfg)
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	if err := client.Handshake(); err != nil {
		b.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var state int32
		onLoop(m.loop, func() {
			if s, ok := m.conn.ctx.(*tlsSession); ok {
				state = s.state.Load()
			}
		})
		if state == tlsStateData {
			break
		}
		if time.Now().After(deadline) {
			b.Fatal("the server never reached the data phase")
		}
		time.Sleep(time.Millisecond)
	}
	onLoop(m.loop, func() { m.conn.discard = true })
	cc.capture = true
	_ = client.SetDeadline(time.Time{})
	b.Cleanup(m.close)
	return &tlsBenchConn{h: h, m: m, conn: m.conn, client: client, cc: cc}
}

func (p *tlsBenchConn) run(b *testing.B, req []byte) {
	const batch = 256
	b.SetBytes(int64(len(req)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; {
		b.StopTimer()
		n := min(batch, b.N-i)
		p.cc.buf = p.cc.buf[:0]
		p.bounds = p.bounds[:0]
		for j := 0; j < n; j++ {
			if _, err := p.client.Write(req); err != nil {
				b.Fatal(err)
			}
			p.bounds = append(p.bounds, len(p.cc.buf))
		}
		b.StartTimer()
		start := 0
		for _, end := range p.bounds {
			p.inbuf = append(p.inbuf[:0], p.cc.buf[start:end]...)
			p.conn.in = p.inbuf
			if a := p.h.OnTraffic(p.conn); a != gnetplus.None {
				b.Fatalf("OnTraffic returned %v", a)
			}
			start = end
		}
		i += n
	}
	b.StopTimer()
	if p.conn.discarded == 0 {
		b.Fatal("the server wrote nothing")
	}
}

func runPlainBench(b *testing.B, inner gnetplus.EventHandler, req []byte) {
	c := &memConn{discard: true, addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}}
	if _, a := inner.OnOpen(c); a != gnetplus.None {
		b.Fatal("OnOpen refused the connection")
	}
	var inbuf []byte
	b.SetBytes(int64(len(req)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		inbuf = append(inbuf[:0], req...)
		c.in = inbuf
		if a := inner.OnTraffic(c); a != gnetplus.None {
			b.Fatalf("OnTraffic returned %v", a)
		}
	}
	b.StopTimer()
	if c.discarded == 0 {
		b.Fatal("the handler wrote nothing")
	}
}

func BenchmarkTLSRecordPath(b *testing.B) {
	type variant struct {
		name      string
		mod       func(*TLSConfig)
		clientMod func(*tls.Config)
	}
	tls12 := func(suite uint16) variant {
		return variant{
			name: "tls12-" + map[uint16]string{
				tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256:       "aes128gcm",
				tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256: "chacha20",
			}[suite],
			mod:       func(c *TLSConfig) { c.MaxVersion = tls.VersionTLS12 },
			clientMod: func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12; c.CipherSuites = []uint16{suite} },
		}
	}
	variants := []variant{
		{name: "tls13-aes128gcm"},
		tls12(tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256),
		tls12(tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256),
	}
	payloads := []struct {
		name string
		req  []byte
	}{
		{"echo-64B", bytes.Repeat([]byte("a"), 64)},
		{"echo-1KiB", bytes.Repeat([]byte("b"), 1<<10)},
		{"echo-16KiB", bytes.Repeat([]byte("c"), 16<<10)},
	}
	for _, p := range payloads {
		b.Run(p.name+"/plain", func(b *testing.B) { runPlainBench(b, &benchEcho{}, p.req) })
		for _, v := range variants {
			b.Run(p.name+"/"+v.name, func(b *testing.B) {
				newTLSBenchConn(b, &benchEcho{}, v.mod, v.clientMod).run(b, p.req)
			})
		}
	}
	b.Run("breeze-hello/plain", func(b *testing.B) { runPlainBench(b, newBenchBreeze(), benchHTTPRequest) })
	b.Run("breeze-hello/tls13-aes128gcm", func(b *testing.B) {
		newTLSBenchConn(b, newBenchBreeze(), nil, nil).run(b, benchHTTPRequest)
	})
}

// --- handshakes ---

func pingPong(tb testing.TB, c *tls.Conn) {
	if _, err := c.Write([]byte{'x'}); err != nil {
		tb.Fatal(err)
	}
	var one [1]byte
	if _, err := io.ReadFull(c, one[:]); err != nil {
		tb.Fatal(err)
	}
}

func breezeHandshakeOnce(tb testing.TB, h *tlsHandler, cfg *tls.Config, wantResumed bool) {
	m := newMemServer(tb, h, nil)
	c := tls.Client(m.client, cfg)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if err := c.Handshake(); err != nil {
		tb.Fatal(err)
	}
	pingPong(tb, c)
	if c.ConnectionState().DidResume != wantResumed {
		tb.Fatalf("resumed = %v, want %v", !wantResumed, wantResumed)
	}
	m.close()
}

// plumbedConn gives crypto/tls's own server the plumbing memServer gives the TLS
// layer — a pump goroutine with a 64 KiB read buffer feeding a 1024-entry queue, and
// a 1024-entry write queue drained by a writer goroutine — so that the two handshake
// benchmarks differ only in the server under test. (A bare net.Pipe also deadlocks:
// it is unbuffered, and both peers can be writing at once.)
type plumbedConn struct {
	net.Conn
	rq      chan []byte
	pending []byte
	wq      chan []byte
	wdone   chan struct{}
}

func newPlumbedConn(c net.Conn) *plumbedConn {
	p := &plumbedConn{Conn: c, rq: make(chan []byte, 1024), wq: make(chan []byte, 1024), wdone: make(chan struct{})}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				p.rq <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				close(p.rq)
				return
			}
		}
	}()
	go func() {
		defer close(p.wdone)
		for b := range p.wq {
			if _, err := c.Write(b); err != nil {
				for range p.wq {
				}
				return
			}
		}
	}()
	return p
}

func (p *plumbedConn) Read(b []byte) (int, error) {
	if len(p.pending) == 0 {
		next, ok := <-p.rq
		if !ok {
			return 0, io.EOF
		}
		p.pending = next
	}
	n := copy(b, p.pending)
	p.pending = p.pending[n:]
	return n, nil
}

func (p *plumbedConn) Write(b []byte) (int, error) {
	p.wq <- append([]byte(nil), b...)
	return len(b), nil
}

func (p *plumbedConn) Close() error {
	close(p.wq)
	<-p.wdone
	return p.Conn.Close()
}

func stdlibHandshakeOnce(tb testing.TB, serverCfg, cfg *tls.Config, wantResumed bool) {
	cli, srv := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pc := newPlumbedConn(srv)
		defer pc.Close()
		s := tls.Server(pc, serverCfg)
		if err := s.Handshake(); err != nil {
			return
		}
		var one [1]byte
		if _, err := io.ReadFull(s, one[:]); err == nil {
			_, _ = s.Write(one[:])
		}
		_, _ = io.Copy(io.Discard, s)
	}()
	c := tls.Client(cli, cfg)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if err := c.Handshake(); err != nil {
		tb.Fatal(err)
	}
	pingPong(tb, c)
	if c.ConnectionState().DidResume != wantResumed {
		tb.Fatalf("resumed = %v, want %v", !wantResumed, wantResumed)
	}
	_ = cli.Close()
	<-done
}

func BenchmarkTLSHandshake(b *testing.B) {
	p := testCerts(b)
	type tc struct {
		cert    string
		pair    tls.Certificate
		version uint16
	}
	cases := []tc{
		{"ecdsa-p256", p.server, tls.VersionTLS13},
		{"rsa-2048", p.serverRSA, tls.VersionTLS13},
		{"ed25519", p.serverEd, tls.VersionTLS13},
		{"ecdsa-p256", p.server, tls.VersionTLS12},
	}
	for _, c := range cases {
		for _, resumed := range []bool{false, true} {
			kind := "full"
			if resumed {
				kind = "resumed"
			}
			name := c.cert + "/" + tlsVersionName(c.version) + "/" + kind
			newConfigs := func(b *testing.B) (*tlsHandler, *tls.Config) {
				h := newTestTLSHandler(b, &benchEcho{}, func(cfg *TLSConfig) {
					cfg.Certificates = []tls.Certificate{c.pair}
					cfg.MaxVersion = c.version
				})
				client := p.clientConfig()
				client.MaxVersion = c.version
				if resumed {
					client.ClientSessionCache = tls.NewLRUClientSessionCache(4)
				}
				return h, client
			}
			b.Run(name+"/breeze", func(b *testing.B) {
				h, client := newConfigs(b)
				if resumed {
					breezeHandshakeOnce(b, h, client, false) // obtain a ticket
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					breezeHandshakeOnce(b, h, client, resumed)
				}
			})
			b.Run(name+"/stdlib", func(b *testing.B) {
				h, client := newConfigs(b)
				if resumed {
					stdlibHandshakeOnce(b, h.settings.base, client, false)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					stdlibHandshakeOnce(b, h.settings.base, client, resumed)
				}
			})
		}
	}
}
