package breeze

// websocket_conformance_test.go — RFC 6455 behaviour of the accepting side, checked
// over a real socket with a client that writes the exact bytes each case needs.
//
// The cases follow the sections of the Autobahn|Testsuite (framing, ping/pong,
// reserved bits, opcodes, fragmentation, UTF-8, closing, limits) because that is
// the vocabulary a WebSocket implementation is judged in; they are written out here
// so they run in `go test` with nothing to install.

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// echoRecorder is a recorder that also echoes, the usual shape of a conformance
// target.
func echoRecorder() *wsRecorder {
	rec := newWSRecorder()
	rec.onMessage = func(c *WSConn, op byte, p []byte) { _ = c.Send(op, p) }
	return rec
}

// finishCloseHandshake plays the client's half of a closing handshake that the
// server started: the Close frame has been read, so answer it, and expect the
// server to drop the connection.
func finishCloseHandshake(c *wsRaw, code uint16) {
	c.t.Helper()
	c.send(wsCloseFrame(code, ""))
	c.expectEOF(wsTestTimeout)
}

// ─── Opening handshake ───────────────────────────────────────────────────────

func TestHandshakeResponseHeaders(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	if got := c.Header["upgrade"]; !strings.EqualFold(got, "websocket") {
		t.Errorf("Upgrade = %q", got)
	}
	if got := c.Header["connection"]; !strings.EqualFold(got, "upgrade") {
		t.Errorf("Connection = %q", got)
	}
	if got := c.Header["sec-websocket-protocol"]; got != "" {
		t.Errorf("a subprotocol was selected although none was configured: %q", got)
	}
	if got := c.Header["sec-websocket-extensions"]; got != "" {
		t.Errorf("an extension was selected although none was configured: %q", got)
	}
}

func TestHandshakeRefusals(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)

	cases := []struct {
		name   string
		mutate func(string) string
		want   int
	}{
		{"missing key", func(r string) string {
			return strings.Replace(r, "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n", "", 1)
		}, 400},
		{"key that is not 16 bytes", func(r string) string { return strings.Replace(r, "dGhlIHNhbXBsZSBub25jZQ==", "c2hvcnQ=", 1) }, 400},
		{"wrong version", func(r string) string { return strings.Replace(r, "Version: 13", "Version: 8", 1) }, 426},
		{"no Upgrade header", func(r string) string { return strings.Replace(r, "Upgrade: websocket\r\n", "", 1) }, 400},
		{"no Connection: Upgrade", func(r string) string {
			return strings.Replace(r, "Connection: Upgrade\r\n", "Connection: close\r\n", 1)
		}, 400},
		{"POST", func(r string) string { return strings.Replace(r, "GET ", "POST ", 1) }, 405},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status := rawUpgradeStatus(t, srv.addr(), c.mutate)
			if status != c.want && !(c.name == "POST" && status == 404) {
				t.Errorf("status = %d, want %d", status, c.want)
			}
		})
	}
}

// ─── Framing ─────────────────────────────────────────────────────────────────

func TestEchoAcrossEveryLengthEncoding(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	// 125 is the last length in the base header, 126 the first with a 16-bit one,
	// 65536 the first with a 64-bit one.
	for _, n := range []int{0, 1, 125, 126, 127, 65535, 65536, 300000} {
		for _, op := range []byte{wsOpText, wsOpBinary} {
			payload := bytes.Repeat([]byte("a"), n)
			c.send(wsRawFrame{fin: true, opcode: op, payload: payload})
			f := c.mustRecv()
			if f.opcode != op || !f.fin || f.rsv1 || f.rsv2 || f.rsv3 || !bytes.Equal(f.payload, payload) {
				t.Fatalf("n=%d op=%d: echoed opcode=%d fin=%v rsv=%v%v%v len=%d", n, op, f.opcode, f.fin, f.rsv1, f.rsv2, f.rsv3, len(f.payload))
			}
		}
	}
}

// Every byte of a frame may arrive in a read of its own, and many frames in one.
func TestFramesSplitAndPipelinedAcrossReads(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	wire := wsRawEncode(wsText("dribbled one byte at a time"), true)
	for i := range wire {
		c.sendBytes(wire[i : i+1])
		if i%7 == 0 {
			time.Sleep(time.Millisecond) // let the server see some of them as separate reads
		}
	}
	c.expectText("dribbled one byte at a time")

	var burst []byte
	for i := 0; i < 200; i++ {
		burst = append(burst, wsRawEncode(wsText(fmt.Sprintf("m%03d", i)), true)...)
	}
	c.sendBytes(burst) // two hundred frames in one write
	for i := 0; i < 200; i++ {
		c.expectText(fmt.Sprintf("m%03d", i))
	}
}

// ─── Fragmentation ───────────────────────────────────────────────────────────

// The regression behind this whole file: the first fragmented message left the
// connection believing it was still in the middle of one, so the next message — any
// message — failed it with "new data frame during fragmentation".
func TestFragmentedMessageDoesNotPoisonTheNextOne(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	for round := 0; round < 3; round++ {
		c.send(wsFrag(wsOpText, false, []byte("Hel")))
		c.send(wsFrag(wsOpContinuation, false, []byte("lo, ")))
		c.send(wsFrag(wsOpContinuation, true, []byte("world")))
		c.expectText("Hello, world")

		c.send(wsText(fmt.Sprintf("single %d", round)))
		c.expectText(fmt.Sprintf("single %d", round))

		c.send(wsFrag(wsOpBinary, false, []byte{1, 2}))
		c.send(wsFrag(wsOpContinuation, true, []byte{3}))
		if f := c.mustRecv(); f.opcode != wsOpBinary || !bytes.Equal(f.payload, []byte{1, 2, 3}) {
			t.Fatalf("round %d: binary fragments echoed as opcode=%d %v", round, f.opcode, f.payload)
		}
	}
}

func TestFragmentationShapes(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	cases := []struct {
		name  string
		parts []string
		want  string
	}{
		{"two fragments", []string{"ab", "cd"}, "abcd"},
		{"empty first fragment", []string{"", "abc"}, "abc"},
		{"empty last fragment", []string{"abc", ""}, "abc"},
		{"empty fragments in the middle", []string{"a", "", "", "b"}, "ab"},
		{"one byte per fragment", strings.Split("fragmented", ""), "fragmented"},
		{"a thousand fragments", strings.Split(strings.Repeat("x", 1000), ""), strings.Repeat("x", 1000)},
	}
	for _, tc := range cases {
		for i, part := range tc.parts {
			op := byte(wsOpContinuation)
			if i == 0 {
				op = wsOpText
			}
			c.send(wsFrag(op, i == len(tc.parts)-1, []byte(part)))
		}
		c.expectText(tc.want)
	}
}

func TestControlFramesInterleaveWithAFragmentedMessage(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	c.send(wsFrag(wsOpText, false, []byte("one ")))
	c.send(wsPing([]byte("mid-message")))
	c.send(wsFrag(wsOpContinuation, false, []byte("two ")))
	c.send(wsPong([]byte("unsolicited"))) // a Pong needs no answer
	c.send(wsFrag(wsOpContinuation, true, []byte("three")))

	pong := c.mustRecv()
	if pong.opcode != wsOpPong || string(pong.payload) != "mid-message" {
		t.Fatalf("the ping was answered with opcode=%d %q", pong.opcode, pong.payload)
	}
	c.expectText("one two three")
	c.expectOpen(100 * time.Millisecond) // nothing else: the unsolicited Pong is not answered
}

// ─── Ping / pong ─────────────────────────────────────────────────────────────

func TestPingIsAnsweredWithTheSamePayload(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	for _, payload := range [][]byte{nil, []byte("x"), []byte("hello"), bytes.Repeat([]byte{0xAB}, 125)} {
		c.send(wsPing(payload))
		f := c.mustRecv()
		if f.opcode != wsOpPong || !f.fin || !bytes.Equal(f.payload, payload) {
			t.Fatalf("ping of %d bytes: got opcode=%d fin=%v payload of %d bytes", len(payload), f.opcode, f.fin, len(f.payload))
		}
	}
	// And a burst, pipelined: the pongs come back in order.
	var burst []byte
	for i := 0; i < 50; i++ {
		burst = append(burst, wsRawEncode(wsPing([]byte{byte(i)}), true)...)
	}
	c.sendBytes(burst)
	for i := 0; i < 50; i++ {
		if f := c.mustRecv(); f.opcode != wsOpPong || len(f.payload) != 1 || f.payload[0] != byte(i) {
			t.Fatalf("pong %d came back as %v", i, f)
		}
	}
}

// The handler sees pings and pongs when it asks to, in order with the messages.
func TestPingAndPongReachAHandlerThatAsksForThem(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)

	c.send(wsPing([]byte("p1")))
	c.send(wsPong([]byte("q1")))
	if got := <-rec.pings; string(got) != "p1" {
		t.Errorf("OnPing payload = %q", got)
	}
	if got := <-rec.pongs; string(got) != "q1" {
		t.Errorf("OnPong payload = %q", got)
	}
	if f := c.mustRecv(); f.opcode != wsOpPong || string(f.payload) != "p1" {
		t.Errorf("auto-pong missing: %v", f)
	}

	// A server-originated ping is answered by the client, and the answer is seen.
	if err := conn.Ping([]byte("srv")); err != nil {
		t.Fatal(err)
	}
	if f := c.mustRecv(); f.opcode != wsOpPing || string(f.payload) != "srv" {
		t.Fatalf("expected the server's ping, got %v", f)
	}
	c.send(wsPong([]byte("srv")))
	if got := <-rec.pongs; string(got) != "srv" {
		t.Errorf("OnPong payload = %q", got)
	}
}

// A handler that does not implement the optional interfaces must not be sent the
// frames at all (and must not break).
func TestPlainHandlerIgnoresPingAndPong(t *testing.T) {
	var got sync.Map
	h := &WSHandlerFunc{Message: func(c *WSConn, op byte, p []byte) { got.Store(string(p), true); _ = c.Send(op, p) }}
	srv := newWSTestServer(t, 2, WSOptions{}, h, 0)
	c := srv.dial(nil)

	c.send(wsPong([]byte("x")))
	c.send(wsPing(nil))
	c.send(wsText("after"))
	if f := c.mustRecv(); f.opcode != wsOpPong {
		t.Fatalf("expected the automatic pong first, got %v", f)
	}
	c.expectText("after")
}

// ─── Protocol violations ─────────────────────────────────────────────────────

func TestProtocolViolationsFailTheConnectionWith1002(t *testing.T) {
	type wire = []byte
	frame := func(f wsRawFrame) wire { return wsRawEncode(f, true) }

	cases := []struct {
		name string
		send []wire
	}{
		{"unmasked frame", []wire{wsRawEncode(wsText("x"), false)}},
		{"RSV1 with no extension", []wire{frame(wsRawFrame{fin: true, rsv1: true, opcode: wsOpText, payload: []byte("x")})}},
		{"RSV2", []wire{frame(wsRawFrame{fin: true, rsv2: true, opcode: wsOpText, payload: []byte("x")})}},
		{"RSV3", []wire{frame(wsRawFrame{fin: true, rsv3: true, opcode: wsOpText, payload: []byte("x")})}},
		{"RSV on a ping", []wire{frame(wsRawFrame{fin: true, rsv2: true, opcode: wsOpPing})}},
		{"reserved data opcode 3", []wire{frame(wsRawFrame{fin: true, opcode: 3})}},
		{"reserved data opcode 7", []wire{frame(wsRawFrame{fin: true, opcode: 7})}},
		{"reserved control opcode 11", []wire{frame(wsRawFrame{fin: true, opcode: 11})}},
		{"reserved control opcode 15", []wire{frame(wsRawFrame{fin: true, opcode: 15})}},
		{"fragmented ping", []wire{frame(wsRawFrame{fin: false, opcode: wsOpPing, payload: []byte("x")})}},
		{"fragmented close", []wire{frame(wsRawFrame{fin: false, opcode: wsOpClose})}},
		{"ping over 125 bytes", []wire{frame(wsRawFrame{fin: true, opcode: wsOpPing, payload: make([]byte, 126)})}},
		{"continuation with nothing to continue", []wire{frame(wsFrag(wsOpContinuation, true, []byte("x")))}},
		{"continuation then a text frame", []wire{frame(wsFrag(wsOpContinuation, false, []byte("x")))}},
		{"text frame inside a fragmented message", []wire{frame(wsFrag(wsOpText, false, []byte("a"))), frame(wsText("b"))}},
		{"binary frame inside a fragmented message", []wire{frame(wsFrag(wsOpText, false, []byte("a"))), frame(wsBin([]byte("b")))}},
		{"close with a one-byte payload", []wire{frame(wsRawFrame{fin: true, opcode: wsOpClose, payload: []byte{0x03}})}},
		{"close with invalid UTF-8 in the reason", []wire{frame(wsRawFrame{fin: true, opcode: wsOpClose, payload: []byte{0x03, 0xe8, 0xff, 0xfe}})}},
	}
	for _, code := range []uint16{0, 1, 999, 1004, 1005, 1006, 1015, 1016, 1100, 2000, 2999, 5000, 65535} {
		cases = append(cases, struct {
			name string
			send []wire
		}{fmt.Sprintf("close with code %d", code), []wire{frame(wsCloseFrame(code, ""))}})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := echoRecorder()
			srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
			c := srv.dial(nil)
			rec.waitConnect(t)

			for _, w := range tc.send {
				c.sendBytes(w)
			}
			c.expectClose(WsCloseProtocolError)
			finishCloseHandshake(c, WsCloseProtocolError)

			if got := rec.waitClose(t); got.code != WsCloseProtocolError {
				t.Errorf("OnClose code = %d, want 1002", got.code)
			}
		})
	}
}

// After a violation nothing further the peer sent is delivered.
func TestNothingIsDeliveredAfterAViolation(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	rec.waitConnect(t)

	var wire []byte
	wire = append(wire, wsRawEncode(wsText("before"), true)...)
	wire = append(wire, wsRawEncode(wsRawFrame{fin: true, opcode: 3}, true)...) // reserved opcode
	wire = append(wire, wsRawEncode(wsText("after"), true)...)
	c.sendBytes(wire) // all in one segment

	if m := rec.waitMessage(t); string(m.payload) != "before" {
		t.Fatalf("first message = %q", m.payload)
	}
	rec.noMessage(t, 200*time.Millisecond)
}

// ─── Closing ─────────────────────────────────────────────────────────────────

func TestClientCloseIsEchoedAndTheSocketClosed(t *testing.T) {
	valid := []uint16{1000, 1001, 1002, 1003, 1007, 1008, 1009, 1010, 1011, 3000, 3999, 4000, 4999}
	for _, code := range valid {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			rec := echoRecorder()
			srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
			c := srv.dial(nil)
			rec.waitConnect(t)

			c.send(wsCloseFrame(code, "bye"))
			if reason := c.expectClose(code); reason != "bye" {
				t.Errorf("the reason was echoed as %q", reason)
			}
			c.expectEOF(wsTestTimeout) // the server closes first

			got := rec.waitClose(t)
			if got.code != code || got.reason != "bye" {
				t.Errorf("OnClose = (%d, %q), want (%d, \"bye\")", got.code, got.reason, code)
			}
		})
	}
}

func TestCloseWithoutAPayloadIsEchoedEmpty(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)

	c.send(wsRawFrame{fin: true, opcode: wsOpClose})
	f := c.mustRecv()
	if f.opcode != wsOpClose || len(f.payload) != 0 {
		t.Fatalf("got opcode=%d payload=%v, want an empty Close", f.opcode, f.payload)
	}
	c.expectEOF(wsTestTimeout)
	if got := rec.waitClose(t); got.code != WsCloseNormalClosure {
		t.Errorf("OnClose code = %d, want 1000 for a Close with no status", got.code)
	}
}

func TestCloseReasonOfTheMaximumLengthIsAccepted(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	reason := strings.Repeat("r", 123) // 2 bytes of code + 123 = the 125-byte control limit
	c.send(wsCloseFrame(1000, reason))
	if got := c.expectClose(1000); got != reason {
		t.Errorf("reason echoed as %d bytes", len(got))
	}
}

func TestDataAfterCloseIsIgnored(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	rec.waitConnect(t)

	c.sendBytes(append(wsRawEncode(wsCloseFrame(1000, ""), true), wsRawEncode(wsText("too late"), true)...))
	c.expectClose(1000)
	rec.noMessage(t, 200*time.Millisecond)
}

func TestAbruptDisconnectIsReportedAs1006(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	rec.waitConnect(t)

	_ = c.nc.Close()
	got := rec.waitClose(t)
	if got.code != WsCloseAbnormalClosure {
		t.Errorf("OnClose code = %d, want 1006", got.code)
	}
	wsEventually(t, "the hub to empty", func() bool { return srv.hub.Count() == 0 })
}

// The server's own close: the peer reads the frame, answers, and the socket closes.
func TestServerInitiatedCloseCompletesTheHandshake(t *testing.T) {
	rec := newWSRecorder()
	rec.onMessage = func(c *WSConn, _ byte, _ []byte) { c.Close(1008, "policy") }
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)

	c.send(wsText("trigger"))
	if reason := c.expectClose(1008); reason != "policy" {
		t.Errorf("reason = %q", reason)
	}
	// The socket stays open until the peer answers: this is what lets the Close
	// frame be read at all, and it must not be torn down under a peer still sending.
	c.expectOpen(150 * time.Millisecond)
	c.send(wsCloseFrame(1008, ""))
	c.expectEOF(wsTestTimeout)

	got := rec.waitClose(t)
	if got.code != 1008 || got.reason != "policy" {
		t.Errorf("OnClose = (%d, %q): the handler asked for (1008, \"policy\") and must be told so", got.code, got.reason)
	}
}

func TestServerInitiatedCloseGivesUpOnASilentPeer(t *testing.T) {
	rec := newWSRecorder()
	rec.onMessage = func(c *WSConn, _ byte, _ []byte) { c.Close(1001, "bye") }
	srv := newWSTestServer(t, 2, WSOptions{CloseTimeout: 150 * time.Millisecond}, rec, 0)
	c := srv.dial(nil)

	c.send(wsText("trigger"))
	c.expectClose(1001)
	start := time.Now()
	c.expectEOF(wsTestTimeout) // the peer never answers; the timeout ends it
	if d := time.Since(start); d < 100*time.Millisecond {
		t.Errorf("the socket was closed after %v, before the 150ms close timeout", d)
	}
	if got := rec.waitClose(t); got.code != 1001 {
		t.Errorf("OnClose code = %d, want the 1001 the server closed with", got.code)
	}
}

// Whatever the peer sends while a close is pending is discarded; only its Close counts.
func TestDataWhileAClosingHandshakeIsPendingIsDiscarded(t *testing.T) {
	rec := newWSRecorder()
	rec.onMessage = func(c *WSConn, _ byte, p []byte) {
		if string(p) == "trigger" {
			c.Close(1000, "")
		}
	}
	srv := newWSTestServer(t, 2, WSOptions{CloseTimeout: 2 * time.Second}, rec, 0)
	c := srv.dial(nil)

	c.send(wsText("trigger"))
	rec.waitMessage(t)
	c.expectClose(1000)
	c.send(wsText("still talking"))
	c.send(wsPing([]byte("x")))
	c.expectOpen(100 * time.Millisecond) // no echo, no pong: the server has stopped listening to data
	rec.noMessage(t, 50*time.Millisecond)
	c.send(wsCloseFrame(1000, ""))
	c.expectEOF(wsTestTimeout)
}

func TestTerminateDropsTheConnectionAtOnce(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)

	conn.Terminate()
	frames := c.expectEOF(wsTestTimeout)
	for _, f := range frames {
		if f.opcode == wsOpClose {
			t.Errorf("Terminate sent a Close frame: %v", f)
		}
	}
	if got := rec.waitClose(t); got.code != WsCloseAbnormalClosure {
		t.Errorf("OnClose code = %d, want 1006", got.code)
	}
}

// A close that is waiting for an answer can be cut short.
func TestTerminateEndsAPendingClose(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{CloseTimeout: time.Minute}, rec, 0)
	c := srv.dial(nil)
	conn := rec.waitConnect(t)

	conn.Close(1000, "")
	c.expectClose(1000)
	conn.Terminate()
	c.expectEOF(wsTestTimeout) // a minute-long close timeout did not have to run out
	if got := rec.waitClose(t); got.code != 1000 {
		t.Errorf("OnClose code = %d, want the 1000 the connection was closing with", got.code)
	}
}

func TestCloseCodeAndReasonAreSanitisedBeforeTheyAreSent(t *testing.T) {
	cases := []struct {
		name       string
		code       uint16
		reason     string
		wantCode   uint16
		wantNoBody bool
		check      func(string) bool
	}{
		{"zero means no status", 0, "ignored", 0, true, nil},
		{"1005 is never sent", 1005, "ignored", 0, true, nil},
		{"1006 is not a sendable code", 1006, "x", 1002, false, nil},
		{"1015 is not a sendable code", 1015, "x", 1002, false, nil},
		{"unassigned code", 2500, "x", 1002, false, nil},
		{"reason that is not UTF-8", 1000, "\xff\xfe", 1000, false, func(r string) bool { return r == "protocol error" }},
		{"over-long reason is cut at a rune boundary", 1000, strings.Repeat("é", 100), 1000, false,
			func(r string) bool { return len(r) <= 123 && strings.Count(r, "é")*2 == len(r) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newWSRecorder()
			srv := newWSTestServer(t, 2, WSOptions{CloseTimeout: 100 * time.Millisecond}, rec, 0)
			c := srv.dial(nil)
			conn := rec.waitConnect(t)

			conn.Close(tc.code, tc.reason)
			f := c.mustRecv()
			if f.opcode != wsOpClose {
				t.Fatalf("got opcode %d, want Close", f.opcode)
			}
			if tc.wantNoBody {
				if len(f.payload) != 0 {
					t.Fatalf("payload = %v, want an empty Close frame", f.payload)
				}
				return
			}
			if len(f.payload) < 2 || uint16(f.payload[0])<<8|uint16(f.payload[1]) != tc.wantCode {
				t.Fatalf("payload = %v, want code %d", f.payload, tc.wantCode)
			}
			if tc.check != nil && !tc.check(string(f.payload[2:])) {
				t.Errorf("reason = %q", f.payload[2:])
			}
			if len(f.payload) > wsMaxControlPayload {
				t.Errorf("Close frame payload is %d bytes, over the control limit", len(f.payload))
			}
		})
	}
}

// ─── UTF-8 ───────────────────────────────────────────────────────────────────

func TestTextMustBeValidUTF8(t *testing.T) {
	bad := map[string][]byte{
		"invalid byte":              {0xff, 0xfe},
		"truncated sequence":        {0xe2, 0x82},
		"overlong NUL":              {0xc0, 0x80},
		"UTF-16 surrogate":          {0xed, 0xa0, 0x80},
		"beyond U+10FFFF":           {0xf4, 0x90, 0x80, 0x80},
		"lone continuation byte":    {0x80},
		"valid text then garbage":   []byte("fine \xc3\x28 not fine"),
		"truncated at the very end": append([]byte("ends mid-rune "), 0xf0, 0x9f, 0x98),
	}
	for name, payload := range bad {
		t.Run(name, func(t *testing.T) {
			rec := echoRecorder()
			srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
			c := srv.dial(nil)
			rec.waitConnect(t)

			c.send(wsRawFrame{fin: true, opcode: wsOpText, payload: payload})
			c.expectClose(WsCloseInvalidFramePayloadData)
			finishCloseHandshake(c, WsCloseInvalidFramePayloadData)
			rec.noMessage(t, 50*time.Millisecond)
			if got := rec.waitClose(t); got.code != WsCloseInvalidFramePayloadData {
				t.Errorf("OnClose code = %d, want 1007", got.code)
			}
		})
	}
}

func TestValidUTF8IsAcceptedWhateverItsShape(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	for _, s := range []string{"", "ascii", "héllo", "日本語のテキスト", "😀 emoji", "\U0010FFFF", "\ud7ff", "\ue000", "a\x00b"} {
		c.send(wsText(s))
		c.expectText(s)
	}
	// Binary messages are not text: any bytes go.
	c.send(wsBin([]byte{0xff, 0xfe, 0x00, 0xc0}))
	if f := c.mustRecv(); f.opcode != wsOpBinary || !bytes.Equal(f.payload, []byte{0xff, 0xfe, 0x00, 0xc0}) {
		t.Fatalf("binary echoed as %v", f)
	}
}

// A rune may be cut by a fragment boundary anywhere; the message is still valid.
func TestRuneSplitAcrossFragmentsIsAccepted(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	c := srv.dial(nil)

	for _, s := range []string{"€", "😀", "aé€😀z"} {
		b := []byte(s)
		for i := 1; i < len(b); i++ {
			c.send(wsFrag(wsOpText, false, b[:i]))
			c.send(wsFrag(wsOpContinuation, true, b[i:]))
			c.expectText(s)
		}
		// One byte per fragment.
		for i := range b {
			op := byte(wsOpContinuation)
			if i == 0 {
				op = wsOpText
			}
			c.send(wsFrag(op, i == len(b)-1, b[i:i+1]))
		}
		c.expectText(s)
	}
}

// RFC 6455 §8.1: invalid UTF-8 fails the connection. A fragment that can never be
// completed into valid UTF-8 fails it when it arrives — only the first fragment is
// sent here, so waiting for the end of the message would wait forever.
func TestInvalidUTF8InAFragmentFailsFast(t *testing.T) {
	for name, first := range map[string][]byte{
		"invalid byte first":    {0xff},
		"invalid after ASCII":   []byte("fine so far \xc0\x80"),
		"surrogate":             {0xed, 0xa0, 0x80},
		"bad continuation":      {0xe2, 0x28, 0xa1},
		"valid prefix then bad": []byte("ok \xe2\x82\x28"),
	} {
		t.Run(name, func(t *testing.T) {
			rec := echoRecorder()
			srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
			c := srv.dial(nil)
			rec.waitConnect(t)

			c.send(wsFrag(wsOpText, false, first))
			c.expectClose(WsCloseInvalidFramePayloadData)
			finishCloseHandshake(c, WsCloseInvalidFramePayloadData)
		})
	}

	// An incomplete rune at the end of the LAST fragment is not valid.
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)
	c := srv.dial(nil)
	c.send(wsFrag(wsOpText, false, []byte("abc\xe2")))
	c.send(wsFrag(wsOpContinuation, true, []byte{0x82}))
	c.expectClose(WsCloseInvalidFramePayloadData)
}

// ─── Limits ──────────────────────────────────────────────────────────────────

func TestOversizedFrameIsRefusedFromItsHeaderWith1009(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{MaxMessageSize: 1024}, rec, 0)
	c := srv.dial(nil)
	rec.waitConnect(t)

	// A header announcing 1 GiB, and none of the payload: the server must not wait
	// for, or allocate, what it has already decided to refuse.
	c.sendBytes([]byte{0x82, 0x80 | 127, 0, 0, 0, 0, 0x40, 0, 0, 0, 1, 2, 3, 4})
	c.expectClose(WsCloseMessageTooBig)
	finishCloseHandshake(c, WsCloseMessageTooBig)
	if got := rec.waitClose(t); got.code != WsCloseMessageTooBig {
		t.Errorf("OnClose code = %d, want 1009", got.code)
	}
}

func TestMessageSizeLimitIsExactAndAppliesAcrossFragments(t *testing.T) {
	const limit = 2000
	srv := newWSTestServer(t, 2, WSOptions{MaxMessageSize: limit}, wsEchoHandler(), 0)

	c := srv.dial(nil)
	c.send(wsBin(make([]byte, limit))) // exactly the limit is fine
	if f := c.mustRecv(); len(f.payload) != limit {
		t.Fatalf("a message of exactly %d bytes was echoed as %d", limit, len(f.payload))
	}
	c.send(wsBin(make([]byte, limit+1)))
	c.expectClose(WsCloseMessageTooBig)

	// Fragments each under the limit whose total is over it.
	c2 := srv.dial(nil)
	c2.send(wsFrag(wsOpBinary, false, make([]byte, 1200)))
	c2.send(wsFrag(wsOpContinuation, true, make([]byte, 1200)))
	c2.expectClose(WsCloseMessageTooBig)

	// And a total that exactly reaches it.
	c3 := srv.dial(nil)
	c3.send(wsFrag(wsOpBinary, false, make([]byte, 1000)))
	c3.send(wsFrag(wsOpContinuation, true, make([]byte, 1000)))
	if f := c3.mustRecv(); len(f.payload) != limit {
		t.Fatalf("fragments totalling exactly the limit were echoed as %d bytes", len(f.payload))
	}
}

func TestDefaultMessageLimitIsFourMiB(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, newWSRecorder(), 0)
	c := srv.dial(nil)
	// Announce 4 MiB + 1: refused from the header.
	c.sendBytes([]byte{0x82, 0x80 | 127, 0, 0, 0, 0, 0, 0x40, 0, 0x01, 1, 2, 3, 4})
	c.expectClose(WsCloseMessageTooBig)
}

// ─── Order of events ─────────────────────────────────────────────────────────

// OnConnect is the first thing a handler hears, even when it is slow and the peer
// speaks the moment the 101 arrives. With one worker everything is serialised and the
// bug cannot show; with several, a message used to run on another worker while
// OnConnect was still going.
func TestOnConnectCompletesBeforeTheFirstMessage(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d workers", workers), func(t *testing.T) {
			var mu sync.Mutex
			var order []string
			note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
			done := newWSSignal()

			h := &WSHandlerFunc{
				Connect: func(c *WSConn) {
					note("connect:start")
					time.Sleep(150 * time.Millisecond)
					note("connect:end")
				},
				Message: func(c *WSConn, op byte, p []byte) {
					note("message:" + string(p))
					if string(p) == "second" {
						done.fire()
					}
				},
			}
			srv := newWSTestServer(t, workers, WSOptions{}, h, 0)
			c := srv.dial(nil)
			c.send(wsText("first"))
			c.send(wsText("second"))
			done.wait(t, "both messages")

			mu.Lock()
			defer mu.Unlock()
			want := []string{"connect:start", "connect:end", "message:first", "message:second"}
			if strings.Join(order, ",") != strings.Join(want, ",") {
				t.Fatalf("order = %v, want %v", order, want)
			}
		})
	}
}

// Whatever OnConnect sends must come after the 101, so it is the first frame the
// peer reads.
func TestWhatOnConnectSendsFollowsTheHandshake(t *testing.T) {
	h := &WSHandlerFunc{Connect: func(c *WSConn) { _ = c.SendText("welcome") }}
	srv := newWSTestServer(t, 4, WSOptions{}, h, 0)
	for i := 0; i < 10; i++ {
		c := srv.dial(nil)
		c.expectText("welcome")
	}
}

func TestOnConnectThenOnCloseWhenThePeerHangsUpAtOnce(t *testing.T) {
	var mu sync.Mutex
	var order []string
	done := newWSSignal()
	h := &WSHandlerFunc{
		Connect: func(c *WSConn) { mu.Lock(); order = append(order, "connect"); mu.Unlock() },
		Close: func(c *WSConn, code uint16, r string) {
			mu.Lock()
			order = append(order, "close")
			mu.Unlock()
			done.fire()
		},
	}
	srv := newWSTestServer(t, 4, WSOptions{}, h, 0)
	for i := 0; i < 5; i++ {
		c := srv.dial(nil)
		_ = c.nc.Close()
	}
	wsEventually(t, "five connect/close pairs", func() bool { mu.Lock(); defer mu.Unlock(); return len(order) == 10 })
	mu.Lock()
	defer mu.Unlock()
	open := 0
	for _, e := range order {
		if e == "connect" {
			open++
		} else if open--; open < 0 {
			t.Fatalf("OnClose ran before the matching OnConnect: %v", order)
		}
	}
}

func TestHubCountFollowsTheConnections(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{}, rec, 0)

	var clients []*wsRaw
	for i := 0; i < 5; i++ {
		clients = append(clients, srv.dial(nil))
		rec.waitConnect(t)
	}
	if got := srv.hub.Count(); got != 5 {
		t.Fatalf("Count = %d, want 5", got)
	}
	for _, c := range clients {
		c.send(wsCloseFrame(1000, ""))
		c.expectClose(1000)
	}
	wsEventually(t, "the hub to empty", func() bool { return srv.hub.Count() == 0 })
	time.Sleep(50 * time.Millisecond)
	if got := srv.hub.Count(); got != 0 {
		t.Fatalf("Count = %d after every client closed, want 0 (and never negative)", got)
	}
}

func TestHubUnregisterIsIdempotent(t *testing.T) {
	h := newWSHub(nil)
	wc := &WSConn{}
	h.register(wc)
	h.register(wc) // a second registration of the same connection is not a second client
	if h.Count() != 1 {
		t.Fatalf("Count = %d after registering one connection twice", h.Count())
	}
	h.unregister(wc)
	h.unregister(wc)
	if h.Count() != 0 {
		t.Fatalf("Count = %d after unregistering twice, want 0", h.Count())
	}
}

// A finished connection's registry entry stays until its socket closes. The close is
// queued behind the frames still waiting to be written, so for a moment more bytes
// can arrive; with the entry gone they would be handed to the HTTP parser and
// answered with a 400 on a WebSocket connection. With it present they reach the
// WebSocket path, which discards them.
func TestRegistryEntryOutlivesCleanupUntilTheSocketCloses(t *testing.T) {
	app := New(NewRouter(), NewEventLoopWorkerPool(1))
	app.initWS()

	h := &WSHandlerFunc{}
	wc := &WSConn{conn: wsNopConn{}, hub: app.wsHub}
	st := &wsConnState{s: app, fd: 7, wc: wc, route: newWSRoute(h, WSOptions{}), maxPayload: wsMaxPayloadDefault}
	st.dispatch = &wsDispatchQueue{wc: wc, st: st, handler: h}
	wc.state = st
	app.wsConns.Store(7, st)
	app.wsCount.Add(1)
	app.wsHub.register(wc)

	app.cleanupWS(7, wc, st, 1000, "")
	app.cleanupWS(7, wc, st, 1006, "a second path to the same place")

	if _, ok := app.isWSConn(7); !ok {
		t.Fatal("the entry was removed before the socket closed: late bytes would be parsed as HTTP")
	}
	if !st.finished.Load() {
		t.Error("the connection is not marked finished, so late bytes would be processed")
	}
	if got := app.wsHub.Count(); got != 0 {
		t.Errorf("hub Count = %d, want 0: the hub must forget the connection at once", got)
	}

	app.dropWSConn(7, st)
	app.dropWSConn(7, st) // idempotent
	if _, ok := app.isWSConn(7); ok {
		t.Error("the entry survived dropWSConn")
	}
	if got := app.wsCount.Load(); got != 0 {
		t.Errorf("wsCount = %d after the connection closed, want 0 (and never negative)", got)
	}

	// An entry for another connection that reuses the descriptor number is not removed
	// by a late call about the old one.
	other := &wsConnState{fd: 7}
	app.wsConns.Store(7, other)
	app.wsCount.Add(1)
	app.dropWSConn(7, st)
	if v, ok := app.wsConns.Load(7); !ok || v != other {
		t.Error("a late dropWSConn removed the entry of a different connection")
	}
}
