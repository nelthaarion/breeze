package breeze

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2/gnetcfg"
)

// tls_integration_test.go — native TLS on the real gnet engine, with real clients.

type tlsTestServer struct {
	app  *Breeze
	port int
	addr string
}

func startTLSServer(t *testing.T, cfg TLSConfig, routes func(*Router), configure ...func(*Breeze)) *tlsTestServer {
	t.Helper()
	router := NewRouter()
	if routes != nil {
		routes(router)
	}
	app := New(router, NewEventLoopWorkerPool(4))
	app.SetEngineConfig(gnetcfg.Config{EventLoops: 2, TickInterval: 20 * time.Millisecond})
	for _, f := range configure {
		f(app)
	}
	if err := app.SetTLS(cfg); err != nil {
		t.Fatal(err)
	}
	port := wsTestPort(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = app.RunOn("127.0.0.1", port, false)
	}()
	wsWaitForListener(t, port)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.Stop(ctx)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return &tlsTestServer{app: app, port: port, addr: "127.0.0.1:" + strconv.Itoa(port)}
}

func defaultTLS(t *testing.T) TLSConfig {
	return TLSConfig{Certificates: []tls.Certificate{testCerts(t).server}}
}

func basicRoutes(r *Router) {
	r.Handle(GET, "/hello", func(c *Context) error {
		st := c.TLS()
		if st == nil {
			return c.WriteString("no tls")
		}
		return c.WriteString(fmt.Sprintf("hi %s %s %s", tlsVersionName(st.Version), st.NegotiatedProtocol,
			tls.CipherSuiteName(st.CipherSuite)))
	})
	r.Handle(POST, "/echo", func(c *Context) error { return c.HTML(c.Req.Body) })
	r.HandleBlocking(GET, "/slow", func(c *Context) error {
		time.Sleep(20 * time.Millisecond)
		return c.WriteString("slow done")
	})
	r.Handle(GET, "/whoami", func(c *Context) error {
		if st := c.TLS(); st != nil && len(st.PeerCertificates) > 0 {
			return c.WriteString("cert " + st.PeerCertificates[0].Subject.CommonName)
		}
		return c.WriteString("anonymous")
	})
}

func httpsClient(cfg *tls.Config) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}}
}

func get(t *testing.T, c *http.Client, url string) string {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: status %d %q", url, resp.StatusCode, b)
	}
	return string(b)
}

func TestTLSServerWithGoHTTPClient(t *testing.T) {
	srv := startTLSServer(t, defaultTLS(t), basicRoutes)
	p := testCerts(t)
	c := httpsClient(p.clientConfig())
	base := "https://localhost:" + strconv.Itoa(srv.port)
	got := get(t, c, base+"/hello")
	if !strings.HasPrefix(got, "hi TLS1.3 http/1.1 ") {
		t.Fatalf("/hello = %q (the client offered h2 too; ALPN must pick http/1.1)", got)
	}
	// Keep-alive: several requests, one connection.
	for i := 0; i < 20; i++ {
		get(t, c, base+"/hello")
	}
	// A 1 MiB body each way: many records, buffer growth, the 8 MiB default body limit.
	body := bytes.Repeat([]byte("0123456789abcdef"), 64<<10)
	resp, err := c.Post(base+"/echo", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	echoed, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(echoed, body) {
		t.Fatalf("echo of %d bytes returned %d", len(body), len(echoed))
	}
	// A blocking route: the worker answers through AsyncWrite.
	if got := get(t, c, base+"/slow"); got != "slow done" {
		t.Fatalf("/slow = %q", got)
	}
	st, ok := srv.app.TLSStats()
	if !ok || st.Handshakes == 0 || st.TLS13 == 0 {
		t.Fatalf("stats = %+v", st)
	}
}

// TestTLSCipherSuiteAndGroupMatrix negotiates what browsers negotiate: each TLS 1.3
// suite with X25519, the X25519MLKEM768 hybrid and P-256, and the TLS 1.2 ECDHE suites
// with ECDSA and RSA certificates.
func TestTLSCipherSuiteAndGroupMatrix(t *testing.T) {
	p := testCerts(t)
	srv := startTLSServer(t, TLSConfig{Certificates: []tls.Certificate{p.server, p.serverRSA}}, basicRoutes)
	base := "https://localhost:" + strconv.Itoa(srv.port) + "/hello"
	for _, curve := range []tls.CurveID{tls.X25519, tls.X25519MLKEM768, tls.CurveP256} {
		cfg := p.clientConfig()
		cfg.CurvePreferences = []tls.CurveID{curve}
		if got := get(t, httpsClient(cfg), base); !strings.HasPrefix(got, "hi TLS1.3") {
			t.Fatalf("TLS 1.3 with %v: %q", curve, got)
		}
	}
	tls12 := []struct {
		suite uint16
		rsa   bool
	}{
		{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, false},
		{tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384, false},
		{tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256, false},
		{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, true},
		{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384, true},
		{tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256, true},
	}
	for _, tc := range tls12 {
		cfg := p.clientConfig()
		cfg.MaxVersion = tls.VersionTLS12
		cfg.CipherSuites = []uint16{tc.suite}
		got := get(t, httpsClient(cfg), base)
		if want := "hi TLS1.2 http/1.1 " + tls.CipherSuiteName(tc.suite); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	// Refused: TLS 1.1, CBC suites (Go's client and server defaults still enable
	// them; Breeze's default does not), and a client that only offers h2.
	old := p.clientConfig()
	old.MinVersion, old.MaxVersion = tls.VersionTLS11, tls.VersionTLS11
	if _, err := tls.Dial("tcp", srv.addr, old); err == nil {
		t.Fatal("TLS 1.1 accepted")
	}
	for _, suite := range []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA, tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA} {
		cbc := p.clientConfig()
		cbc.MaxVersion = tls.VersionTLS12
		cbc.CipherSuites = []uint16{suite}
		if c, err := tls.Dial("tcp", srv.addr, cbc); err == nil {
			c.Close()
			t.Fatalf("%s accepted by the default suite list", tls.CipherSuiteName(suite))
		}
	}
	h2 := p.clientConfig()
	h2.NextProtos = []string{"h2"}
	if c, err := tls.Dial("tcp", srv.addr, h2); err == nil {
		c.Close()
		t.Fatal("an h2-only client was accepted: Breeze does not speak h2")
	}
}

// TestTLSExplicitCipherSuitesAreHonoured: the AEAD-only default is a default; an
// application that must serve an old client lists the suite and gets it.
func TestTLSExplicitCipherSuitesAreHonoured(t *testing.T) {
	p := testCerts(t)
	cfg := TLSConfig{
		Certificates: []tls.Certificate{p.serverRSA},
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA},
	}
	srv := startTLSServer(t, cfg, basicRoutes)
	client := p.clientConfig()
	client.MaxVersion = tls.VersionTLS12
	client.CipherSuites = []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA}
	got := get(t, httpsClient(client), "https://localhost:"+strconv.Itoa(srv.port)+"/hello")
	if want := "hi TLS1.2 http/1.1 TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// A base tls.Config that sets its own list is honoured as well.
	base := &tls.Config{CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA}}
	st, err := newTLSSettings(TLSConfig{Certificates: []tls.Certificate{p.serverRSA}, Config: base}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.base.CipherSuites) != 1 || st.base.CipherSuites[0] != tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA {
		t.Fatalf("base config suites replaced: %v", st.base.CipherSuites)
	}
	st, err = newTLSSettings(TLSConfig{Certificates: []tls.Certificate{p.serverRSA}}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range st.base.CipherSuites {
		name := tls.CipherSuiteName(id)
		if strings.Contains(name, "CBC") || !strings.Contains(name, "ECDHE") {
			t.Fatalf("default list holds %s", name)
		}
	}
}

func TestTLSPipeliningAndBlockingOrder(t *testing.T) {
	srv := startTLSServer(t, defaultTLS(t), basicRoutes)
	conn, err := tls.Dial("tcp", srv.addr, testCerts(t).clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var req bytes.Buffer
	order := []string{"/hello", "/slow", "/hello", "/slow", "/hello"}
	for _, p := range order {
		fmt.Fprintf(&req, "GET %s HTTP/1.1\r\nHost: localhost\r\n\r\n", p)
	}
	if _, err := conn.Write(req.Bytes()); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	for i, p := range order {
		resp, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatalf("response %d: %v", i, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if p == "/slow" && string(b) != "slow done" || p == "/hello" && !strings.HasPrefix(string(b), "hi TLS") {
			t.Fatalf("response %d for %s = %q: pipelined responses out of order", i, p, b)
		}
	}
}

type wssEcho struct{}

func (wssEcho) OnConnect(*WSConn) {}
func (wssEcho) OnMessage(c *WSConn, op byte, payload []byte) {
	_ = c.Send(op, payload)
}
func (wssEcho) OnClose(*WSConn, uint16, string) {}

func TestTLSWebSocketWSS(t *testing.T) {
	srv := startTLSServer(t, defaultTLS(t), nil, func(app *Breeze) { app.WebSocket("/ws", wssEcho{}) })
	wc, err := DialWS("wss://localhost:"+strconv.Itoa(srv.port)+"/ws", WSClientConfig{TLSConfig: testCerts(t).clientConfig()})
	if err != nil {
		t.Fatal(err)
	}
	defer wc.Close(WsCloseNormalClosure, "")
	for i := 0; i < 50; i++ {
		msg := fmt.Sprintf("message %d %s", i, strings.Repeat("w", i*100))
		if err := wc.SendText(msg); err != nil {
			t.Fatal(err)
		}
		op, payload, err := wc.Recv()
		if err != nil || op != WsOpText || string(payload) != msg {
			t.Fatalf("message %d: op=%d err=%v len=%d", i, op, err, len(payload))
		}
	}
}

func TestTLSRawTCPHost(t *testing.T) {
	framer, _ := NewLengthPrefixFramer(binary.BigEndian, 4)
	port := wsTestPort(t)
	cfg := defaultTLS(t)
	srv, err := NewTCPServer(TCPConfig{Addresses: []string{"127.0.0.1:" + strconv.Itoa(port)}, EventLoops: 2, TLS: &cfg},
		framer, TCPProtocolFuncs{
			Open: func(c *TCPConn) error { return c.SendOnLoop(mustFrame("welcome")) },
			Frame: func(c *TCPConn, f []byte) error {
				return c.Send(mustFrame("echo:" + string(f)))
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Run() }()
	wsWaitForListener(t, port)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
		<-done
	})
	conn, err := tls.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port), testCerts(t).clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if got := readFrame(t, conn); got != "welcome" {
		t.Fatalf("greeting written in OnOpen (before the handshake) = %q", got)
	}
	for i := 0; i < 100; i++ {
		msg := strings.Repeat("t", i*50)
		if _, err := conn.Write(mustFrame(msg)); err != nil {
			t.Fatal(err)
		}
		if got := readFrame(t, conn); got != "echo:"+msg {
			t.Fatalf("frame %d: got %d bytes", i, len(got))
		}
	}
	if st, ok := srv.TLSStats(); !ok || st.Handshakes != 1 {
		t.Fatalf("tcp tls stats = %+v", st)
	}
}

func mustFrame(s string) []byte {
	b, _ := AppendLengthPrefix(nil, []byte(s), binary.BigEndian, 4)
	return b
}

func readFrame(t *testing.T, r io.Reader) string {
	t.Helper()
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, binary.BigEndian.Uint32(hdr[:]))
	if _, err := io.ReadFull(r, b); err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTLSMutualAuthRequiredAndOptional(t *testing.T) {
	p := testCerts(t)
	req := defaultTLS(t)
	req.ClientAuth, req.ClientCAs = TLSClientAuthRequired, p.pool
	srv := startTLSServer(t, req, basicRoutes)
	url := "https://localhost:" + strconv.Itoa(srv.port) + "/whoami"
	if _, err := httpsClient(p.clientConfig()).Get(url); err == nil {
		t.Fatal("required mTLS accepted a client without a certificate")
	}
	withCert := p.clientConfig()
	withCert.Certificates = []tls.Certificate{p.client}
	if got := get(t, httpsClient(withCert), url); got != "cert client-1" {
		t.Fatalf("whoami = %q", got)
	}
	// A certificate from another CA is refused.
	foreign, _, _ := newTestPKI().issue("intruder", true, "ecdsa")
	bad := p.clientConfig()
	bad.Certificates = []tls.Certificate{foreign}
	if _, err := httpsClient(bad).Get(url); err == nil {
		t.Fatal("a certificate from an unknown CA was accepted")
	}

	opt := defaultTLS(t)
	opt.ClientAuth, opt.ClientCAs = TLSClientAuthOptional, p.pool
	srv2 := startTLSServer(t, opt, basicRoutes)
	url2 := "https://localhost:" + strconv.Itoa(srv2.port) + "/whoami"
	if got := get(t, httpsClient(p.clientConfig()), url2); got != "anonymous" {
		t.Fatalf("optional mTLS without a certificate = %q", got)
	}
	if got := get(t, httpsClient(withCert), url2); got != "cert client-1" {
		t.Fatalf("optional mTLS with a certificate = %q", got)
	}
}

// TestTLSClientCARotationEndsResumption: removing a CA from ClientCAFile must also stop
// sessions that were authenticated under it from resuming. crypto/tls re-verifies a
// resumed session's chain against the ClientCAs of the configuration the handshake
// runs with (handshake_server_tls13.go:373-381, handshake_server.go:519-525); Breeze
// must hand it the reloaded pool, not the one the ticket was issued under.
func TestTLSClientCARotationEndsResumption(t *testing.T) {
	p := testCerts(t)
	other := newTestPKI()
	caFile := filepath.Join(t.TempDir(), "clients.pem")
	if err := os.WriteFile(caFile, p.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := defaultTLS(t)
	cfg.ClientAuth, cfg.ClientCAFile = TLSClientAuthRequired, caFile
	cfg.ReloadInterval = -1 // explicit reloads only
	srv := startTLSServer(t, cfg, basicRoutes)
	cache := tls.NewLRUClientSessionCache(8)
	dial := func() (resumed bool, err error) {
		cc := p.clientConfig()
		cc.Certificates = []tls.Certificate{p.client}
		cc.ClientSessionCache = cache
		c, err := tls.Dial("tcp", srv.addr, cc)
		if err != nil {
			return false, err
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		// A TLS 1.3 client learns that its certificate was refused, and receives its
		// tickets, only when it reads.
		fmt.Fprintf(c, "GET /whoami HTTP/1.1\r\nHost: localhost\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			return false, err
		}
		resp.Body.Close()
		return c.ConnectionState().DidResume, nil
	}
	if resumed, err := dial(); err != nil || resumed {
		t.Fatalf("first connection: resumed=%v err=%v", resumed, err)
	}
	if resumed, err := dial(); err != nil || !resumed {
		t.Fatalf("second connection: resumed=%v err=%v; want a resumption", resumed, err)
	}
	if err := os.WriteFile(caFile, other.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.app.ReloadTLSCertificates(); err != nil {
		t.Fatal(err)
	}
	if resumed, err := dial(); err == nil {
		t.Fatalf("after the client CA was rotated out, its client still got in (resumed=%v)", resumed)
	}
}

func servedSerial(t *testing.T, addr string) int64 {
	t.Helper()
	cfg := testCerts(t).clientConfig()
	c, err := tls.Dial("tcp", addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

func TestTLSCertificateHotReload(t *testing.T) {
	p := testCerts(t)
	dir := t.TempDir()
	certFile, keyFile, serial1 := p.writePair(t, dir)
	srv := startTLSServer(t, TLSConfig{CertFile: certFile, KeyFile: keyFile, ReloadInterval: 50 * time.Millisecond}, basicRoutes)
	if got := servedSerial(t, srv.addr); got != serial1 {
		t.Fatalf("serial %d, want %d", got, serial1)
	}
	// An open connection keeps working across the reload.
	keep, err := tls.Dial("tcp", srv.addr, p.clientConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer keep.Close()

	time.Sleep(20 * time.Millisecond) // a distinct modification time
	_, _, serial2 := p.writePair(t, dir)
	deadline := time.Now().Add(5 * time.Second)
	for servedSerial(t, srv.addr) != serial2 {
		if time.Now().After(deadline) {
			t.Fatal("the rewritten certificate was never served (polling reload)")
		}
		time.Sleep(20 * time.Millisecond)
	}
	fmt.Fprintf(keep, "GET /hello HTTP/1.1\r\nHost: localhost\r\n\r\n")
	if resp, err := http.ReadResponse(bufio.NewReader(keep), nil); err != nil || resp.StatusCode != 200 {
		t.Fatalf("connection opened before the reload: %v", err)
	}
	// A broken pair is refused and the current certificate stays in service.
	if err := os.WriteFile(certFile, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.app.ReloadTLSCertificates(); err == nil {
		t.Fatal("a broken certificate file was accepted")
	}
	if got := servedSerial(t, srv.addr); got != serial2 {
		t.Fatalf("after a failed reload the serial is %d, want %d", got, serial2)
	}
	st, _ := srv.app.TLSStats()
	if st.LastReloadError == "" || st.CertificateReloads < 2 {
		t.Fatalf("stats after reloads: %+v", st)
	}
	// Explicit reload with a good pair.
	_, _, serial3 := p.writePair(t, dir)
	if err := srv.app.ReloadTLSCertificates(); err != nil {
		t.Fatal(err)
	}
	if got := servedSerial(t, srv.addr); got != serial3 {
		t.Fatalf("explicit reload: serial %d, want %d", got, serial3)
	}
}

func TestTLSSessionResumptionAndTicketRotation(t *testing.T) {
	cfg := defaultTLS(t)
	cfg.SessionTicketKeep = 1
	srv := startTLSServer(t, cfg, basicRoutes)
	cache := tls.NewLRUClientSessionCache(8)
	dial := func() bool {
		cc := testCerts(t).clientConfig()
		cc.ClientSessionCache = cache
		c, err := tls.Dial("tcp", srv.addr, cc)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		// TLS 1.3 tickets arrive after the handshake: read a response so the client
		// processes them.
		fmt.Fprintf(c, "GET /hello HTTP/1.1\r\nHost: localhost\r\n\r\n")
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return c.ConnectionState().DidResume
	}
	if dial() {
		t.Fatal("first connection resumed")
	}
	if !dial() {
		t.Fatal("second connection did not resume with a ticket")
	}
	// Two rotations with Keep=1 retire the key the cached ticket was sealed with.
	st := srv.app.tlsSettings.Load()
	now := time.Now()
	_ = st.rotateTicketKeys(now, true)
	_ = st.rotateTicketKeys(now, true)
	if dial() {
		t.Fatal("a ticket sealed with a retired key still resumed")
	}
	if stats, _ := srv.app.TLSStats(); stats.Resumed != 1 {
		t.Fatalf("resumed = %d, want 1", stats.Resumed)
	}
}

func TestTLSPlainHTTPOnTLSPort(t *testing.T) {
	srv := startTLSServer(t, defaultTLS(t), basicRoutes)
	c, err := net.Dial("tcp", srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET /hello HTTP/1.1\r\nHost: localhost\r\n\r\n")
	b, _ := io.ReadAll(c)
	if !strings.HasPrefix(string(b), "HTTP/1.0 400 Bad Request") || !strings.Contains(string(b), "HTTPS server") {
		t.Fatalf("plain request on the TLS port got %q", b)
	}
}

func TestTLSClientHelloTimeout(t *testing.T) {
	cfg := defaultTLS(t)
	cfg.ClientHelloTimeout = 200 * time.Millisecond
	srv := startTLSServer(t, cfg, basicRoutes)
	c, err := net.Dial("tcp", srv.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = c.Write([]byte{0x16, 0x03}) // a trickle that never completes a ClientHello
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	_, err = c.Read(make([]byte, 1))
	if err == nil || time.Since(start) > 4*time.Second {
		t.Fatalf("slow ClientHello not dropped: err=%v after %v", err, time.Since(start))
	}
	if st, _ := srv.app.TLSStats(); st.HelloTimeouts != 1 {
		t.Fatalf("hello timeouts = %d", st.HelloTimeouts)
	}
}

func TestTLSHandshakeRateLimitPerIP(t *testing.T) {
	cfg := defaultTLS(t)
	cfg.HandshakeRatePerIP = TLSHandshakeRate{Rate: 0.01, Burst: 3}
	srv := startTLSServer(t, cfg, basicRoutes)
	ok, refused := 0, 0
	for i := 0; i < 6; i++ {
		c, err := tls.Dial("tcp", srv.addr, testCerts(t).clientConfig())
		if err != nil {
			refused++
			continue
		}
		ok++
		c.Close()
	}
	if ok != 3 || refused != 3 {
		t.Fatalf("admitted %d, refused %d; want 3 and 3", ok, refused)
	}
	if st, _ := srv.app.TLSStats(); st.RefusedRate != 3 {
		t.Fatalf("refused by rate = %d", st.RefusedRate)
	}
}

func TestTLSMaxConcurrentHandshakes(t *testing.T) {
	cfg := defaultTLS(t)
	cfg.MaxConcurrentHandshakes = 2
	cfg.HandshakeTimeout = 3 * time.Second
	srv := startTLSServer(t, cfg, basicRoutes)
	hello := captureClientHello(t)
	var stalled []net.Conn
	for i := 0; i < 2; i++ {
		c, err := net.Dial("tcp", srv.addr)
		if err != nil {
			t.Fatal(err)
		}
		stalled = append(stalled, c)
		_, _ = c.Write(hello) // starts a handshake that is never finished
	}
	defer func() {
		for _, c := range stalled {
			c.Close()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if st, _ := srv.app.TLSStats(); st.HandshakesInProgress == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stalled handshakes never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := tls.Dial("tcp", srv.addr, testCerts(t).clientConfig()); err == nil {
		t.Fatal("a third handshake was admitted past MaxConcurrentHandshakes")
	}
	for _, c := range stalled {
		c.Close()
	}
	for {
		if st, _ := srv.app.TLSStats(); st.HandshakesInProgress == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("abandoned handshakes were not released")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if c, err := tls.Dial("tcp", srv.addr, testCerts(t).clientConfig()); err != nil {
		t.Fatalf("after the stalled handshakes ended: %v", err)
	} else {
		c.Close()
	}
}

// TestTLSOpenSSLClient talks to the server with openssl s_client, when it is installed.
func TestTLSOpenSSLClient(t *testing.T) {
	bin, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl not installed")
	}
	p := testCerts(t)
	srv := startTLSServer(t, TLSConfig{Certificates: []tls.Certificate{p.server, p.serverRSA}}, basicRoutes)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, p.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		base := []string{"s_client", "-connect", srv.addr, "-servername", "localhost", "-CAfile", caFile,
			"-alpn", "http/1.1", "-ign_eof"}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append(base, args...)...)
		cmd.Stdin = strings.NewReader("GET /hello HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"tls1.3", []string{"-tls1_3"}, []string{"TLSv1.3", "Verify return code: 0 (ok)", "HTTP/1.1 200 OK", "ALPN protocol: http/1.1"}},
		{"tls1.3 chacha20", []string{"-tls1_3", "-ciphersuites", "TLS_CHACHA20_POLY1305_SHA256"}, []string{"TLS_CHACHA20_POLY1305_SHA256", "HTTP/1.1 200 OK"}},
		{"tls1.3 aes256", []string{"-tls1_3", "-ciphersuites", "TLS_AES_256_GCM_SHA384"}, []string{"TLS_AES_256_GCM_SHA384", "HTTP/1.1 200 OK"}},
		{"tls1.2 ecdsa gcm", []string{"-tls1_2", "-cipher", "ECDHE-ECDSA-AES128-GCM-SHA256"}, []string{"ECDHE-ECDSA-AES128-GCM-SHA256", "HTTP/1.1 200 OK"}},
		{"tls1.2 rsa chacha", []string{"-tls1_2", "-cipher", "ECDHE-RSA-CHACHA20-POLY1305"}, []string{"ECDHE-RSA-CHACHA20-POLY1305", "HTTP/1.1 200 OK"}},
	} {
		out, _ := run(tc.args...)
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Errorf("%s: output lacks %q:\n%s", tc.name, w, tail(out, 1500))
			}
		}
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"tls1.1 refused", []string{"-tls1_1"}},
		{"static RSA key exchange refused", []string{"-tls1_2", "-cipher", "AES128-GCM-SHA256"}},
		{"CBC refused", []string{"-tls1_2", "-cipher", "ECDHE-RSA-AES128-SHA"}},
	} {
		out, _ := run(tc.args...)
		if strings.Contains(out, "HTTP/1.1 200 OK") {
			t.Errorf("%s: the server answered:\n%s", tc.name, tail(out, 800))
		}
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
