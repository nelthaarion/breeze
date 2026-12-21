package breeze

// websocket_options_test.go — the per-endpoint settings of WebSocketWithOptions, and
// the API a handler gets on its connection.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// ─── Subprotocols ────────────────────────────────────────────────────────────

func TestSubprotocolSelection(t *testing.T) {
	cases := []struct {
		name    string
		server  []string
		offered string
		want    string
	}{
		{"server preference wins over client order", []string{"v2", "v1"}, "v1, v2", "v2"},
		{"only one in common", []string{"v2", "v1"}, "v1", "v1"},
		{"none in common is not an error", []string{"v2", "v1"}, "v3", ""},
		{"nothing offered", []string{"v2"}, "", ""},
		{"first of several unknown", []string{"v2"}, "v3, v2", "v2"},
		{"whitespace around names", []string{"v2", "v1"}, "v1 ,  v2 ", "v2"},
		{"matching is exact", []string{"chat"}, "Chat", ""},
		{"endpoint without subprotocols", nil, "v1", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newWSRecorder()
			srv := newWSTestServer(t, 2, WSOptions{Subprotocols: tc.server}, rec, 0)
			hdr := map[string]string{}
			if tc.offered != "" {
				hdr["Sec-WebSocket-Protocol"] = tc.offered
			}
			c := srv.dial(hdr)
			if got := c.Header["sec-websocket-protocol"]; got != tc.want {
				t.Fatalf("Sec-WebSocket-Protocol = %q, want %q", got, tc.want)
			}
			if got := rec.waitConnect(t).Subprotocol(); got != tc.want {
				t.Errorf("WSConn.Subprotocol() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDialWSSelectsASubprotocolFromTheServer(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{Subprotocols: []string{"graphql-ws", "json"}}, wsEchoHandler(), 0)
	conn, err := DialWS(srv.url(), WSClientConfig{Subprotocols: []string{"json", "graphql-ws"}})
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	defer conn.Close(WsCloseNormalClosure, "")
	if got := conn.Subprotocol(); got != "graphql-ws" {
		t.Fatalf("negotiated %q, want the server's first preference graphql-ws", got)
	}
}

// ─── Origin ──────────────────────────────────────────────────────────────────

func TestOriginPolicy(t *testing.T) {
	cases := []struct {
		name   string
		opts   WSOptions
		origin string // "" sends no Origin header
		want   int
	}{
		{"no policy accepts anything, as it always did", WSOptions{}, "https://evil.example", 101},
		{"allowed exact origin", WSOptions{AllowedOrigins: []string{"https://app.example.com"}}, "https://app.example.com", 101},
		{"exact origin compares case-insensitively", WSOptions{AllowedOrigins: []string{"https://app.example.com"}}, "HTTPS://APP.EXAMPLE.COM", 101},
		{"another origin is refused", WSOptions{AllowedOrigins: []string{"https://app.example.com"}}, "https://evil.example", 403},
		{"same host, other scheme, is another origin", WSOptions{AllowedOrigins: []string{"https://app.example.com"}}, "http://app.example.com", 403},
		{"host pattern", WSOptions{AllowedOrigins: []string{"*.trusted.org"}}, "https://a.trusted.org", 101},
		{"host pattern does not match the bare domain", WSOptions{AllowedOrigins: []string{"*.trusted.org"}}, "https://trusted.org", 403},
		{"host pattern does not match a suffix trick", WSOptions{AllowedOrigins: []string{"*.trusted.org"}}, "https://a.trusted.org.evil.example", 403},
		{"host with port", WSOptions{AllowedOrigins: []string{"localhost:3000"}}, "http://localhost:3000", 101},
		{"host with the wrong port", WSOptions{AllowedOrigins: []string{"localhost:3000"}}, "http://localhost:4000", 403},
		{"wildcard", WSOptions{AllowedOrigins: []string{"*"}}, "https://anything.example", 101},
		{"the null origin is refused unless named", WSOptions{AllowedOrigins: []string{"https://app.example.com"}}, "null", 403},
		{"the null origin may be named", WSOptions{AllowedOrigins: []string{"null"}}, "null", 101},
		{"a malformed origin is refused", WSOptions{AllowedOrigins: []string{"https://app.example.com"}}, "ht!tp://%zz", 403},
		{"no Origin header is not a browser", WSOptions{AllowedOrigins: []string{"https://app.example.com"}}, "", 101},
		{"custom check: allowed", WSOptions{CheckOrigin: func(c *Context) bool { return c.Req.Header["origin"] == "https://ok.example" }}, "https://ok.example", 101},
		{"custom check: refused", WSOptions{CheckOrigin: func(c *Context) bool { return false }}, "https://ok.example", 403},
		{"custom check takes precedence over the list", WSOptions{
			CheckOrigin:    func(c *Context) bool { return false },
			AllowedOrigins: []string{"*"},
		}, "https://ok.example", 403},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWSTestServer(t, 2, tc.opts, wsEchoHandler(), 0)
			hdr := map[string]string{}
			if tc.origin != "" {
				hdr["Origin"] = tc.origin
			}
			_, status := wsRawHandshake(t, srv.addr(), "/ws", hdr)
			if status != tc.want {
				t.Fatalf("status = %d, want %d", status, tc.want)
			}
		})
	}
}

func TestWSSameOrigin(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{CheckOrigin: WSSameOrigin}, wsEchoHandler(), 0)
	for origin, want := range map[string]int{
		"http://" + srv.addr():           101, // the page was served by this server
		"http://127.0.0.1:1":             403,
		"http://evil.example":            403,
		"http://" + srv.addr() + ".evil": 403,
		"":                               101, // not a browser
	} {
		hdr := map[string]string{}
		if origin != "" {
			hdr["Origin"] = origin
		}
		_, status := wsRawHandshake(t, srv.addr(), "/ws", hdr)
		if status != want {
			t.Errorf("Origin %q: status = %d, want %d", origin, status, want)
		}
	}
}

// ─── Guard and OnUpgrade ─────────────────────────────────────────────────────

func TestGuardRefusesBeforeTheUpgrade(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{
		Guard: func(c *Context) bool { return c.Req.Header["authorization"] == "Bearer good" },
	}, wsEchoHandler(), 0)

	if _, status := wsRawHandshake(t, srv.addr(), "/ws", nil); status != 401 {
		t.Errorf("without credentials: status = %d, want 401", status)
	}
	if _, status := wsRawHandshake(t, srv.addr(), "/ws", map[string]string{"Authorization": "Bearer bad"}); status != 401 {
		t.Errorf("with bad credentials: status = %d, want 401", status)
	}
	if _, status := wsRawHandshake(t, srv.addr(), "/ws", map[string]string{"Authorization": "Bearer good"}); status != 101 {
		t.Errorf("with good credentials: status = %d, want 101", status)
	}
}

func TestTheOlderRegistrationsStillWork(t *testing.T) {
	port := wsTestPort(t)
	app := New(NewRouter(), NewEventLoopWorkerPool(2))
	app.WebSocket("/plain", wsEchoHandler())
	app.WebSocketWithGuard("/guarded", func(c *Context) bool { return c.Req.Query.Get("k") == "1" }, wsEchoHandler())
	go func() { _ = app.Run(port, false) }()
	wsWaitForListener(t, port)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wsTestTimeout)
		defer cancel()
		_ = app.Stop(ctx)
	})

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if _, status := wsRawHandshake(t, addr, "/plain", nil); status != 101 {
		t.Errorf("/plain: %d", status)
	}
	if _, status := wsRawHandshake(t, addr, "/guarded", nil); status != 401 {
		t.Errorf("/guarded without the key: %d", status)
	}
	c, status := wsRawHandshake(t, addr, "/guarded?k=1", nil)
	if status != 101 {
		t.Fatalf("/guarded with the key: %d", status)
	}
	c.send(wsText("hi"))
	c.expectText("hi")
}

// OnUpgrade is the one place the request is still in hand: what the handler will
// need from it is attached to the connection there.
func TestOnUpgradeAttachesWhatTheHandlerNeeds(t *testing.T) {
	type session struct{ user, agent string }
	h := &WSHandlerFunc{
		Message: func(c *WSConn, op byte, p []byte) {
			s, _ := c.UserData().(session)
			_ = c.SendText(fmt.Sprintf("%s/%s/%s", s.user, s.agent, p))
		},
	}
	srv := newWSTestServer(t, 2, WSOptions{
		OnUpgrade: func(ctx *Context, conn *WSConn) {
			conn.SetUserData(session{user: ctx.Req.Query.Get("user"), agent: ctx.Req.Header["user-agent"]})
		},
	}, h, 0)

	c, status := wsRawHandshake(t, srv.addr(), "/ws?user=alice", map[string]string{"User-Agent": "tester"})
	if status != 101 {
		t.Fatalf("status %d", status)
	}
	c.send(wsText("ping"))
	c.expectText("alice/tester/ping")
}

// ─── Heartbeat ───────────────────────────────────────────────────────────────

// readUntil reads frames, answering pings with pongs when answer is set, and calls
// onFrame for each one, until it returns false or the deadline passes.
func (c *wsRaw) pump(d time.Duration, answer bool, onFrame func(wsRawFrame)) {
	c.t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		f, err := c.recv(time.Until(end))
		if err != nil {
			if isTimeout(err) {
				return
			}
			c.t.Fatalf("connection ended while pumping: %v", err)
		}
		if f.opcode == wsOpPing && answer {
			c.send(wsPong(f.payload))
		}
		if onFrame != nil {
			onFrame(f)
		}
	}
}

func TestHeartbeatPingsAQuietConnectionAndAPongKeepsItOpen(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{PingInterval: 150 * time.Millisecond, IdleTimeout: 1200 * time.Millisecond}, rec, 20*time.Millisecond)
	c := srv.dial(nil)
	rec.waitConnect(t)

	pings := 0
	var firstAt, lastAt time.Time
	c.pump(1800*time.Millisecond, true, func(f wsRawFrame) {
		switch f.opcode {
		case wsOpPing:
			if pings == 0 {
				firstAt = time.Now()
			}
			lastAt = time.Now()
			pings++
		case wsOpClose:
			t.Errorf("the server closed a connection that was answering its pings: %v", f)
		}
	})
	if pings < 4 {
		t.Fatalf("only %d pings in 1.8s with a 150ms interval", pings)
	}
	if mean := lastAt.Sub(firstAt) / time.Duration(pings-1); mean < 100*time.Millisecond {
		t.Errorf("pings arrived every %v on average, faster than the 150ms interval", mean)
	}

	// The connection survived longer than the idle timeout only because of the pongs.
	c.send(wsText("still here"))
	rec.waitMessage(t)
}

func TestIdleTimeoutClosesASilentConnection(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{IdleTimeout: 300 * time.Millisecond}, rec, 20*time.Millisecond)
	c := srv.dial(nil)
	rec.waitConnect(t)

	start := time.Now()
	reason := c.expectClose(WsCloseGoingAway)
	if reason != "idle timeout" {
		t.Errorf("reason = %q", reason)
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Errorf("closed after %v, before the 300ms idle timeout", d)
	}
	c.expectEOF(wsTestTimeout) // a silent peer is not waited for
	if got := rec.waitClose(t); got.code != WsCloseGoingAway {
		t.Errorf("OnClose code = %d, want 1001", got.code)
	}
	wsEventually(t, "the hub to empty", func() bool { return srv.hub.Count() == 0 })
}

// An idle timeout shorter than the engine tick cannot be met by any peer — a ping goes
// out once a tick at most — so the sweep allows a tick of slack instead of closing a
// connection that is answering every ping it is sent.
func TestIdleTimeoutShorterThanATickDoesNotCloseAHealthyConnection(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{PingInterval: 100 * time.Millisecond, IdleTimeout: 120 * time.Millisecond}, rec, 100*time.Millisecond)
	c := srv.dial(nil)
	rec.waitConnect(t)

	pings := 0
	c.pump(1200*time.Millisecond, true, func(f wsRawFrame) {
		switch f.opcode {
		case wsOpPing:
			pings++
		case wsOpClose:
			t.Errorf("a connection answering its pings was closed: %v", f)
		}
	})
	if pings < 5 {
		t.Fatalf("only %d pings in 1.2s at a 100ms tick", pings)
	}

	// Stop answering: now the timeout applies, within a couple of ticks.
	c.expectClose(WsCloseGoingAway)
	c.expectEOF(wsTestTimeout)
	if got := rec.waitClose(t); got.code != WsCloseGoingAway {
		t.Errorf("OnClose code = %d, want 1001", got.code)
	}
}

func TestTrafficKeepsAnIdleTimeoutAtBay(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{IdleTimeout: 500 * time.Millisecond}, wsEchoHandler(), 20*time.Millisecond)
	c := srv.dial(nil)

	for i := 0; i < 8; i++ { // 8 x 150ms is well over the timeout
		time.Sleep(150 * time.Millisecond)
		c.send(wsText(fmt.Sprint(i)))
		c.expectText(fmt.Sprint(i))
	}
	c.expectClose(WsCloseGoingAway) // and once it stops, the timeout does apply
}

func TestNoHeartbeatWithoutTheOptions(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 20*time.Millisecond)
	c := srv.dial(nil)
	c.expectOpen(400 * time.Millisecond) // no ping, no close
}

// ─── Backpressure ────────────────────────────────────────────────────────────

// A peer that stops reading must not be able to make the server hold everything
// that is sent to it.
func TestSlowConsumerIsDroppedAtTheBufferLimit(t *testing.T) {
	rec := newWSRecorder()
	const limit = 256 << 10
	srv := newWSTestServer(t, 2, WSOptions{MaxBufferedAmount: limit}, rec, 0)
	c := srv.dial(nil) // connects, then never reads
	conn := rec.waitConnect(t)
	_ = c

	chunk := make([]byte, 64<<10)
	var sendErr error
	sent := 0
	for ; sent < 4000 && sendErr == nil; sent++ { // up to ~250 MiB
		sendErr = conn.Send(wsOpBinary, chunk)
	}
	if !errors.Is(sendErr, ErrWSSlowConsumer) {
		t.Fatalf("after %d sends of 64 KiB to a peer that reads nothing, err = %v, want ErrWSSlowConsumer", sent, sendErr)
	}
	if got := conn.BufferedAmount(); got > limit+int64(len(chunk))+64 {
		t.Errorf("BufferedAmount = %d, above the %d limit plus one frame", got, limit)
	}
	if !conn.IsClosed() {
		t.Error("the slow consumer was not closed")
	}
	if err := conn.Send(wsOpText, []byte("x")); !errors.Is(err, ErrWSConnClosed) {
		t.Errorf("send after the drop: err = %v, want ErrWSConnClosed", err)
	}
	if got := rec.waitClose(t); got.code != WsClosePolicyViolation {
		t.Errorf("OnClose code = %d, want 1008", got.code)
	}
}

func TestAReadingPeerIsNotMistakenForASlowOne(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{MaxBufferedAmount: 8 << 20}, rec, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)

	// Shrink the socket buffers at both ends so that the burst below cannot fit in the
	// kernel and the surplus waits in gnet's outbound buffer, which is the state this
	// test is about. With the defaults it depended on the host's TCP memory settings
	// and on how soon the peer was scheduled: a machine that swallowed the burst never
	// reached that state, and one that did not left the accounting at the size the
	// buffer had when the last send returned, long after the peer had read it all.
	// 64 KiB keeps the kernel's share well under the 2.5 MiB sent and the transfer fast.
	if tc, ok := c.nc.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(64 << 10)
	}
	if sb, ok := conn.conn.(interface{ SetWriteBuffer(int) error }); ok {
		_ = sb.SetWriteBuffer(64 << 10)
	}

	const n = 40
	chunk := make([]byte, 64<<10)
	for i := 0; i < n; i++ {
		if err := conn.Send(wsOpBinary, chunk); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	for i := 0; i < n; i++ {
		if f := c.mustRecv(); len(f.payload) != len(chunk) {
			t.Fatalf("message %d has %d bytes", i, len(f.payload))
		}
	}
	wsEventually(t, "the accounting to drain", func() bool { return conn.BufferedAmount() == 0 })
}

// Without the option nothing is counted, and sends are not refused for size.
func TestBufferAccountingIsOffByDefault(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)
	_ = c
	for i := 0; i < 50; i++ {
		if err := conn.Send(wsOpBinary, make([]byte, 64<<10)); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if conn.BufferedAmount() != 0 {
		t.Error("BufferedAmount is tracked although MaxBufferedAmount is not set")
	}
}

// ─── UTF-8 switch ────────────────────────────────────────────────────────────

func TestAllowInvalidUTF8TurnsTheCheckOff(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{AllowInvalidUTF8: true}, rec, 0)
	c := srv.dial(nil)

	c.send(wsRawFrame{fin: true, opcode: wsOpText, payload: []byte{0xff, 0xfe}})
	if got := rec.waitMessage(t); len(got.payload) != 2 {
		t.Fatalf("handler got %v", got.payload)
	}
	// Fragmented too.
	c.send(wsFrag(wsOpText, false, []byte{0xff}))
	c.send(wsFrag(wsOpContinuation, true, []byte{0xfe}))
	if got := rec.waitMessage(t); len(got.payload) != 2 {
		t.Fatalf("handler got %v", got.payload)
	}
}

// ─── Validation ──────────────────────────────────────────────────────────────

func TestInvalidOptionsPanicAtRegistration(t *testing.T) {
	cases := map[string]WSOptions{
		"negative MaxMessageSize":       {MaxMessageSize: -1},
		"negative PingInterval":         {PingInterval: -time.Second},
		"negative IdleTimeout":          {IdleTimeout: -time.Second},
		"negative CloseTimeout":         {CloseTimeout: -time.Second},
		"negative MaxBufferedAmount":    {MaxBufferedAmount: -1},
		"negative MaxFragmentSize":      {MaxFragmentSize: -1},
		"negative MaxCompressionRatio":  {MaxCompressionRatio: -1},
		"negative MaxConnections":       {MaxConnections: -1},
		"negative MaxConnectionsPerIP":  {MaxConnectionsPerIP: -1},
		"negative topic limit":          {MaxTopicsPerConnection: -1},
		"negative subscriber limit":     {MaxTopicSubscribers: -1},
		"negative HandlerBudget":        {HandlerBudget: -time.Second},
		"invalid outbound policy":       {OutboundPolicy: 99},
		"compression level too high":    {EnableCompression: true, CompressionLevel: 10},
		"compression level too low":     {EnableCompression: true, CompressionLevel: -3},
		"negative compression cutoff":   {EnableCompression: true, CompressionThreshold: -1},
		"subprotocol with a space":      {Subprotocols: []string{"not a token"}},
		"empty subprotocol":             {Subprotocols: []string{""}},
		"subprotocol with a line break": {Subprotocols: []string{"a\r\nX: y"}},
		"malformed origin pattern":      {AllowedOrigins: []string{"[abc"}},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("registration accepted the option instead of panicking")
				}
			}()
			app := New(NewRouter(), NewEventLoopWorkerPool(1))
			app.WebSocketWithOptions("/ws", wsEchoHandler(), opts)
		})
	}

	// The zero value, and every documented edge, are fine.
	app := New(NewRouter(), NewEventLoopWorkerPool(1))
	app.WebSocketWithOptions("/a", wsEchoHandler(), WSOptions{})
	app.WebSocketWithOptions("/b", wsEchoHandler(), WSOptions{EnableCompression: true, CompressionLevel: -2})
	app.WebSocketWithOptions("/c", wsEchoHandler(), WSOptions{EnableCompression: true, CompressionLevel: 9})
	app.WebSocketWithOptions("/d", wsEchoHandler(), WSOptions{Subprotocols: []string{"a.b-c_d", "x+y"}, AllowedOrigins: []string{"*.example.com"}})
	app.WebSocketWithOptions("/e", wsEchoHandler(), WSOptions{MaxCompressionRatio: 1, MaxFragmentSize: 1, MaxConnections: 1, MaxConnectionsPerIP: 1, MaxTopicsPerConnection: 1, MaxTopicSubscribers: 1, HandlerBudget: time.Second})
}

// ─── The connection API ──────────────────────────────────────────────────────

func TestSendOpcodes(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)

	for _, op := range []byte{wsOpContinuation, wsOpClose, 3, 4, 7, 0xB, 0xF, 0x80} {
		if err := conn.Send(op, []byte("x")); !errors.Is(err, ErrWSBadOpcode) {
			t.Errorf("Send(%#x): err = %v, want ErrWSBadOpcode", op, err)
		}
	}
	// Ping and pong are control frames: sent as such, and held to 125 bytes.
	if err := conn.Send(wsOpPing, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if f := c.mustRecv(); f.opcode != wsOpPing || string(f.payload) != "hi" {
		t.Fatalf("got %+v", f)
	}
	if err := conn.Send(wsOpPong, make([]byte, 126)); err == nil {
		t.Error("a 126-byte pong was accepted")
	}
	if err := conn.Send(wsOpText, []byte("t")); err != nil {
		t.Fatal(err)
	}
	c.expectText("t")
}

func TestSendJSON(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)

	if err := conn.SendJSON(map[string]any{"n": 1, "s": "é"}); err != nil {
		t.Fatal(err)
	}
	f := c.mustRecv()
	if f.opcode != wsOpText || string(f.payload) != `{"n":1,"s":"é"}` {
		t.Fatalf("got opcode=%d %q", f.opcode, f.payload)
	}
	if err := conn.SendJSON(make(chan int)); err == nil {
		t.Error("an unmarshalable value was sent")
	}
}

func TestConnectionIdentityAndUserData(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c1, c2 := srv.dial(nil), srv.dial(nil)
	a, b := rec.waitConnect(t), rec.waitConnect(t)

	if a.ID() == 0 || b.ID() == 0 || a.ID() == b.ID() {
		t.Fatalf("IDs %d and %d: want two distinct non-zero numbers", a.ID(), b.ID())
	}
	if a.UserData() != nil {
		t.Error("UserData is not nil on a new connection")
	}
	a.SetUserData("alice")
	a.SetUserData(42) // a different concrete type must not panic
	if a.UserData() != 42 {
		t.Errorf("UserData = %v", a.UserData())
	}
	a.SetUserData(nil)
	if a.UserData() != nil {
		t.Error("UserData can be cleared")
	}

	if a.IsClosed() {
		t.Error("IsClosed on an open connection")
	}
	c1.send(wsCloseFrame(1000, ""))
	c1.expectClose(1000)
	wsEventually(t, "IsClosed", func() bool { return a.IsClosed() })
	if b.IsClosed() {
		t.Error("closing one connection closed another")
	}
	_ = c2
	if b.RemoteAddr() == "" {
		t.Error("RemoteAddr is empty on an open connection")
	}
	// The address outlives the connection: it is what OnClose has to log.
	if a.RemoteAddr() == "" {
		t.Error("RemoteAddr is empty after the connection closed")
	}
}

func TestUserDataFromManyGoroutines(t *testing.T) {
	wc := &WSConn{}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				wc.SetUserData(fmt.Sprint(i, j))
				_ = wc.UserData()
			}
		}(i)
	}
	wg.Wait()
	if !strings.Contains(fmt.Sprint(wc.UserData()), " ") {
		t.Errorf("UserData = %v", wc.UserData())
	}
}
