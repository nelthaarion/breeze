package breeze

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nelthaarion/gnetplus/v2"
)

// TestTLSTemporaryErrorContract pins the crypto/tls behaviour the data phase relies
// on (docs/adr/0001-native-tls.md, fact 1): a temporary net.Error from the transport
// in the middle of a record is not sticky, and the bytes read before it are kept.
func TestTLSTemporaryErrorContract(t *testing.T) {
	p := testCerts(t)
	cli, srv := net.Pipe()
	defer cli.Close()
	tr := &contractTransport{Conn: srv}
	server := tls.Server(tr, &tls.Config{Certificates: []tls.Certificate{p.server}})
	client := tls.Client(cli, p.clientConfig())
	errc := make(chan error, 1)
	go func() { errc <- client.Handshake() }()
	if err := server.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	// Capture one client record off the pipe.
	go func() { _, _ = client.Write([]byte("hello, record")) }()
	rec := make([]byte, 4096)
	n, err := srv.Read(rec)
	if err != nil {
		t.Fatal(err)
	}
	rec = rec[:n]
	tr.nonBlocking = true
	buf := make([]byte, 64)
	for i := 0; i < len(rec)-1; i++ { // feed all but the last byte, one at a time
		tr.pending = append(tr.pending, rec[i])
		if n, err := server.Read(buf); n != 0 || !isTemporary(err) {
			t.Fatalf("after %d bytes: n=%d err=%v, want a temporary error", i+1, n, err)
		}
	}
	tr.pending = append(tr.pending, rec[len(rec)-1])
	n, err = server.Read(buf)
	if err != nil || string(buf[:n]) != "hello, record" {
		t.Fatalf("after the last byte: %q, %v", buf[:n], err)
	}
}

type contractTransport struct {
	net.Conn
	nonBlocking bool
	pending     []byte
}

func (c *contractTransport) Read(p []byte) (int, error) {
	if !c.nonBlocking {
		return c.Conn.Read(p)
	}
	if len(c.pending) == 0 {
		return 0, errTLSWouldBlock
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func isTemporary(err error) bool {
	var ne net.Error
	//lint:ignore SA1019 the contract under test is crypto/tls's own use of Temporary.
	return errors.As(err, &ne) && ne.Temporary()
}

// roundTrip runs a handshake and an echo through the in-memory server.
func roundTrip(t *testing.T, h *tlsHandler, split func([]byte) []int, msgs ...string) {
	t.Helper()
	m := newMemServer(t, h, split)
	defer m.close()
	client := tls.Client(m.client, testCerts(t).clientConfig())
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	if err := client.Handshake(); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	for _, msg := range msgs {
		if _, err := client.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(client, got); err != nil {
			t.Fatalf("echo of %d bytes: %v", len(msg), err)
		}
		if string(got) != msg {
			t.Fatalf("echo mismatch for a %d-byte message", len(msg))
		}
	}
}

func TestTLSHandshakeAndEchoOverMemLoop(t *testing.T) {
	inner := &echoHandler{}
	h := newTestTLSHandler(t, inner, nil)
	big := strings.Repeat("0123456789abcdef", 8<<10) // 128 KiB: many records, buffer growth
	roundTrip(t, h, nil, "hello", big, "after")
	if h.stats.handshakes.Load() != 1 || h.stats.tls13.Load() != 1 {
		t.Fatalf("stats: %+v", h.snapshot())
	}
}

// TestTLSEveryByteBoundary delivers every client byte as its own read: record headers,
// handshake messages and application records all split at every possible point.
func TestTLSEveryByteBoundary(t *testing.T) {
	oneByte := func(b []byte) []int {
		s := make([]int, len(b))
		for i := range s {
			s[i] = 1
		}
		return s
	}
	for _, ver := range []uint16{tls.VersionTLS13, tls.VersionTLS12} {
		t.Run(tlsVersionName(ver), func(t *testing.T) {
			h := newTestTLSHandler(t, &echoHandler{}, func(c *TLSConfig) { c.MaxVersion = ver })
			roundTrip(t, h, oneByte, "a", "split at every byte", strings.Repeat("x", 20000))
		})
	}
	rng := rand.New(rand.NewPCG(1, 2))
	randomSplit := func(b []byte) []int {
		var s []int
		for left := len(b); left > 0; {
			n := 1 + rng.IntN(64)
			if n > left {
				n = left
			}
			s = append(s, n)
			left -= n
		}
		return s
	}
	h := newTestTLSHandler(t, &echoHandler{}, nil)
	for i := 0; i < 20; i++ {
		roundTrip(t, h, randomSplit, "random split", strings.Repeat("y", 3000))
	}
}

// asyncInner answers every read with n numbered messages: some written directly, some
// with AsyncWrite from other goroutines, and checks that callbacks run on the loop.
type asyncInner struct {
	echoHandler
	n         int
	callbacks sync.WaitGroup
}

func (a *asyncInner) OnTraffic(c gnetplus.Conn) gnetplus.Action {
	b, _ := c.Next(-1)
	if len(b) == 0 {
		return gnetplus.None
	}
	// The order on the wire must be: direct writes of this callback, then the async
	// writes in the order they were queued.
	_, _ = c.Write([]byte("[direct]"))
	for i := 0; i < a.n; i++ {
		a.callbacks.Add(1)
		msg := []byte(fmt.Sprintf("[async-%03d]", i))
		if err := c.AsyncWrite(msg, func(gnetplus.Conn, error) error { a.callbacks.Done(); return nil }); err != nil {
			a.callbacks.Done()
		}
	}
	return gnetplus.None
}

func TestTLSAsyncWriteOrdering(t *testing.T) {
	inner := &asyncInner{n: 50}
	h := newTestTLSHandler(t, inner, nil)
	m := newMemServer(t, h, nil)
	defer m.close()
	client := tls.Client(m.client, testCerts(t).clientConfig())
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := client.Write([]byte("go")); err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	want.WriteString("[direct]")
	for i := 0; i < inner.n; i++ {
		fmt.Fprintf(&want, "[async-%03d]", i)
	}
	got := make([]byte, want.Len())
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != want.String() {
		t.Fatalf("order on the wire:\n got %s\nwant %s", got, want.String())
	}
	inner.callbacks.Wait()
}

// TestTLSAsyncWriteFromGoroutines queues writes from many goroutines at once; every
// byte must arrive, each message whole (records are never interleaved mid-message).
func TestTLSAsyncWriteFromGoroutines(t *testing.T) {
	var conn gnetplus.Conn
	ready := make(chan struct{})
	inner := &funcHandler{traffic: func(c gnetplus.Conn) gnetplus.Action {
		if b, _ := c.Next(-1); len(b) > 0 && conn == nil {
			conn = c
			close(ready)
		}
		return gnetplus.None
	}}
	h := newTestTLSHandler(t, inner, nil)
	m := newMemServer(t, h, nil)
	defer m.close()
	client := tls.Client(m.client, testCerts(t).clientConfig())
	_ = client.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := client.Write([]byte("start")); err != nil {
		t.Fatal(err)
	}
	<-ready
	const goroutines, per = 8, 200
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				_ = conn.AsyncWrite([]byte(fmt.Sprintf("<%d:%04d>", g, i)), nil)
			}
		}(g)
	}
	seen := make(map[string]bool)
	r := make([]byte, 0, 64)
	one := make([]byte, 1)
	for len(seen) < goroutines*per {
		if _, err := io.ReadFull(client, one); err != nil {
			t.Fatalf("after %d messages: %v", len(seen), err)
		}
		r = append(r, one[0])
		if one[0] == '>' {
			if seen[string(r)] {
				t.Fatalf("duplicate message %s", r)
			}
			seen[string(r)] = true
			r = r[:0]
		}
	}
	wg.Wait()
}

type funcHandler struct {
	gnetplus.BuiltinEventEngine
	open    func(gnetplus.Conn) ([]byte, gnetplus.Action)
	traffic func(gnetplus.Conn) gnetplus.Action
	closed  func(gnetplus.Conn, error)
}

func (f *funcHandler) OnOpen(c gnetplus.Conn) ([]byte, gnetplus.Action) {
	if f.open != nil {
		return f.open(c)
	}
	return nil, gnetplus.None
}
func (f *funcHandler) OnTraffic(c gnetplus.Conn) gnetplus.Action {
	if f.traffic != nil {
		return f.traffic(c)
	}
	return gnetplus.None
}
func (f *funcHandler) OnClose(c gnetplus.Conn, err error) gnetplus.Action {
	if f.closed != nil {
		f.closed(c, err)
	}
	return gnetplus.None
}

func TestTLSHandshakeTimeoutReleasesEverything(t *testing.T) {
	before := runtime.NumGoroutine()
	inner := &echoHandler{}
	h := newTestTLSHandler(t, inner, func(c *TLSConfig) { c.HandshakeTimeout = 200 * time.Millisecond })
	ms := newMemServer(t, h, nil)
	// A real ClientHello, then silence: the server's flight is read and never answered.
	if _, err := ms.client.Write(captureClientHello(t)); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, ms.client) }()
	deadline := time.Now().Add(5 * time.Second)
	for h.stats.failures.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.stats.failures.Load() != 1 {
		t.Fatal("a stalled handshake did not time out")
	}
	for h.stats.inflight.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := h.stats.inflight.Load(); n != 0 {
		t.Fatalf("%d handshakes still counted in progress", n)
	}
	// The connection was closed by the server and the inner handler told so.
	for time.Now().Before(deadline) {
		inner.mu.Lock()
		closed := inner.closed
		inner.mu.Unlock()
		if closed == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	ms.close()
	for time.Now().Before(deadline) && runtime.NumGoroutine() > before+1 {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+1 {
		t.Fatalf("goroutines: %d before, %d after", before, n)
	}
}

// captureClientHello returns the first flight of a real Go TLS client.
func captureClientHello(t testing.TB) []byte {
	t.Helper()
	cli, srv := net.Pipe()
	go func() {
		c := tls.Client(cli, testCerts(t).clientConfig())
		_ = c.Handshake()
	}()
	buf := make([]byte, 64<<10)
	_ = srv.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := srv.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	_ = srv.Close()
	_ = cli.Close()
	return append([]byte(nil), buf[:n]...)
}

func TestTLSCloseNotifyBothWays(t *testing.T) {
	// Server-initiated: the inner handler closes after answering.
	inner := &funcHandler{traffic: func(c gnetplus.Conn) gnetplus.Action {
		b, _ := c.Next(-1)
		if len(b) == 0 {
			return gnetplus.None
		}
		_, _ = c.Write([]byte("bye"))
		return gnetplus.Close
	}}
	h := newTestTLSHandler(t, inner, nil)
	m := newMemServer(t, h, nil)
	client := tls.Client(m.client, testCerts(t).clientConfig())
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = client.Write([]byte("x"))
	got, err := io.ReadAll(client)
	if string(got) != "bye" || err != nil {
		t.Fatalf("read %q, %v: want the reply then a clean EOF (close_notify)", got, err)
	}
	m.close()
	if h.stats.closeNotifySent.Load() != 1 {
		t.Fatalf("close_notify sent %d times", h.stats.closeNotifySent.Load())
	}

	// Client-initiated: the server answers close_notify with its own and closes.
	h2 := newTestTLSHandler(t, &echoHandler{}, nil)
	m2 := newMemServer(t, h2, nil)
	defer m2.close()
	c2 := tls.Client(m2.client, testCerts(t).clientConfig())
	_ = c2.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c2.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c2, make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	if err := c2.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if rest, err := io.ReadAll(c2); err != nil || len(rest) != 0 {
		t.Fatalf("after our close_notify: %q, %v (want the server's close_notify)", rest, err)
	}
	if h2.stats.closeNotifyRecv.Load() != 1 || h2.stats.closeNotifySent.Load() != 1 {
		t.Fatalf("recv=%d sent=%d", h2.stats.closeNotifyRecv.Load(), h2.stats.closeNotifySent.Load())
	}
}

func TestTLSCorruptRecordClosesConnection(t *testing.T) {
	inner := &echoHandler{}
	h := newTestTLSHandler(t, inner, nil)
	// After the handshake, flip one byte of every client record before delivery.
	var handshook sync.WaitGroup
	handshook.Add(1)
	done := false
	m := newMemServer(t, h, func(b []byte) []int { return []int{len(b)} })
	client := tls.Client(m.client, testCerts(t).clientConfig())
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	_ = done
	handshook.Done()
	// Write a valid application record, then a forged one straight onto the pipe.
	if _, err := client.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	forged := []byte{0x17, 0x03, 0x03, 0x00, 0x20}
	forged = append(forged, bytes.Repeat([]byte{0xAA}, 0x20)...)
	_, _ = m.client.Write(forged)
	_, err := io.ReadAll(client)
	if err == nil {
		t.Fatal("connection survived a forged record")
	}
	m.close()
	inner.mu.Lock()
	defer inner.mu.Unlock()
	if inner.closed != 1 || string(inner.got) != "ok" {
		t.Fatalf("inner saw %q and %d closes", inner.got, inner.closed)
	}
}

func TestScanClientHello(t *testing.T) {
	hello := captureClientHello(t)
	if ok, err := scanClientHello(hello, 32<<10); !ok || err != nil {
		t.Fatalf("real ClientHello: %v %v", ok, err)
	}
	for i := 0; i < len(hello); i++ {
		if ok, err := scanClientHello(hello[:i], 32<<10); ok || err != nil {
			t.Fatalf("prefix of %d bytes: complete=%v err=%v", i, ok, err)
		}
	}
	// Split into two records at every point of the handshake message.
	body := hello[5:]
	for cut := 1; cut < len(body); cut += 37 {
		two := append(recordOf(body[:cut]), recordOf(body[cut:])...)
		if ok, err := scanClientHello(two, 32<<10); !ok || err != nil {
			t.Fatalf("two records cut at %d: %v %v", cut, ok, err)
		}
	}
	cases := map[string]struct {
		b   []byte
		err error
	}{
		"plain GET":         {[]byte("GET / HTTP/1.1\r\n"), errHelloPlainHTTP},
		"plain POST":        {[]byte("POS"), errHelloPlainHTTP},
		"SSLv2":             {[]byte{0x80, 0x2e, 0x01, 0x03, 0x01}, errHelloNotTLS},
		"alert first":       {[]byte{0x15, 0x03, 0x01, 0x00, 0x02, 0x02, 0x28}, errHelloNotTLS},
		"bad version":       {[]byte{0x16, 0x02, 0x00, 0x00, 0x05, 1, 0, 0, 1, 0}, errHelloNotTLS},
		"zero length":       {[]byte{0x16, 0x03, 0x01, 0x00, 0x00}, errHelloBadRecord},
		"oversized record":  {[]byte{0x16, 0x03, 0x01, 0x40, 0x01}, errHelloBadRecord},
		"not a ClientHello": {[]byte{0x16, 0x03, 0x01, 0x00, 0x04, 0x02, 0x00, 0x00, 0x00}, errHelloBadRecord},
		"huge ClientHello":  {[]byte{0x16, 0x03, 0x01, 0x00, 0x04, 0x01, 0x10, 0x00, 0x00}, errHelloTooLarge},
	}
	for name, tc := range cases {
		if _, err := scanClientHello(tc.b, 32<<10); !errors.Is(err, tc.err) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.err)
		}
	}
}

func recordOf(frag []byte) []byte {
	r := []byte{0x16, 0x03, 0x01, byte(len(frag) >> 8), byte(len(frag))}
	return append(r, frag...)
}
