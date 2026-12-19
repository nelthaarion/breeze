package breeze

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nelthaarion/gnetplus/v2"
)

// tls_harness_test.go — certificates for the TLS tests, and an in-memory gnet loop
// that drives the real TLS handler without sockets, so tests can choose exactly how
// the client's bytes are split into reads.

// testPKI is a CA with a server and a client certificate.
type testPKI struct {
	caCert     *x509.Certificate
	caKey      *ecdsa.PrivateKey
	caPEM      []byte
	pool       *x509.CertPool
	server     tls.Certificate
	client     tls.Certificate
	serverPEM  []byte
	serverKey  []byte
	serverRSA  tls.Certificate
	serverEd   tls.Certificate
	serialSeed int64
}

var (
	pkiOnce sync.Once
	pki     *testPKI
)

func testCerts(t testing.TB) *testPKI {
	t.Helper()
	pkiOnce.Do(func() { pki = newTestPKI() })
	return pki
}

// newTestPKI builds an independent CA with server and client certificates.
func newTestPKI() *testPKI {
	p := &testPKI{serialSeed: 100}
	p.caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Breeze Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &p.caKey.PublicKey, p.caKey)
	if err != nil {
		panic(err)
	}
	p.caCert, _ = x509.ParseCertificate(der)
	p.caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	p.pool = x509.NewCertPool()
	p.pool.AddCert(p.caCert)
	var keyDER []byte
	p.server, p.serverPEM, keyDER = p.issue("localhost", false, "ecdsa")
	p.serverKey = keyDER
	p.client, _, _ = p.issue("client-1", true, "ecdsa")
	p.serverRSA, _, _ = p.issue("localhost", false, "rsa")
	p.serverEd, _, _ = p.issue("localhost", false, "ed25519")
	return p
}

// issue signs a leaf certificate; it returns the tls.Certificate and PEM encodings.
func (p *testPKI) issue(name string, client bool, kind string) (tls.Certificate, []byte, []byte) {
	p.serialSeed++
	var pub, priv any
	switch kind {
	case "rsa":
		k, _ := rsa.GenerateKey(rand.Reader, 2048)
		pub, priv = &k.PublicKey, k
	case "ed25519":
		pk, k, _ := ed25519.GenerateKey(rand.Reader)
		pub, priv = pk, k
	default:
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		pub, priv = &k.PublicKey, k
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(p.serialSeed),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(23 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if client {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, pub, p.caKey)
	if err != nil {
		panic(err)
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(priv)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		panic(err)
	}
	return cert, certPEM, keyPEM
}

// writePair writes a fresh server certificate to dir and returns its serial.
func (p *testPKI) writePair(t testing.TB, dir string) (certFile, keyFile string, serial int64) {
	t.Helper()
	_, certPEM, keyPEM := p.issue("localhost", false, "ecdsa")
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, p.serialSeed
}

func (p *testPKI) clientConfig() *tls.Config {
	return &tls.Config{RootCAs: p.pool, ServerName: "localhost", MinVersion: tls.VersionTLS12}
}

// --- in-memory gnet loop ---

// memLoop runs tasks one at a time, like a gnet event loop.
type memLoop struct {
	mu     sync.Mutex
	cond   *sync.Cond
	tasks  []func()
	closed bool
	done   chan struct{}
}

func newMemLoop() *memLoop {
	l := &memLoop{done: make(chan struct{})}
	l.cond = sync.NewCond(&l.mu)
	go l.run()
	return l
}

func (l *memLoop) run() {
	defer close(l.done)
	for {
		l.mu.Lock()
		for len(l.tasks) == 0 && !l.closed {
			l.cond.Wait()
		}
		if len(l.tasks) == 0 && l.closed {
			l.mu.Unlock()
			return
		}
		task := l.tasks[0]
		l.tasks = l.tasks[1:]
		l.mu.Unlock()
		task()
	}
}

func (l *memLoop) post(f func()) {
	l.mu.Lock()
	l.tasks = append(l.tasks, f)
	l.mu.Unlock()
	l.cond.Signal()
}

func (l *memLoop) stop() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.cond.Signal()
	<-l.done
}

// memConn is a gnetplus.Conn backed by memLoop; the "socket" is a net.Pipe end.
type memConn struct {
	gnetplus.Conn
	loop     *memLoop
	h        gnetplus.EventHandler
	ctx      any
	in       []byte
	peer     net.Conn // the server side of the pipe
	wq       chan []byte
	isClosed bool
	closeErr error
	opened   bool
	addr     net.Addr
	// discard drops writes instead of queueing them for the pipe; benchmarks set it
	// once they drive the connection themselves.
	discard   bool
	discarded int
}

func (c *memConn) Next(n int) ([]byte, error) {
	b := c.in
	if n > 0 && n < len(b) {
		b = b[:n]
	}
	c.in = c.in[len(b):]
	return b, nil
}
func (c *memConn) Write(b []byte) (int, error) {
	if c.isClosed {
		return 0, net.ErrClosed
	}
	if c.discard {
		c.discarded += len(b)
		return len(b), nil
	}
	c.wq <- append([]byte(nil), b...)
	return len(b), nil
}
func (c *memConn) OutboundBuffered() int         { return 0 }
func (c *memConn) Flush() error                  { return nil }
func (c *memConn) Context() any                  { return c.ctx }
func (c *memConn) SetContext(v any)              { c.ctx = v }
func (c *memConn) Fd() int                       { return 42 }
func (c *memConn) RemoteAddr() net.Addr          { return c.addr }
func (c *memConn) LocalAddr() net.Addr           { return c.addr }
func (c *memConn) EventLoop() gnetplus.EventLoop { return nil }

func (c *memConn) Wake(cb gnetplus.AsyncCallback) error {
	c.loop.post(func() {
		if c.isClosed {
			return
		}
		c.handle(c.h.OnTraffic(c))
		if cb != nil {
			_ = cb(c, nil)
		}
	})
	return nil
}

func (c *memConn) AsyncWrite(b []byte, cb gnetplus.AsyncCallback) error {
	c.loop.post(func() {
		_, err := c.Write(b)
		if cb != nil {
			_ = cb(c, err)
		}
	})
	return nil
}

func (c *memConn) Close() error {
	c.loop.post(func() { c.closeNow(nil) })
	return nil
}

func (c *memConn) CloseWithCallback(cb gnetplus.AsyncCallback) error {
	c.loop.post(func() {
		c.closeNow(nil)
		if cb != nil {
			_ = cb(c, nil)
		}
	})
	return nil
}

func (c *memConn) handle(a gnetplus.Action) {
	if a == gnetplus.Close {
		c.closeNow(nil)
	}
}

func (c *memConn) closeNow(err error) {
	if c.isClosed {
		return
	}
	c.h.OnClose(c, err)
	c.isClosed = true
	close(c.wq)
}

// memServer is one connection to the TLS handler over memLoop, with the client end
// of the pipe returned for a crypto/tls client. split decides how bytes from the
// client are cut into reads: it receives the bytes the pump just read and returns
// the sizes of the reads to deliver them in.
type memServer struct {
	loop   *memLoop
	conn   *memConn
	client net.Conn
	done   chan struct{}
}

func newMemServer(t testing.TB, h gnetplus.EventHandler, split func([]byte) []int) *memServer {
	t.Helper()
	cli, srv := net.Pipe()
	loop := newMemLoop()
	c := &memConn{loop: loop, h: h, peer: srv, wq: make(chan []byte, 1024),
		addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50000}}
	m := &memServer{loop: loop, conn: c, client: cli, done: make(chan struct{})}
	// Writer: drains the loop's writes to the pipe without blocking the loop.
	go func() {
		for b := range c.wq {
			if _, err := srv.Write(b); err != nil {
				break
			}
		}
		_ = srv.Close()
	}()
	loop.post(func() {
		out, action := h.OnOpen(c)
		c.opened = true
		if len(out) > 0 {
			_, _ = c.Write(out)
		}
		c.handle(action)
	})
	// Pump: reads the client's bytes and delivers them as reads of chosen sizes.
	go func() {
		defer close(m.done)
		buf := make([]byte, 64<<10)
		for {
			n, err := srv.Read(buf)
			if n > 0 {
				data := append([]byte(nil), buf[:n]...)
				sizes := []int{len(data)}
				if split != nil {
					sizes = split(data)
				}
				off := 0
				for _, sz := range sizes {
					if sz <= 0 || off >= len(data) {
						continue
					}
					if off+sz > len(data) {
						sz = len(data) - off
					}
					chunk := data[off : off+sz]
					off += sz
					loop.post(func() {
						if c.isClosed {
							return
						}
						c.in = append(c.in, chunk...)
						c.handle(h.OnTraffic(c))
					})
				}
				if off < len(data) {
					rest := data[off:]
					loop.post(func() {
						if c.isClosed {
							return
						}
						c.in = append(c.in, rest...)
						c.handle(h.OnTraffic(c))
					})
				}
			}
			if err != nil {
				loop.post(func() {
					if err == io.EOF {
						c.closeNow(nil)
					} else {
						c.closeNow(err)
					}
				})
				return
			}
		}
	}()
	return m
}

func (m *memServer) close() {
	_ = m.client.Close()
	<-m.done
	m.loop.stop()
}

// echoHandler is a minimal inner handler: it echoes every byte, upper-cases nothing,
// and records what it saw.
type echoHandler struct {
	gnetplus.BuiltinEventEngine
	mu      sync.Mutex
	opened  int
	closed  int
	got     []byte
	lastErr error
}

func (e *echoHandler) OnOpen(c gnetplus.Conn) ([]byte, gnetplus.Action) {
	e.mu.Lock()
	e.opened++
	e.mu.Unlock()
	return nil, gnetplus.None
}

func (e *echoHandler) OnTraffic(c gnetplus.Conn) gnetplus.Action {
	b, _ := c.Next(-1)
	if len(b) == 0 {
		return gnetplus.None
	}
	e.mu.Lock()
	e.got = append(e.got, b...)
	e.mu.Unlock()
	_, _ = c.Write(b)
	return gnetplus.None
}

func (e *echoHandler) OnClose(c gnetplus.Conn, err error) gnetplus.Action {
	e.mu.Lock()
	e.closed++
	e.lastErr = err
	e.mu.Unlock()
	return gnetplus.None
}

func newTestTLSHandler(t testing.TB, inner gnetplus.EventHandler, mod func(*TLSConfig)) *tlsHandler {
	t.Helper()
	p := testCerts(t)
	cfg := TLSConfig{Certificates: []tls.Certificate{p.server}, HandshakeRatePerIP: TLSHandshakeRate{Rate: -1}}
	if mod != nil {
		mod(&cfg)
	}
	st, err := newTLSSettings(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	return newTLSHandler(inner, st, nil)
}
