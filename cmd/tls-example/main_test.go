package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

// freeAddr asks the kernel for a free loopback port and gives it back. Another
// process could take it before the server does; that is the usual cost of not
// being able to ask Breeze for port 0.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// start runs the example until the test ends and waits until it accepts
// connections. Ending the test cancels run's context, which is the same path as
// SIGTERM, and requires run to return nil.
func start(t *testing.T, opts options) string {
	t.Helper()
	if opts.addr == "" {
		opts.addr = freeAddr(t)
	}
	if opts.clientAuth == "" {
		opts.clientAuth = "none"
	}
	if opts.minTLS == "" {
		opts.minTLS = "1.2"
	}
	if opts.shutdownTimeout == 0 {
		opts.shutdownTimeout = 5 * time.Second
	}

	ctx, cancel := context.WithCancel(context.Background())
	var runErr error
	finished := make(chan struct{})
	go func() {
		runErr = run(ctx, opts)
		close(finished)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-finished:
			if runErr != nil {
				t.Errorf("run returned %v after its context was cancelled", runErr)
			}
		case <-time.After(15 * time.Second):
			t.Error("run did not return after its context was cancelled")
		}
	})

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-finished:
			t.Fatalf("run returned before the server listened: %v", runErr)
		default:
		}
		if c, err := net.DialTimeout("tcp", opts.addr, 100*time.Millisecond); err == nil {
			_ = c.Close()
			return opts.addr
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the server did not start listening on %s", opts.addr)
	return ""
}

func poolFrom(t *testing.T, files ...string) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	for _, f := range files {
		pem, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			t.Fatalf("%s holds no certificate", f)
		}
	}
	return pool
}

// clientTLS is a TLS client configuration that trusts exactly the given files and
// speaks the one ALPN protocol Breeze offers.
func clientTLS(t *testing.T, trust ...string) *tls.Config {
	t.Helper()
	return &tls.Config{RootCAs: poolFrom(t, trust...), NextProtos: []string{"http/1.1"}}
}

func httpClient(t *testing.T, cfg *tls.Config) *http.Client {
	t.Helper()
	// No keep-alive: every request is a new handshake, and nothing is left open to
	// delay Stop.
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func getJSON(t *testing.T, c *http.Client, url string, v any) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: status %d, body %q", url, resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("GET %s: %v; body %q", url, err, body)
	}
}

func TestDemoCertificates(t *testing.T) {
	dir := t.TempDir()
	f, err := writeDemoCertificates(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, pair := range [][2]string{{f.cert, f.key}, {f.clientCert, f.clientKey}} {
		if _, err := tls.LoadX509KeyPair(pair[0], pair[1]); err != nil {
			t.Errorf("%s and %s do not form a pair: %v", pair[0], pair[1], err)
		}
	}

	leaf := func(path string) *x509.Certificate {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode(data)
		if block == nil {
			t.Fatalf("%s holds no PEM block", path)
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return c
	}

	now := time.Now()
	server := leaf(f.cert)
	for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
		if err := server.VerifyHostname(host); err != nil {
			t.Errorf("server certificate does not cover %s: %v", host, err)
		}
	}
	if server.NotBefore.After(now) || !server.NotAfter.After(now.Add(14*24*time.Hour)) {
		t.Errorf("validity %v–%v: want already valid and more than the 14 days Breeze's probe warns at",
			server.NotBefore, server.NotAfter)
	}
	if server.IsCA {
		t.Error("the server certificate must not be a CA")
	}
	if !hasUsage(server, x509.ExtKeyUsageServerAuth) || hasUsage(server, x509.ExtKeyUsageClientAuth) {
		t.Errorf("server certificate usages %v", server.ExtKeyUsage)
	}
	if client := leaf(f.clientCert); !hasUsage(client, x509.ExtKeyUsageClientAuth) || hasUsage(client, x509.ExtKeyUsageServerAuth) {
		t.Errorf("client certificate usages %v", client.ExtKeyUsage)
	}

	if runtime.GOOS != "windows" { // Windows does not honour Unix permission bits
		for _, key := range []string{f.key, f.clientKey} {
			if fi, err := os.Stat(key); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v, err %v; want 0600", key, fi.Mode().Perm(), err)
			}
		}
	}

	// A second call replaces the files with a fresh pair and leaves nothing behind.
	before, _ := os.ReadFile(f.cert)
	if _, err := writeDemoCertificates(dir); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(f.cert); string(after) == string(before) {
		t.Error("regenerating kept the old certificate")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 4 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("directory holds %v, want exactly the four PEM files", names)
	}
}

func hasUsage(c *x509.Certificate, u x509.ExtKeyUsage) bool {
	for _, have := range c.ExtKeyUsage {
		if have == u {
			return true
		}
	}
	return false
}

func TestHTTPSReportsTheNegotiatedConnection(t *testing.T) {
	dir := t.TempDir()
	addr := start(t, options{genDir: dir})
	cert := filepath.Join(dir, "cert.pem")

	var tls13 connectionInfo
	getJSON(t, httpClient(t, clientTLS(t, cert)), "https://"+addr+"/tls", &tls13)
	if tls13.Version != "TLS 1.3" || tls13.ALPN != "http/1.1" || tls13.CipherSuite == "" || tls13.ClientCertSubject != "" {
		t.Errorf("TLS 1.3 client: %+v", tls13)
	}

	cfg12 := clientTLS(t, cert)
	cfg12.MaxVersion = tls.VersionTLS12
	var tls12 connectionInfo
	getJSON(t, httpClient(t, cfg12), "https://"+addr+"/tls", &tls12)
	if tls12.Version != "TLS 1.2" || !strings.HasPrefix(tls12.CipherSuite, "TLS_ECDHE_") {
		t.Errorf("TLS 1.2 client: %+v", tls12)
	}

	// SNI is what the client asked for by name.
	named := clientTLS(t, cert)
	var viaName connectionInfo
	getJSON(t, httpClient(t, named), "https://localhost:"+portOf(t, addr)+"/tls", &viaName)
	if viaName.ServerName != "localhost" {
		t.Errorf("server name %q, want localhost", viaName.ServerName)
	}

	var stats statsInfo
	getJSON(t, httpClient(t, clientTLS(t, cert)), "https://"+addr+"/stats", &stats)
	if stats.Handshakes < 4 || stats.TLS13 < 3 || stats.TLS12 < 1 || stats.CertificateReloads < 1 ||
		stats.LastReloadError != "" || stats.CertificateNotAfter == "" {
		t.Errorf("stats after four handshakes: %+v", stats)
	}
}

func portOf(t *testing.T, addr string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestMinTLSVersionIsEnforced(t *testing.T) {
	dir := t.TempDir()
	addr := start(t, options{genDir: dir, minTLS: "1.3"})

	old := clientTLS(t, filepath.Join(dir, "cert.pem"))
	old.MaxVersion = tls.VersionTLS12
	if resp, err := httpClient(t, old).Get("https://" + addr + "/healthz"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("a TLS 1.2-only client was served by a -min-tls 1.3 server")
	}
}

func TestAnUntrustedServerCertificateIsRefusedByTheClient(t *testing.T) {
	addr := start(t, options{genDir: t.TempDir()})

	// The example's certificate is not in this client's roots.
	cfg := &tls.Config{RootCAs: x509.NewCertPool(), NextProtos: []string{"http/1.1"}}
	_, err := httpClient(t, cfg).Get("https://" + addr + "/healthz")
	var verify *tls.CertificateVerificationError
	if !errors.As(err, &verify) {
		t.Fatalf("want a certificate verification error, got %v", err)
	}
}

func TestPlainHTTPOnTheTLSPortGetsA400(t *testing.T) {
	addr := start(t, options{genDir: t.TempDir()})

	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	reply, _ := io.ReadAll(c) // the server closes after answering
	if !strings.HasPrefix(string(reply), "HTTP/1.") || !strings.Contains(string(reply), " 400 ") {
		t.Fatalf("reply to plaintext HTTP on the TLS port: %q", reply)
	}
}

func TestWebSocketOverTLS(t *testing.T) {
	dir := t.TempDir()
	addr := start(t, options{genDir: dir})

	conn, err := breeze.DialWS("wss://"+addr+"/ws", breeze.WSClientConfig{
		HandshakeTimeout: 5 * time.Second,
		TLSConfig:        clientTLS(t, filepath.Join(dir, "cert.pem")),
	})
	if err != nil {
		t.Fatalf("DialWS over TLS: %v", err)
	}
	defer conn.Close(breeze.WsCloseNormalClosure, "")

	if _, greeting, err := conn.Recv(); err != nil || string(greeting) != "echo over TLS ready" {
		t.Fatalf("greeting %q, err %v", greeting, err)
	}
	if err := conn.SendText("over wss"); err != nil {
		t.Fatal(err)
	}
	if _, echo, err := conn.Recv(); err != nil || string(echo) != "over wss" {
		t.Fatalf("echo %q, err %v", echo, err)
	}
}

func TestMutualTLS(t *testing.T) {
	dir := t.TempDir()
	trusted, err := writeDemoCertificates(dir)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := writeDemoCertificates(t.TempDir()) // a client the server was never told about
	if err != nil {
		t.Fatal(err)
	}

	pair := func(f demoFiles) *tls.Certificate {
		c, err := tls.LoadX509KeyPair(f.clientCert, f.clientKey)
		if err != nil {
			t.Fatal(err)
		}
		return &c
	}

	for _, mode := range []string{"required", "optional"} {
		t.Run(mode, func(t *testing.T) {
			addr := start(t, options{
				certFile: trusted.cert, keyFile: trusted.key,
				clientAuth: mode, clientCA: trusted.clientCert,
			})
			ask := func(client *tls.Certificate) (connectionInfo, error) {
				cfg := clientTLS(t, trusted.cert)
				if client != nil {
					cfg.Certificates = []tls.Certificate{*client}
				}
				resp, err := httpClient(t, cfg).Get("https://" + addr + "/tls")
				if err != nil {
					return connectionInfo{}, err
				}
				defer func() { _ = resp.Body.Close() }()
				var info connectionInfo
				return info, json.NewDecoder(resp.Body).Decode(&info)
			}

			info, err := ask(pair(trusted))
			if err != nil || info.ClientCertSubject != "CN=breeze tls-example client" {
				t.Errorf("the trusted client certificate: %+v, err %v", info, err)
			}

			if _, err := ask(pair(foreign)); err == nil {
				t.Error("a client certificate from an unknown issuer was accepted")
			}

			info, err = ask(nil)
			switch mode {
			case "required":
				if err == nil {
					t.Errorf("a client with no certificate was served: %+v", info)
				}
			case "optional":
				if err != nil || info.ClientCertSubject != "" {
					t.Errorf("optional mode, no certificate: %+v, err %v", info, err)
				}
			}
		})
	}
}

// servedCertificate is the certificate the server presents right now, as a client
// that trusts the given files sees it.
func servedCertificate(t *testing.T, addr string, trust ...string) (*x509.Certificate, error) {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, clientTLS(t, trust...))
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return conn.ConnectionState().PeerCertificates[0], nil
}

func TestCertificateHotReload(t *testing.T) {
	dir := t.TempDir()
	f, err := writeDemoCertificates(dir)
	if err != nil {
		t.Fatal(err)
	}
	addr := start(t, options{certFile: f.cert, keyFile: f.key, reloadInterval: time.Second})

	first, err := servedCertificate(t, addr, f.cert)
	if err != nil {
		t.Fatal(err)
	}

	// waitFor polls until the condition holds. Reload runs from the server's one-second
	// tick, so a change is seen within the interval plus one tick.
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	stats := func(trust string) statsInfo {
		var s statsInfo
		getJSON(t, httpClient(t, clientTLS(t, trust)), "https://"+addr+"/stats", &s)
		return s
	}

	// Breeze notices a change by file size and modification time. A file system with
	// a coarse clock could give a replacement the same stamp as the file it replaces
	// when both are written within one tick, so each write below is followed by a
	// modification time that is certainly new.
	generation := 0
	stamp := func(paths ...string) {
		t.Helper()
		generation++
		mtime := time.Now().Add(time.Duration(generation) * time.Hour)
		for _, p := range paths {
			if err := os.Chtimes(p, mtime, mtime); err != nil {
				t.Fatal(err)
			}
		}
	}

	// 1. A replaced pair is picked up without a restart.
	if _, err := writeDemoCertificates(dir); err != nil {
		t.Fatal(err)
	}
	stamp(f.cert, f.key)
	waitFor("the replaced certificate to be served", func() bool {
		c, err := servedCertificate(t, addr, f.cert)
		return err == nil && !c.Equal(first)
	})
	second, _ := servedCertificate(t, addr, f.cert)

	// 2. A file that does not parse is refused, the certificate in service stays, and
	// the refusal is reported.
	if err := os.WriteFile(f.cert, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	stamp(f.cert)
	good := filepath.Join(t.TempDir(), "serving.pem")
	if err := os.WriteFile(good, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: second.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor("the refusal to be reported", func() bool {
		return strings.Contains(stats(good).LastReloadError, "reload refused")
	})
	if c, err := servedCertificate(t, addr, good); err != nil || !c.Equal(second) {
		t.Errorf("after a refused reload the served certificate changed: %v", err)
	}

	// 3. Restoring a good pair clears the error and is served again.
	if _, err := writeDemoCertificates(dir); err != nil {
		t.Fatal(err)
	}
	stamp(f.cert, f.key)
	waitFor("the restored certificate to be served", func() bool {
		c, err := servedCertificate(t, addr, f.cert)
		return err == nil && !c.Equal(second)
	})
	if s := stats(f.cert); s.LastReloadError != "" || s.CertificateReloads < 3 {
		t.Errorf("after recovery: %+v", s)
	}
}

func TestAnExpiredCertificateIsRefusedAtStartup(t *testing.T) {
	dir := t.TempDir()
	// Made as if sixty days ago, so it expired thirty days ago.
	certPEM, keyPEM, err := selfSigned(&x509.Certificate{
		Subject:     pkix.Name{CommonName: "expired"},
		DNSNames:    []string{"localhost"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsage:    x509.KeyUsageDigitalSignature,
	}, time.Now().Add(-60*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cert, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	err = run(context.Background(), options{
		addr: freeAddr(t), certFile: cert, keyFile: key,
		clientAuth: "none", minTLS: "1.2", shutdownTimeout: time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "expired on") {
		t.Fatalf("an expired certificate must fail at startup and say it expired, got %v", err)
	}
}

func TestOptionsAreChecked(t *testing.T) {
	ok := options{addr: "127.0.0.1:8443", clientAuth: "none", minTLS: "1.2"}
	with := func(mut func(*options)) options {
		o := ok
		mut(&o)
		return o
	}
	for name, tc := range map[string]struct {
		opts options
		want string // substring of the error; empty means valid
	}{
		"defaults are valid":     {ok, ""},
		"cert without key":       {with(func(o *options) { o.certFile = "c.pem" }), "go together"},
		"key without cert":       {with(func(o *options) { o.keyFile = "k.pem" }), "go together"},
		"gen-only needs a dir":   {with(func(o *options) { o.genOnly = true }), "-gen-dir"},
		"gen-only with cert":     {with(func(o *options) { o.genOnly, o.genDir, o.certFile, o.keyFile = true, "d", "c", "k" }), "cannot be combined"},
		"gen-dir with cert":      {with(func(o *options) { o.genDir, o.certFile, o.keyFile = "d", "c", "k" }), "-gen-dir applies only"},
		"required needs a CA":    {with(func(o *options) { o.clientAuth = "required" }), "-client-ca"},
		"optional needs a CA":    {with(func(o *options) { o.clientAuth = "optional" }), "-client-ca"},
		"CA without client auth": {with(func(o *options) { o.clientCA = "ca.pem" }), "no effect"},
		"unknown client auth":    {with(func(o *options) { o.clientAuth = "maybe" }), "-client-auth"},
		"unknown min version":    {with(func(o *options) { o.minTLS = "1.0" }), "-min-tls"},
		"address without port":   {with(func(o *options) { o.addr = "127.0.0.1" }), "-addr"},
		"port out of range":      {with(func(o *options) { o.addr = "127.0.0.1:70000" }), "port"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tc.opts.parse()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("error %v, want one containing %q", err, tc.want)
			}
		})
	}
}
