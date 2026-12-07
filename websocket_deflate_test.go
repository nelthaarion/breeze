package breeze

// websocket_deflate_test.go — permessage-deflate (RFC 7692) end to end: negotiation
// in the handshake, compressed messages in both directions, fragmentation, the
// limits that keep a compressed message from being a weapon, and the sharing that
// makes a compressed broadcast cost one compression.
//
// The raw client compresses and inflates with compress/flate directly, so what the
// server sends is judged by an implementation that is not its own.

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

// the offer a browser makes
const wsBrowserOffer = "permessage-deflate; client_max_window_bits"

// compressible is a message that deflates well.
func compressible(n int) []byte {
	return bytes.Repeat([]byte(`{"event":"price","symbol":"BRZ","value":42.5},`), n/44+1)[:n]
}

func compressedText(t *testing.T, payload []byte) wsRawFrame {
	return wsRawFrame{fin: true, rsv1: true, opcode: wsOpText, payload: wsTestDeflate(t, payload)}
}

// ─── Negotiation ─────────────────────────────────────────────────────────────

func TestCompressionIsOfferedOnlyWhereEnabledAndRequested(t *testing.T) {
	const want = "permessage-deflate; server_no_context_takeover; client_no_context_takeover"

	t.Run("enabled and offered", func(t *testing.T) {
		srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, wsEchoHandler(), 0)
		c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
		if got := c.Header["sec-websocket-extensions"]; got != want {
			t.Fatalf("Sec-WebSocket-Extensions = %q, want %q", got, want)
		}
	})
	t.Run("enabled but not offered", func(t *testing.T) {
		srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, wsEchoHandler(), 0)
		c := srv.dial(nil)
		if got := c.Header["sec-websocket-extensions"]; got != "" {
			t.Fatalf("compression was accepted although the client did not offer it: %q", got)
		}
		c.send(wsText(string(compressible(2000))))
		if f := c.mustRecv(); f.rsv1 {
			t.Fatal("a message was compressed for a client that never negotiated compression")
		}
	})
	t.Run("offered but not enabled", func(t *testing.T) {
		srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
		c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
		if got := c.Header["sec-websocket-extensions"]; got != "" {
			t.Fatalf("compression was accepted by an endpoint that did not enable it: %q", got)
		}
	})
	t.Run("an offer that cannot be honoured is declined", func(t *testing.T) {
		srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, wsEchoHandler(), 0)
		c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": "permessage-deflate; server_max_window_bits=9"})
		if got := c.Header["sec-websocket-extensions"]; got != "" {
			t.Fatalf("accepted server_max_window_bits=9, which compress/flate cannot do: %q", got)
		}
		// The connection is still good, just uncompressed.
		c.send(wsText("plain"))
		c.expectText("plain")
	})
	t.Run("a later offer is used when the first is declined", func(t *testing.T) {
		srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, wsEchoHandler(), 0)
		c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": "permessage-deflate; server_max_window_bits=9, permessage-deflate"})
		if got := c.Header["sec-websocket-extensions"]; got != want {
			t.Fatalf("Sec-WebSocket-Extensions = %q, want %q", got, want)
		}
	})
}

// ─── Messages ────────────────────────────────────────────────────────────────

func TestCompressedMessagesRoundTrip(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, rec, 0)
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
	rec.waitConnect(t)

	for _, n := range []int{1, 100, 1000, 70000, 600000} {
		msg := compressible(n)
		c.send(compressedText(t, msg))

		if got := rec.waitMessage(t); got.opcode != wsOpText || !bytes.Equal(got.payload, msg) {
			t.Fatalf("n=%d: the handler received %d bytes, not the inflated message", n, len(got.payload))
		}
		f := c.mustRecv()
		if f.opcode != wsOpText || !f.fin {
			t.Fatalf("n=%d: reply opcode=%d fin=%v", n, f.opcode, f.fin)
		}
		// Below about 150 bytes this sample does not shrink, and a reply that would
		// not get smaller is sent plain; from there up it must be compressed.
		if n >= 200 && !f.rsv1 {
			t.Errorf("n=%d: a compressible reply was sent uncompressed", n)
		}
		body := f.payload
		if f.rsv1 {
			if len(f.payload) >= n {
				t.Errorf("n=%d: the \"compressed\" reply is %d bytes, not smaller", n, len(f.payload))
			}
			body = wsTestInflate(t, f.payload)
		}
		if !bytes.Equal(body, msg) {
			t.Fatalf("n=%d: the reply does not match", n)
		}
	}

	// Binary too.
	bin := compressible(5000)
	c.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpBinary, payload: wsTestDeflate(t, bin)})
	if got := rec.waitMessage(t); got.opcode != wsOpBinary || !bytes.Equal(got.payload, bin) {
		t.Fatal("a compressed binary message was not inflated")
	}
	if f := c.mustRecv(); f.opcode != wsOpBinary || !f.rsv1 || !bytes.Equal(wsTestInflate(t, f.payload), bin) {
		t.Fatalf("binary reply: %+v", f)
	}
}

// Compression is optional per message: a connection that negotiated it still sends and
// receives plain messages.
func TestCompressionNegotiatedMessagesMayStillBePlain(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true, CompressionThreshold: 500}, wsEchoHandler(), 0)
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})

	c.send(wsText("an uncompressed message"))
	if f := c.mustRecv(); f.rsv1 || string(f.payload) != "an uncompressed message" {
		t.Fatalf("below the threshold the reply must be plain: %+v", f)
	}

	// At or above the threshold, compressed.
	big := compressible(600)
	c.send(wsText(string(big)))
	if f := c.mustRecv(); !f.rsv1 || !bytes.Equal(wsTestInflate(t, f.payload), big) {
		t.Fatalf("above the threshold the reply should be compressed: rsv1=%v", f.rsv1)
	}

	// Incompressible data is not sent compressed even above the threshold.
	random := make([]byte, 2000)
	for i := range random {
		random[i] = byte(i*131 + i>>3*17 + i*i)
	}
	c.send(wsBin(random))
	if f := c.mustRecv(); f.rsv1 && len(f.payload) >= len(random) {
		t.Fatalf("incompressible data was sent compressed and larger: %d -> %d", len(random), len(f.payload))
	}
}

func TestEmptyCompressedMessage(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, rec, 0)
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})

	// §7.2.3.6: an empty message is compressed to the single octet 0x00.
	c.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpText, payload: []byte{0x00}})
	if got := rec.waitMessage(t); len(got.payload) != 0 {
		t.Fatalf("handler got %q, want an empty message", got.payload)
	}
	if f := c.mustRecv(); len(f.payload) != 0 || f.rsv1 {
		t.Fatalf("empty reply = %+v, want an empty uncompressed frame", f)
	}
}

func TestCompressedMessageMayBeFragmented(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, rec, 0)
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})

	msg := compressible(30000)
	packed := wsTestDeflate(t, msg)
	third := len(packed) / 3
	// RSV1 is set on the first frame only (RFC 7692 §6.1).
	c.send(wsRawFrame{fin: false, rsv1: true, opcode: wsOpText, payload: packed[:third]})
	c.send(wsFrag(wsOpContinuation, false, packed[third:2*third]))
	c.send(wsFrag(wsOpContinuation, true, packed[2*third:]))

	if got := rec.waitMessage(t); !bytes.Equal(got.payload, msg) {
		t.Fatalf("handler got %d bytes of a %d byte message", len(got.payload), len(msg))
	}
	c.mustRecv()

	// And the next message, compressed or not, is not confused by it.
	c.send(wsText("next"))
	rec.waitMessage(t)
}

func TestCompressedFragmentWithRSV1OnAContinuationIsAViolation(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, wsEchoHandler(), 0)
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})

	packed := wsTestDeflate(t, compressible(1000))
	c.send(wsRawFrame{fin: false, rsv1: true, opcode: wsOpText, payload: packed[:10]})
	c.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpContinuation, payload: packed[10:]})
	c.expectClose(WsCloseProtocolError)
}

func TestRSV1OnAControlFrameIsAViolationEvenWithCompression(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, wsEchoHandler(), 0)
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})

	c.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpPing})
	c.expectClose(WsCloseProtocolError)
}

// ─── What compression must not allow ─────────────────────────────────────────

// A few kilobytes of deflate that expand to gigabytes. The frame itself is tiny and
// well under the limit; it is the inflated size that has to be refused, before it is
// built.
func TestDecompressionBombIsRefusedWith1009(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true, MaxMessageSize: 1 << 20}, rec, 0)
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
	rec.waitConnect(t)

	bomb := wsTestDeflate(t, make([]byte, 64<<20)) // 64 MiB of zeros
	if len(bomb) > 1<<20 {
		t.Fatalf("test premise broken: the bomb is %d bytes on the wire, over the frame limit", len(bomb))
	}
	c.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpBinary, payload: bomb})

	c.expectClose(WsCloseMessageTooBig)
	finishCloseHandshake(c, WsCloseMessageTooBig)
	rec.noMessage(t, 50*time.Millisecond)
	if got := rec.waitClose(t); got.code != WsCloseMessageTooBig {
		t.Errorf("OnClose code = %d, want 1009", got.code)
	}
}

func TestCorruptCompressedDataFailsWith1007(t *testing.T) {
	for name, payload := range map[string][]byte{
		"garbage":   {0xde, 0xad, 0xbe, 0xef, 0x12, 0x34},
		"truncated": wsTestDeflate(t, compressible(5000))[:20],
		"bad block": {0x07},
	} {
		t.Run(name, func(t *testing.T) {
			rec := echoRecorder()
			srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, rec, 0)
			c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
			rec.waitConnect(t)

			c.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpBinary, payload: payload})
			c.expectClose(WsCloseInvalidFramePayloadData)
			rec.noMessage(t, 50*time.Millisecond)
		})
	}
}

func TestCompressedTextIsCheckedForUTF8AfterInflating(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, rec, 0)
	invalid := []byte{'o', 'k', ' ', 0xff, 0xfe}

	// As binary it is just bytes.
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
	c.send(wsRawFrame{fin: true, rsv1: true, opcode: wsOpBinary, payload: wsTestDeflate(t, invalid)})
	if got := rec.waitMessage(t); !bytes.Equal(got.payload, invalid) {
		t.Fatalf("binary: %q", got.payload)
	}

	// As text it is a violation: the check cannot be skipped by compressing the message.
	c2 := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
	c2.send(compressedText(t, invalid))
	c2.expectClose(WsCloseInvalidFramePayloadData)
	rec.noMessage(t, 50*time.Millisecond)
}

// Messages after a failed one are not delivered, though they were already queued.
func TestNothingIsDeliveredAfterACompressedMessageFails(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 4, WSOptions{EnableCompression: true}, rec, 0)
	c := srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer})
	rec.waitConnect(t)

	var burst []byte
	burst = append(burst, wsRawEncode(wsText("good"), true)...)
	burst = append(burst, wsRawEncode(wsRawFrame{fin: true, rsv1: true, opcode: wsOpText, payload: []byte{0xde, 0xad}}, true)...)
	burst = append(burst, wsRawEncode(wsText("must not arrive"), true)...)
	c.sendBytes(burst)

	if got := rec.waitMessage(t); string(got.payload) != "good" {
		t.Fatalf("first message = %q", got.payload)
	}
	rec.noMessage(t, 200*time.Millisecond)
	c.expectClose(WsCloseInvalidFramePayloadData)
}

// ─── Broadcast ───────────────────────────────────────────────────────────────

// Every compressing client gets the same bytes — the message is compressed once —
// and a client that did not negotiate compression still gets a plain frame.
func TestBroadcastCompressesOnceForEveryCompressingClient(t *testing.T) {
	rec := newWSRecorder()
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, rec, 0)

	var withDeflate []*wsRaw
	for i := 0; i < 3; i++ {
		withDeflate = append(withDeflate, srv.dial(map[string]string{"Sec-WebSocket-Extensions": wsBrowserOffer}))
		rec.waitConnect(t)
	}
	plain := srv.dial(nil)
	rec.waitConnect(t)

	msg := compressible(8000)
	pm, err := NewWSPreparedMessage(wsOpText, msg)
	if err != nil {
		t.Fatal(err)
	}
	if n := srv.hub.BroadcastPrepared(pm); n != 4 {
		t.Fatalf("BroadcastPrepared reached %d clients, want 4", n)
	}

	var first []byte
	for i, c := range withDeflate {
		f := c.mustRecv()
		if !f.rsv1 || !bytes.Equal(wsTestInflate(t, f.payload), msg) {
			t.Fatalf("client %d did not get the compressed message: rsv1=%v", i, f.rsv1)
		}
		if i == 0 {
			first = f.payload
		} else if !bytes.Equal(f.payload, first) {
			t.Errorf("client %d got different compressed bytes", i)
		}
	}
	if f := plain.mustRecv(); f.rsv1 || !bytes.Equal(f.payload, msg) {
		t.Fatalf("the client without compression got rsv1=%v", f.rsv1)
	}

	pm.mu.Lock()
	n := len(pm.deflated)
	pm.mu.Unlock()
	if n != 1 {
		t.Errorf("the message was compressed %d times for one broadcast, want 1", n)
	}
}

// ─── The dialling side ───────────────────────────────────────────────────────

func TestDialWSNegotiatesAndUsesCompression(t *testing.T) {
	rec := echoRecorder()
	srv := newWSTestServer(t, 2, WSOptions{EnableCompression: true}, rec, 0)

	conn, err := DialWS(srv.url(), WSClientConfig{EnableCompression: true})
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	defer conn.Close(WsCloseNormalClosure, "")
	if conn.deflate == nil {
		t.Fatal("compression was not negotiated")
	}

	got := make(chan []byte, 4)
	conn.OnMessage(func(op byte, p []byte) { got <- p })

	for _, n := range []int{10, 5000, 400000} {
		msg := compressible(n)
		if err := conn.Send(wsOpText, msg); err != nil {
			t.Fatal(err)
		}
		select {
		case echo := <-got:
			if !bytes.Equal(echo, msg) {
				t.Fatalf("n=%d: echoed %d bytes", n, len(echo))
			}
		case <-time.After(wsTestTimeout):
			t.Fatalf("n=%d: no echo", n)
		}
		if srvMsg := rec.waitMessage(t); !bytes.Equal(srvMsg.payload, msg) {
			t.Fatalf("n=%d: the server received %d bytes", n, len(srvMsg.payload))
		}
	}
}

func TestDialWSWithCompressionAgainstAServerWithout(t *testing.T) {
	srv := newWSTestServer(t, 2, WSOptions{}, wsEchoHandler(), 0)
	conn, err := DialWS(srv.url(), WSClientConfig{EnableCompression: true})
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	defer conn.Close(WsCloseNormalClosure, "")
	if conn.deflate != nil {
		t.Fatal("the client believes compression was negotiated")
	}
	got := make(chan []byte, 1)
	conn.OnMessage(func(op byte, p []byte) { got <- p })
	_ = conn.SendText("works anyway")
	select {
	case echo := <-got:
		if string(echo) != "works anyway" {
			t.Fatalf("echo = %q", echo)
		}
	case <-time.After(wsTestTimeout):
		t.Fatal("no echo")
	}
}

func TestDialWSRejectsABadCompressionLevel(t *testing.T) {
	if _, err := DialWS("ws://127.0.0.1:1/x", WSClientConfig{EnableCompression: true, CompressionLevel: 12}); err == nil ||
		!strings.Contains(err.Error(), "CompressionLevel") {
		t.Fatalf("err = %v, want a CompressionLevel complaint before any connection is attempted", err)
	}
}

// Many connections compressing at once share the pooled compressors without mixing up
// each other's messages (run with -race).
func TestConcurrentCompressedTraffic(t *testing.T) {
	srv := newWSTestServer(t, 4, WSOptions{EnableCompression: true, CompressionLevel: 1}, wsEchoHandler(), 0)

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			conn, err := DialWS(srv.url(), WSClientConfig{EnableCompression: true})
			if err != nil {
				errs <- err
				return
			}
			defer conn.Close(WsCloseNormalClosure, "")
			for i := 0; i < 40; i++ {
				msg := []byte(strings.Repeat(string(rune('a'+g)), 300+i*7) + string(rune('0'+i%10)))
				if err := conn.Send(wsOpText, msg); err != nil {
					errs <- err
					return
				}
				_, echo, err := conn.Recv()
				if err != nil {
					errs <- err
					return
				}
				if !bytes.Equal(echo, msg) {
					errs <- &wsMismatch{g: g, i: i}
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

type wsMismatch struct{ g, i int }

func (e *wsMismatch) Error() string { return "echoed message differs from what was sent" }
