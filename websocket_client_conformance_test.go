package breeze

// websocket_client_conformance_test.go — DialWS against scripted peers.
//
// The peer here is a few lines of Go that completes the opening handshake by hand
// and then sends exactly the frames a test wants, so the client's reaction to bytes
// no healthy server sends can be checked: a text message that is not UTF-8, a
// reserved bit, a compressed message that does not inflate.

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// wsFakePeer is the server half of one connection, handshake done.
type wsFakePeer struct {
	t   *testing.T
	nc  net.Conn
	br  *bufio.Reader
	req map[string]string // request headers, lower-cased
}

// wsFakeServer listens for one connection, answers its upgrade request (adding
// extra response headers, each a "Name: value" line), and hands the connection to
// script. It returns the ws:// URL to dial.
func wsFakeServer(t *testing.T, extra []string, script func(p *wsFakePeer)) string {
	t.Helper()
	port := wsTestPort(t)
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		defer nc.Close()
		_ = nc.SetDeadline(time.Now().Add(2 * wsTestTimeout))
		p := &wsFakePeer{t: t, nc: nc, br: bufio.NewReader(nc), req: map[string]string{}}

		if _, err := p.br.ReadString('\n'); err != nil {
			return
		}
		for {
			l, err := p.br.ReadString('\n')
			if err != nil {
				return
			}
			l = strings.TrimRight(l, "\r\n")
			if l == "" {
				break
			}
			if i := strings.IndexByte(l, ':'); i > 0 {
				p.req[strings.ToLower(l[:i])] = strings.TrimSpace(l[i+1:])
			}
		}
		resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + wsAcceptKey(p.req["sec-websocket-key"]) + "\r\n"
		for _, h := range extra {
			resp += h + "\r\n"
		}
		if _, err := nc.Write([]byte(resp + "\r\n")); err != nil {
			return
		}
		if script != nil {
			script(p)
		}
	}()
	return "ws://127.0.0.1:" + strconv.Itoa(port) + "/"
}

// send writes a server frame (never masked).
func (p *wsFakePeer) send(f wsRawFrame) { _, _ = p.nc.Write(wsRawEncode(f, false)) }

// sendBytes writes raw bytes.
func (p *wsFakePeer) sendBytes(b []byte) { _, _ = p.nc.Write(b) }

// recv reads one client frame, which must be masked.
func (p *wsFakePeer) recv() (wsRawFrame, error) {
	_ = p.nc.SetReadDeadline(time.Now().Add(wsTestTimeout))
	var h [2]byte
	if _, err := io.ReadFull(p.br, h[:]); err != nil {
		return wsRawFrame{}, err
	}
	f := wsRawFrame{fin: h[0]&0x80 != 0, rsv1: h[0]&0x40 != 0, opcode: h[0] & 0x0f}
	if h[1]&0x80 == 0 {
		return f, errors.New("the client sent an unmasked frame")
	}
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var e [2]byte
		if _, err := io.ReadFull(p.br, e[:]); err != nil {
			return f, err
		}
		n = uint64(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		if _, err := io.ReadFull(p.br, e[:]); err != nil {
			return f, err
		}
		n = binary.BigEndian.Uint64(e[:])
	}
	var key [4]byte
	if _, err := io.ReadFull(p.br, key[:]); err != nil {
		return f, err
	}
	f.payload = make([]byte, n)
	if _, err := io.ReadFull(p.br, f.payload); err != nil {
		return f, err
	}
	for i := range f.payload {
		f.payload[i] ^= key[i&3]
	}
	return f, nil
}

// closeCode reads client frames until a Close and returns its status code.
func (p *wsFakePeer) closeCode() (uint16, error) {
	for {
		f, err := p.recv()
		if err != nil {
			return 0, err
		}
		if f.opcode == wsOpClose {
			if len(f.payload) < 2 {
				return 0, nil
			}
			return binary.BigEndian.Uint16(f.payload), nil
		}
	}
}

// dialWithClose dials url and returns the connection and a channel of OnClose codes.
func dialWithClose(t *testing.T, url string, cfg WSClientConfig) (*WSConn, chan uint16) {
	t.Helper()
	conn, err := DialWS(url, cfg)
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	t.Cleanup(func() { conn.Close(WsCloseNormalClosure, "") })
	closed := make(chan uint16, 1)
	conn.OnClose(func(code uint16, _ string) { closed <- code })
	return conn, closed
}

func waitCode(t *testing.T, ch chan uint16, what string) uint16 {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(wsTestTimeout):
		t.Fatalf("timed out waiting for %s", what)
		return 0
	}
}

// ─── Violations by the peer ──────────────────────────────────────────────────

func TestClientFailsTheConnectionOnWhatAServerMustNotSend(t *testing.T) {
	enc := func(f wsRawFrame) []byte { return wsRawEncode(f, false) }
	cases := []struct {
		name string
		send [][]byte
		cfg  WSClientConfig
		want uint16
	}{
		{"text that is not UTF-8", [][]byte{enc(wsRawFrame{fin: true, opcode: wsOpText, payload: []byte{0xff, 0xfe}})}, WSClientConfig{}, 1007},
		{"first fragment that can never be valid UTF-8", [][]byte{enc(wsFrag(wsOpText, false, []byte("ok \xc0\x80")))}, WSClientConfig{}, 1007},
		{"text whose last fragment ends mid-rune", [][]byte{enc(wsFrag(wsOpText, false, []byte("a\xe2"))), enc(wsFrag(wsOpContinuation, true, []byte{0x82}))}, WSClientConfig{}, 1007},
		{"RSV1 without compression", [][]byte{enc(wsRawFrame{fin: true, rsv1: true, opcode: wsOpText, payload: []byte("x")})}, WSClientConfig{}, 1002},
		{"RSV2", [][]byte{enc(wsRawFrame{fin: true, rsv2: true, opcode: wsOpText, payload: []byte("x")})}, WSClientConfig{}, 1002},
		{"reserved opcode", [][]byte{enc(wsRawFrame{fin: true, opcode: 3})}, WSClientConfig{}, 1002},
		{"fragmented ping", [][]byte{enc(wsRawFrame{fin: false, opcode: wsOpPing})}, WSClientConfig{}, 1002},
		{"oversized ping", [][]byte{enc(wsRawFrame{fin: true, opcode: wsOpPing, payload: make([]byte, 126)})}, WSClientConfig{}, 1002},
		{"continuation with nothing to continue", [][]byte{enc(wsFrag(wsOpContinuation, true, []byte("x")))}, WSClientConfig{}, 1002},
		{"data frame inside a fragmented message", [][]byte{enc(wsFrag(wsOpText, false, []byte("a"))), enc(wsText("b"))}, WSClientConfig{}, 1002},
		{"close with a one-byte payload", [][]byte{enc(wsRawFrame{fin: true, opcode: wsOpClose, payload: []byte{3}})}, WSClientConfig{}, 1002},
		{"close with a code that may not be sent", [][]byte{enc(wsCloseFrame(1005, ""))}, WSClientConfig{}, 1002},
		{"close with a reason that is not UTF-8", [][]byte{enc(wsRawFrame{fin: true, opcode: wsOpClose, payload: []byte{0x03, 0xe8, 0xff}})}, WSClientConfig{}, 1002},
		{"frame over the limit", [][]byte{enc(wsBin(make([]byte, 2000)))}, WSClientConfig{MaxPayload: 1000}, 1009},
		{"fragments over the limit in total", [][]byte{enc(wsFrag(wsOpBinary, false, make([]byte, 800))), enc(wsFrag(wsOpContinuation, true, make([]byte, 800)))}, WSClientConfig{MaxPayload: 1000}, 1009},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got uint16
			var gotErr error
			var wg sync.WaitGroup
			wg.Add(1)
			url := wsFakeServer(t, nil, func(p *wsFakePeer) {
				defer wg.Done()
				for _, b := range tc.send {
					p.sendBytes(b)
				}
				got, gotErr = p.closeCode()
			})
			conn, closed := dialWithClose(t, url, tc.cfg)
			conn.OnMessage(func(op byte, payload []byte) {
				t.Errorf("a message was delivered: %q", payload)
			})

			if code := waitCode(t, closed, "OnClose"); code != tc.want {
				t.Errorf("OnClose code = %d, want %d", code, tc.want)
			}
			wg.Wait()
			if gotErr != nil || got != tc.want {
				t.Errorf("the peer saw Close code %d (err %v), want %d: a failed connection must say so on the wire", got, gotErr, tc.want)
			}
		})
	}
}

func TestClientAcceptsARuneSplitAcrossFragments(t *testing.T) {
	url := wsFakeServer(t, nil, func(p *wsFakePeer) {
		b := []byte("a😀z")
		for i := range b {
			op := byte(wsOpContinuation)
			if i == 0 {
				op = wsOpText
			}
			p.send(wsFrag(op, i == len(b)-1, b[i:i+1]))
		}
		_, _ = p.closeCode()
	})
	conn, _ := dialWithClose(t, url, WSClientConfig{})
	op, payload, err := conn.Recv()
	if err != nil || op != wsOpText || string(payload) != "a😀z" {
		t.Fatalf("Recv = (%d, %q, %v)", op, payload, err)
	}
}

// The client's own regression: a fragmented message must not leave it believing
// another is open.
func TestClientReceivesMessagesAfterAFragmentedOne(t *testing.T) {
	url := wsFakeServer(t, nil, func(p *wsFakePeer) {
		p.send(wsFrag(wsOpText, false, []byte("ab")))
		p.send(wsFrag(wsOpContinuation, true, []byte("cd")))
		p.send(wsText("next"))
		p.send(wsFrag(wsOpBinary, false, []byte{1}))
		p.send(wsFrag(wsOpContinuation, true, []byte{2}))
		p.send(wsText("last"))
		_, _ = p.closeCode()
	})
	conn, _ := dialWithClose(t, url, WSClientConfig{})
	for _, want := range []string{"abcd", "next", "\x01\x02", "last"} {
		_, payload, err := conn.Recv()
		if err != nil || string(payload) != want {
			t.Fatalf("Recv = (%q, %v), want %q", payload, err, want)
		}
	}
}

func TestClientEchoesAValidCloseAndReportsIt(t *testing.T) {
	echoed := make(chan wsRawFrame, 1)
	url := wsFakeServer(t, nil, func(p *wsFakePeer) {
		p.send(wsCloseFrame(4001, "going away now"))
		f, _ := p.recv()
		echoed <- f
	})
	conn, err := DialWS(url, WSClientConfig{})
	if err != nil {
		t.Fatal(err)
	}
	type closeInfo struct {
		code   uint16
		reason string
	}
	got := make(chan closeInfo, 1)
	conn.OnClose(func(code uint16, reason string) { got <- closeInfo{code, reason} })

	select {
	case f := <-echoed:
		if f.opcode != wsOpClose || binary.BigEndian.Uint16(f.payload) != 4001 || string(f.payload[2:]) != "going away now" {
			t.Errorf("the Close was echoed as %+v", f)
		}
	case <-time.After(wsTestTimeout):
		t.Fatal("no echo")
	}
	if ci := <-got; ci.code != 4001 || ci.reason != "going away now" {
		t.Errorf("OnClose = %+v", ci)
	}
}

// ─── The opening handshake ───────────────────────────────────────────────────

func TestClientRefusesAnExtensionItDidNotOffer(t *testing.T) {
	url := wsFakeServer(t, []string{"Sec-WebSocket-Extensions: permessage-deflate; server_no_context_takeover"}, nil)
	_, err := DialWS(url, WSClientConfig{}) // compression was not offered
	if !errors.Is(err, ErrWSHandshakeFailed) {
		t.Fatalf("err = %v, want ErrWSHandshakeFailed", err)
	}
}

func TestClientRefusesCompressionItCannotUse(t *testing.T) {
	for name, hdr := range map[string]string{
		"no server_no_context_takeover":  "Sec-WebSocket-Extensions: permessage-deflate",
		"an unoffered window parameter":  "Sec-WebSocket-Extensions: permessage-deflate; server_no_context_takeover; server_max_window_bits=10",
		"a different extension entirely": "Sec-WebSocket-Extensions: x-other",
	} {
		t.Run(name, func(t *testing.T) {
			url := wsFakeServer(t, []string{hdr}, nil)
			if _, err := DialWS(url, WSClientConfig{EnableCompression: true}); !errors.Is(err, ErrWSHandshakeFailed) {
				t.Fatalf("err = %v, want ErrWSHandshakeFailed", err)
			}
		})
	}
}

// A response header repeated on two lines is one list; keeping only the last line
// would hide the first.
func TestClientJoinsRepeatedResponseHeaders(t *testing.T) {
	url := wsFakeServer(t, []string{
		"Sec-WebSocket-Extensions: permessage-deflate; server_no_context_takeover",
		"Sec-WebSocket-Extensions: x-hidden",
	}, nil)
	if _, err := DialWS(url, WSClientConfig{EnableCompression: true}); !errors.Is(err, ErrWSHandshakeFailed) {
		t.Fatalf("err = %v: the second Sec-WebSocket-Extensions line was ignored", err)
	}
}

func TestClientOffersCompressionOnlyWhenAsked(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	for _, enable := range []bool{false, true} {
		var wg sync.WaitGroup
		wg.Add(1)
		url := wsFakeServer(t, nil, func(p *wsFakePeer) {
			mu.Lock()
			seen = append(seen, p.req["sec-websocket-extensions"])
			mu.Unlock()
			wg.Done()
			_, _ = p.recv()
		})
		conn, err := DialWS(url, WSClientConfig{EnableCompression: enable})
		if err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		conn.Close(1000, "")
	}
	if seen[0] != "" {
		t.Errorf("compression was offered without being asked for: %q", seen[0])
	}
	if !strings.HasPrefix(seen[1], "permessage-deflate") || !strings.Contains(seen[1], "server_no_context_takeover") {
		t.Errorf("the offer was %q", seen[1])
	}
}

// ─── Compressed messages from a peer ─────────────────────────────────────────

const wsFakeDeflateHeader = "Sec-WebSocket-Extensions: permessage-deflate; server_no_context_takeover; client_no_context_takeover"

func TestClientInflatesCompressedMessages(t *testing.T) {
	msg := compressible(20000)
	packed := wsTestDeflate(t, msg)
	url := wsFakeServer(t, []string{wsFakeDeflateHeader}, func(p *wsFakePeer) {
		p.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpText, payload: packed})
		// Fragmented, with RSV1 on the first frame only.
		third := len(packed) / 3
		p.send(wsRawFrame{fin: false, rsv1: true, opcode: wsOpBinary, payload: packed[:third]})
		p.send(wsFrag(wsOpContinuation, false, packed[third:2*third]))
		p.send(wsFrag(wsOpContinuation, true, packed[2*third:]))
		p.send(wsText("plain")) // a message need not be compressed
		_, _ = p.closeCode()
	})
	conn, _ := dialWithClose(t, url, WSClientConfig{EnableCompression: true})
	if conn.deflate == nil {
		t.Fatal("compression was not negotiated")
	}
	for i, want := range [][]byte{msg, msg, []byte("plain")} {
		_, got, err := conn.Recv()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("message %d: %d bytes, err %v", i, len(got), err)
		}
	}
}

func TestClientCompressesWhatItSends(t *testing.T) {
	msg := compressible(30000)
	type seen struct {
		f   wsRawFrame
		err error
	}
	got := make(chan seen, 1)
	url := wsFakeServer(t, []string{wsFakeDeflateHeader}, func(p *wsFakePeer) {
		f, err := p.recv()
		got <- seen{f, err}
		_, _ = p.closeCode()
	})
	conn, _ := dialWithClose(t, url, WSClientConfig{EnableCompression: true})
	if err := conn.Send(wsOpText, msg); err != nil {
		t.Fatal(err)
	}
	s := <-got
	if s.err != nil || !s.f.rsv1 || s.f.opcode != wsOpText {
		t.Fatalf("frame = %+v, err %v: a compressible message should leave compressed", s.f, s.err)
	}
	if len(s.f.payload) >= len(msg)/4 {
		t.Errorf("compressed to %d of %d bytes", len(s.f.payload), len(msg))
	}
	if !bytes.Equal(wsTestInflate(t, s.f.payload), msg) {
		t.Error("the compressed message does not inflate to what was sent")
	}
}

func TestClientFailsOnBadCompressedData(t *testing.T) {
	cases := map[string]struct {
		frame wsRawFrame
		want  uint16
	}{
		"corrupt":                {wsRawFrame{fin: true, rsv1: true, opcode: wsOpBinary, payload: []byte{0xde, 0xad, 0xbe, 0xef}}, 1007},
		"not UTF-8":              {wsRawFrame{fin: true, rsv1: true, opcode: wsOpText, payload: wsTestDeflate(t, []byte{0xff, 0xfe})}, 1007},
		"a zip bomb":             {wsRawFrame{fin: true, rsv1: true, opcode: wsOpBinary, payload: wsTestDeflate(t, make([]byte, 32<<20))}, 1009},
		"RSV1 on a continuation": {wsRawFrame{fin: true, rsv1: true, opcode: wsOpContinuation, payload: []byte{0}}, 1002},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			url := wsFakeServer(t, []string{wsFakeDeflateHeader}, func(p *wsFakePeer) {
				if name == "RSV1 on a continuation" {
					p.send(wsFrag(wsOpText, false, []byte("a")))
				}
				p.send(tc.frame)
				_, _ = p.closeCode()
			})
			_, closed := dialWithClose(t, url, WSClientConfig{EnableCompression: true, MaxPayload: 1 << 20})
			if code := waitCode(t, closed, "OnClose"); code != tc.want {
				t.Errorf("OnClose code = %d, want %d", code, tc.want)
			}
		})
	}
}

// ─── What reaches the server is well formed ──────────────────────────────────

func TestClientFramesAreMaskedWithFreshKeys(t *testing.T) {
	keys := make(chan [4]byte, 8)
	url := wsFakeServer(t, nil, func(p *wsFakePeer) {
		for i := 0; i < 5; i++ {
			// Read the raw header to see the key itself.
			var h [2]byte
			if _, err := io.ReadFull(p.br, h[:]); err != nil {
				return
			}
			n := int(h[1] & 0x7f)
			var key [4]byte
			if _, err := io.ReadFull(p.br, key[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, p.br, int64(n)); err != nil {
				return
			}
			if h[1]&0x80 == 0 {
				key = [4]byte{}
			}
			keys <- key
		}
	})
	conn, _ := dialWithClose(t, url, WSClientConfig{})
	for i := 0; i < 5; i++ {
		_ = conn.SendText(fmt.Sprint("m", i))
	}
	seen := map[[4]byte]bool{}
	for i := 0; i < 5; i++ {
		select {
		case k := <-keys:
			if k == ([4]byte{}) {
				t.Fatal("the client sent an unmasked frame")
			}
			seen[k] = true
		case <-time.After(wsTestTimeout):
			t.Fatal("timed out")
		}
	}
	if len(seen) < 4 {
		t.Errorf("only %d distinct masking keys in 5 frames", len(seen))
	}
}
