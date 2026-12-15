package breeze

// websocket_rawclient_test.go — helpers shared by the WebSocket tests.
//
// The conformance tests drive Breeze's server with a hand-written client, not with
// DialWS. DialWS is Breeze's own code, and a test that talks to the server through
// it can only prove the two halves agree, which they would also do while both being
// wrong in the same way — the way the first frame of every fragmented message used to
// poison the next one without anything noticing. A raw client writes exactly the
// bytes the test says, including the ones no conforming client sends, and reads
// exactly what comes back.
//
// Everything here is plain TCP and the standard library, so the tests run unchanged
// on Windows and in CI, with no external service.

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2/gnetcfg"
)

// wsTestTimeout is how long a test waits for something that should happen. It is
// generous because a loaded CI machine is slow, not wrong; a test that passes does
// not wait it out.
const wsTestTimeout = 5 * time.Second

// ─── Server harness ──────────────────────────────────────────────────────────

// wsTestServer is a running Breeze server with one WebSocket endpoint at /ws.
type wsTestServer struct {
	t    *testing.T
	app  *Breeze
	port int
	hub  *WSHub
}

// newWSTestServer starts a server whose /ws endpoint uses opts and h. workers is the
// size of the worker pool: ordering and shutdown bugs hide behind a one-worker pool
// (everything is serialised there), so tests that are about concurrency ask for more
// than the single CPU a CI runner may have. tick, when positive, shortens the engine
// tick for the heartbeat tests.
func newWSTestServer(t *testing.T, workers int, opts WSOptions, h WSHandler, tick time.Duration) *wsTestServer {
	t.Helper()

	port := wsTestPort(t)
	app := New(NewRouter(), NewEventLoopWorkerPool(workers))
	if tick > 0 {
		app.SetEngineConfig(gnetcfg.Config{TickInterval: tick})
	}
	hub := app.WebSocketWithOptions("/ws", h, opts)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = app.Run(port, false)
	}()
	wsWaitForListener(t, port)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wsTestTimeout)
		defer cancel()
		_ = app.Stop(ctx)
		select {
		case <-done:
		case <-time.After(wsTestTimeout):
		}
	})
	return &wsTestServer{t: t, app: app, port: port, hub: hub}
}

func (s *wsTestServer) addr() string { return "127.0.0.1:" + strconv.Itoa(s.port) }

func (s *wsTestServer) url() string { return "ws://" + s.addr() + "/ws" }

// dial opens a raw connection and requires the upgrade to succeed.
func (s *wsTestServer) dial(hdr map[string]string) *wsRaw {
	s.t.Helper()
	c, status := wsRawHandshake(s.t, s.addr(), "/ws", hdr)
	if status != 101 {
		s.t.Fatalf("handshake answered %d, want 101", status)
	}
	return c
}

// ─── Recorder ────────────────────────────────────────────────────────────────

type wsRecMessage struct {
	conn    *WSConn
	opcode  byte
	payload []byte
}

type wsRecClose struct {
	conn   *WSConn
	code   uint16
	reason string
}

// wsRecorder is a WSHandler that reports every callback on a channel, so a test can
// wait for exactly the events it expects and see them in the order they happened.
type wsRecorder struct {
	connects chan *WSConn
	messages chan wsRecMessage
	closes   chan wsRecClose
	pings    chan []byte
	pongs    chan []byte

	// onMessage, when set, runs inside OnMessage after the message is recorded.
	onMessage func(c *WSConn, op byte, p []byte)
	onConnect func(c *WSConn)
}

func newWSRecorder() *wsRecorder {
	return &wsRecorder{
		connects: make(chan *WSConn, 64),
		messages: make(chan wsRecMessage, 1024),
		closes:   make(chan wsRecClose, 64),
		pings:    make(chan []byte, 64),
		pongs:    make(chan []byte, 64),
	}
}

func (r *wsRecorder) OnConnect(c *WSConn) {
	if r.onConnect != nil {
		r.onConnect(c)
	}
	r.connects <- c
}

func (r *wsRecorder) OnMessage(c *WSConn, op byte, p []byte) {
	r.messages <- wsRecMessage{c, op, p}
	if r.onMessage != nil {
		r.onMessage(c, op, p)
	}
}

func (r *wsRecorder) OnClose(c *WSConn, code uint16, reason string) {
	r.closes <- wsRecClose{c, code, reason}
}

func (r *wsRecorder) OnPing(_ *WSConn, p []byte) { r.pings <- p }
func (r *wsRecorder) OnPong(_ *WSConn, p []byte) { r.pongs <- p }

func (r *wsRecorder) waitConnect(t *testing.T) *WSConn {
	t.Helper()
	select {
	case c := <-r.connects:
		return c
	case <-time.After(wsTestTimeout):
		t.Fatal("OnConnect never ran")
		return nil
	}
}

func (r *wsRecorder) waitMessage(t *testing.T) wsRecMessage {
	t.Helper()
	select {
	case m := <-r.messages:
		return m
	case <-time.After(wsTestTimeout):
		t.Fatal("no message reached OnMessage")
		return wsRecMessage{}
	}
}

func (r *wsRecorder) waitClose(t *testing.T) wsRecClose {
	t.Helper()
	select {
	case c := <-r.closes:
		return c
	case <-time.After(wsTestTimeout):
		t.Fatal("OnClose never ran")
		return wsRecClose{}
	}
}

// noMessage fails if a message arrives within d.
func (r *wsRecorder) noMessage(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case m := <-r.messages:
		t.Fatalf("unexpected message reached the handler: op=%d %q", m.opcode, m.payload)
	case <-time.After(d):
	}
}

// wsEchoHandler echoes every message back to its sender.
func wsEchoHandler() *WSHandlerFunc {
	return &WSHandlerFunc{
		Message: func(c *WSConn, op byte, p []byte) { _ = c.Send(op, p) },
	}
}

// ─── Raw client ──────────────────────────────────────────────────────────────

// wsRawFrame is one frame as it crosses the wire.
type wsRawFrame struct {
	fin        bool
	rsv1       bool
	rsv2, rsv3 bool
	opcode     byte
	payload    []byte
}

func wsText(s string) wsRawFrame { return wsRawFrame{fin: true, opcode: wsOpText, payload: []byte(s)} }
func wsBin(p []byte) wsRawFrame  { return wsRawFrame{fin: true, opcode: wsOpBinary, payload: p} }
func wsPing(p []byte) wsRawFrame { return wsRawFrame{fin: true, opcode: wsOpPing, payload: p} }
func wsPong(p []byte) wsRawFrame { return wsRawFrame{fin: true, opcode: wsOpPong, payload: p} }
func wsFrag(op byte, fin bool, p []byte) wsRawFrame {
	return wsRawFrame{fin: fin, opcode: op, payload: p}
}

// wsCloseFrame builds a Close frame with a status code and reason.
func wsCloseFrame(code uint16, reason string) wsRawFrame {
	p := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(p, code)
	copy(p[2:], reason)
	return wsRawFrame{fin: true, opcode: wsOpClose, payload: p}
}

// wsRawEncode serialises f. Length encoding follows the payload size, so a test that
// needs a deliberately wrong one builds the bytes itself.
func wsRawEncode(f wsRawFrame, mask bool) []byte {
	b0 := f.opcode
	if f.fin {
		b0 |= 0x80
	}
	if f.rsv1 {
		b0 |= 0x40
	}
	if f.rsv2 {
		b0 |= 0x20
	}
	if f.rsv3 {
		b0 |= 0x10
	}
	var maskBit byte
	if mask {
		maskBit = 0x80
	}
	out := []byte{b0}
	n := len(f.payload)
	switch {
	case n < 126:
		out = append(out, maskBit|byte(n))
	case n < 65536:
		out = append(out, maskBit|126, byte(n>>8), byte(n))
	default:
		out = append(out, maskBit|127)
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], uint64(n))
		out = append(out, l[:]...)
	}
	if !mask {
		return append(out, f.payload...)
	}
	key := [4]byte{0x37, 0xfa, 0x21, 0x3d}
	out = append(out, key[:]...)
	for i, c := range f.payload {
		out = append(out, c^key[i&3])
	}
	return out
}

// wsRaw is a WebSocket client with no opinions: it sends what it is told to.
type wsRaw struct {
	t      *testing.T
	nc     net.Conn
	br     *bufio.Reader
	Header map[string]string // response headers, lower-cased; later duplicates are joined
}

// wsRawHandshake dials, sends an upgrade request and reads the response head. It does
// not require a 101: the caller gets the status and decides.
func wsRawHandshake(t *testing.T, addr, path string, extra map[string]string) (*wsRaw, int) {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, wsTestTimeout)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = nc.Close() })

	const key = "dGhlIHNhbXBsZSBub25jZQ==" // the RFC 6455 §1.3 example
	var req strings.Builder
	req.WriteString("GET ")
	req.WriteString(path)
	req.WriteString(" HTTP/1.1\r\nHost: ")
	req.WriteString(addr)
	req.WriteString("\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n")
	req.WriteString("Sec-WebSocket-Key: " + key + "\r\nSec-WebSocket-Version: 13\r\n")
	for k, v := range extra {
		req.WriteString(k)
		req.WriteString(": ")
		req.WriteString(v)
		req.WriteString("\r\n")
	}
	req.WriteString("\r\n")
	if _, err := nc.Write([]byte(req.String())); err != nil {
		t.Fatalf("write handshake: %v", err)
	}

	c := &wsRaw{t: t, nc: nc, br: bufio.NewReader(nc), Header: map[string]string{}}
	_ = nc.SetReadDeadline(time.Now().Add(wsTestTimeout))
	line, err := c.br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	f := strings.Fields(line)
	if len(f) < 2 {
		t.Fatalf("bad status line %q", line)
	}
	status, _ := strconv.Atoi(f[1])
	for {
		l, err := c.br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		l = strings.TrimRight(l, "\r\n")
		if l == "" {
			break
		}
		if i := strings.IndexByte(l, ':'); i > 0 {
			name := strings.ToLower(l[:i])
			val := strings.TrimSpace(l[i+1:])
			if prev, ok := c.Header[name]; ok {
				val = prev + ", " + val
			}
			c.Header[name] = val
		}
	}
	if status == 101 && c.Header["sec-websocket-accept"] != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("Sec-WebSocket-Accept = %q, want the RFC 6455 §1.3 value", c.Header["sec-websocket-accept"])
	}
	return c, status
}

// send writes f masked, as a client must.
func (c *wsRaw) send(f wsRawFrame) {
	c.t.Helper()
	c.sendBytes(wsRawEncode(f, true))
}

func (c *wsRaw) sendBytes(b []byte) {
	c.t.Helper()
	_ = c.nc.SetWriteDeadline(time.Now().Add(wsTestTimeout))
	if _, err := c.nc.Write(b); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

// recv reads one frame. A server's frames are not masked.
func (c *wsRaw) recv(timeout time.Duration) (wsRawFrame, error) {
	_ = c.nc.SetReadDeadline(time.Now().Add(timeout))
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return wsRawFrame{}, err
	}
	f := wsRawFrame{
		fin: h[0]&0x80 != 0, rsv1: h[0]&0x40 != 0, rsv2: h[0]&0x20 != 0, rsv3: h[0]&0x10 != 0,
		opcode: h[0] & 0x0f,
	}
	if h[1]&0x80 != 0 {
		return f, errors.New("server sent a masked frame")
	}
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var e [2]byte
		if _, err := io.ReadFull(c.br, e[:]); err != nil {
			return f, err
		}
		n = uint64(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		if _, err := io.ReadFull(c.br, e[:]); err != nil {
			return f, err
		}
		n = binary.BigEndian.Uint64(e[:])
	}
	f.payload = make([]byte, n)
	if _, err := io.ReadFull(c.br, f.payload); err != nil {
		return f, err
	}
	return f, nil
}

// mustRecv reads one frame or fails the test.
func (c *wsRaw) mustRecv() wsRawFrame {
	c.t.Helper()
	f, err := c.recv(wsTestTimeout)
	if err != nil {
		c.t.Fatalf("expected a frame, got: %v", err)
	}
	return f
}

// expectText reads a frame and requires it to be an unfragmented text frame.
func (c *wsRaw) expectText(want string) {
	c.t.Helper()
	f := c.mustRecv()
	if f.opcode != wsOpText || !f.fin || string(f.payload) != want {
		c.t.Fatalf("got opcode=%d fin=%v %q, want text %q", f.opcode, f.fin, trunc(f.payload), trunc([]byte(want)))
	}
}

// expectClose reads frames until the Close frame, requires its status code to be
// code, and returns the reason.
func (c *wsRaw) expectClose(code uint16) string {
	c.t.Helper()
	for {
		f, err := c.recv(wsTestTimeout)
		if err != nil {
			c.t.Fatalf("expected a Close frame with %d, got: %v", code, err)
		}
		if f.opcode != wsOpClose {
			continue // a pong or an echoed message that preceded it
		}
		if len(f.payload) < 2 {
			if code == 0 {
				return ""
			}
			c.t.Fatalf("Close frame has no status code, want %d", code)
		}
		got := binary.BigEndian.Uint16(f.payload)
		if got != code {
			c.t.Fatalf("Close code = %d (%q), want %d", got, f.payload[2:], code)
		}
		return string(f.payload[2:])
	}
}

// expectEOF waits for the server to close the TCP connection. Frames that arrive
// first are returned, since a graceful close may be preceded by some.
func (c *wsRaw) expectEOF(within time.Duration) []wsRawFrame {
	c.t.Helper()
	var seen []wsRawFrame
	deadline := time.Now().Add(within)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("the connection stayed open for %v", within)
		}
		f, err := c.recv(left)
		if err != nil {
			if isTimeout(err) {
				c.t.Fatalf("the connection stayed open for %v", within)
			}
			return seen // EOF or reset: closed
		}
		seen = append(seen, f)
	}
}

// expectOpen requires the connection to still be open after d, with nothing to read.
func (c *wsRaw) expectOpen(d time.Duration) {
	c.t.Helper()
	f, err := c.recv(d)
	if err == nil {
		c.t.Fatalf("expected silence, got a frame: opcode=%d %q", f.opcode, trunc(f.payload))
	}
	if !isTimeout(err) {
		c.t.Fatalf("expected an open connection, got: %v", err)
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func trunc(b []byte) string {
	if len(b) > 40 {
		return fmt.Sprintf("%q… (%d bytes)", b[:40], len(b))
	}
	return fmt.Sprintf("%q", b)
}

// ─── Deflate, independently of the production code ───────────────────────────

// wsTestDeflate compresses as RFC 7692 §7.2.1 describes, written directly against
// compress/flate so the tests do not check wsDeflate with itself.
func wsTestDeflate(t *testing.T, payload []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := flate.NewWriter(&b, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	out := b.Bytes()
	if !bytes.HasSuffix(out, []byte{0, 0, 0xff, 0xff}) {
		t.Fatalf("a sync flush did not end in 00 00 ff ff: % x", out[max(0, len(out)-8):])
	}
	return append([]byte(nil), out[:len(out)-4]...)
}

// wsTestInflate is the receiving half of §7.2.2.
func wsTestInflate(t *testing.T, payload []byte) []byte {
	t.Helper()
	src := io.MultiReader(bytes.NewReader(payload), bytes.NewReader([]byte{0, 0, 0xff, 0xff, 1, 0, 0, 0xff, 0xff}))
	out, err := io.ReadAll(flate.NewReader(src))
	if err != nil {
		t.Fatalf("inflate: %v", err)
	}
	return out
}

// ─── Small utilities ─────────────────────────────────────────────────────────

// wsEventually polls cond until it holds or the timeout passes.
func wsEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wsTestTimeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// wsSignal is a one-shot flag that goroutines can set and a test can wait on.
type wsSignal struct {
	once sync.Once
	ch   chan struct{}
	n    atomic.Int32
}

func newWSSignal() *wsSignal { return &wsSignal{ch: make(chan struct{})} }

func (s *wsSignal) fire() { s.n.Add(1); s.once.Do(func() { close(s.ch) }) }

func (s *wsSignal) wait(t *testing.T, what string) {
	t.Helper()
	select {
	case <-s.ch:
	case <-time.After(wsTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// rawUpgradeStatus sends a valid upgrade request after mutate has had its way with
// it, and returns the status line's code. It exists for the handshake refusals, where
// the interesting request is one a real client would never send.
func rawUpgradeStatus(t *testing.T, addr string, mutate func(string) string) int {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, wsTestTimeout)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer nc.Close()

	req := "GET /ws HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if mutate != nil {
		req = mutate(req)
	}
	_ = nc.SetDeadline(time.Now().Add(wsTestTimeout))
	if _, err := nc.Write([]byte(req)); err != nil {
		t.Fatalf("write: %v", err)
	}
	line, err := bufio.NewReader(nc).ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	f := strings.Fields(line)
	if len(f) < 2 {
		t.Fatalf("bad status line %q", line)
	}
	code, _ := strconv.Atoi(f[1])
	return code
}
