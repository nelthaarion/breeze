package breeze

// websocket_frame_test.go — the byte-level pieces, with no server in the way: the
// frame parser and builder, the streaming UTF-8 check, and permessage-deflate's
// negotiation and (de)compression. These are the functions a hostile peer's bytes
// reach first, so the fuzz targets live here.

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"unicode/utf8"
)

// ─── Frame parser ────────────────────────────────────────────────────────────

func TestParseWSFrameLengthEncodings(t *testing.T) {
	// 125 is the last length in the base header, 126 the first with a 16-bit one,
	// 65536 the first with a 64-bit one.
	for _, n := range []int{0, 1, 125, 126, 127, 65535, 65536, 100000} {
		for _, masked := range []bool{false, true} {
			payload := bytes.Repeat([]byte{0xA5}, n)
			wire := wsRawEncode(wsRawFrame{fin: true, opcode: wsOpBinary, payload: payload}, masked)

			f, consumed := parseWSFrameOpts(wire, 1<<20, masked, false)
			if f == nil {
				t.Fatalf("n=%d masked=%v: parse returned (nil, %d)", n, masked, consumed)
			}
			if consumed != len(wire) {
				t.Errorf("n=%d masked=%v: consumed %d of %d bytes", n, masked, consumed, len(wire))
			}
			if !f.fin || f.opcode != wsOpBinary || f.rsv1 || !bytes.Equal(f.payload, payload) {
				t.Errorf("n=%d masked=%v: decoded %+v", n, masked, f)
			}
		}
	}
}

// A frame that has not fully arrived is "not yet", at every possible split point,
// never an error and never a partial frame.
func TestParseWSFrameNeedsMoreData(t *testing.T) {
	for _, n := range []int{0, 5, 200, 70000} {
		wire := wsRawEncode(wsRawFrame{fin: true, opcode: wsOpText, payload: bytes.Repeat([]byte("x"), n)}, true)
		step := 1
		if len(wire) > 400 {
			step = 997 // a prime, so the cut lands on every kind of boundary
		}
		for cut := 0; cut < len(wire); cut += step {
			f, consumed := parseWSFrameOpts(wire[:cut], 1<<20, true, false)
			if f != nil || consumed != 0 {
				t.Fatalf("n=%d cut=%d of %d: got (%v, %d), want (nil, 0)", n, cut, len(wire), f != nil, consumed)
			}
		}
		if f, consumed := parseWSFrameOpts(wire, 1<<20, true, false); f == nil || consumed != len(wire) {
			t.Fatalf("n=%d: the whole frame did not parse", n)
		}
	}
}

func TestParseWSFrameLeavesTheNextFrameAlone(t *testing.T) {
	a := wsRawEncode(wsText("first"), true)
	b := wsRawEncode(wsText("second"), true)
	f, consumed := parseWSFrameOpts(append(append([]byte{}, a...), b...), 1<<20, true, false)
	if f == nil || consumed != len(a) || string(f.payload) != "first" {
		t.Fatalf("consumed=%d payload=%v: a pipelined buffer must yield one frame at a time", consumed, f)
	}
}

func TestParseWSFrameRefusals(t *testing.T) {
	big126 := []byte{0x82, 0x80 | 126, 0x01, 0x00, 1, 2, 3, 4}                // 256 bytes announced
	big127 := []byte{0x82, 0x80 | 127, 0, 0, 0, 0, 0, 0x20, 0, 0, 1, 2, 3, 4} // 2 MiB announced
	topBit := []byte{0x82, 0x80 | 127, 0x80, 0, 0, 0, 0, 0, 0, 1, 1, 2, 3, 4}

	cases := []struct {
		name          string
		wire          []byte
		requireMasked bool
		allowRSV1     bool
		max           int
		want          int
	}{
		{"RSV2", []byte{0x81 | 0x20, 0x80, 1, 2, 3, 4}, true, true, 100, wsParseProtocolError},
		{"RSV3", []byte{0x81 | 0x10, 0x80, 1, 2, 3, 4}, true, true, 100, wsParseProtocolError},
		{"RSV1 without compression", []byte{0x81 | 0x40, 0x80, 1, 2, 3, 4}, true, false, 100, wsParseProtocolError},
		{"RSV1 on a continuation", []byte{0x80 | 0x40, 0x80, 1, 2, 3, 4}, true, true, 100, wsParseProtocolError},
		{"RSV1 on a ping", []byte{0x89 | 0x40, 0x80, 1, 2, 3, 4}, true, true, 100, wsParseProtocolError},
		{"RSV1 on a close", []byte{0x88 | 0x40, 0x80, 1, 2, 3, 4}, true, true, 100, wsParseProtocolError},
		{"unmasked when masking is required", []byte{0x81, 0x00}, true, false, 100, wsParseProtocolError},
		{"fragmented ping", []byte{0x09, 0x80, 1, 2, 3, 4}, true, false, 100, wsParseProtocolError},
		{"fragmented close", []byte{0x08, 0x80, 1, 2, 3, 4}, true, false, 100, wsParseProtocolError},
		{"control frame with 16-bit length", []byte{0x89, 0x80 | 126, 0, 5, 1, 2, 3, 4}, true, false, 1000, wsParseProtocolError},
		{"control frame with 64-bit length", []byte{0x8a, 0x80 | 127, 0, 0, 0, 0, 0, 0, 0, 5, 1, 2, 3, 4}, true, false, 1000, wsParseProtocolError},
		{"64-bit length with the top bit set", topBit, true, false, 1 << 30, wsParseProtocolError},
		{"payload over the limit, 16-bit length", big126, true, false, 255, wsParseTooBig},
		{"payload over the limit, 64-bit length", big127, true, false, 1 << 20, wsParseTooBig},
	}
	for opcode := byte(3); opcode <= 7; opcode++ {
		cases = append(cases, struct {
			name          string
			wire          []byte
			requireMasked bool
			allowRSV1     bool
			max           int
			want          int
		}{fmt.Sprintf("reserved data opcode %#x", opcode), []byte{0x80 | opcode, 0x80, 1, 2, 3, 4}, true, false, 100, wsParseProtocolError})
	}
	for opcode := byte(0xB); opcode <= 0xF; opcode++ {
		cases = append(cases, struct {
			name          string
			wire          []byte
			requireMasked bool
			allowRSV1     bool
			max           int
			want          int
		}{fmt.Sprintf("reserved control opcode %#x", opcode), []byte{0x80 | opcode, 0x80, 1, 2, 3, 4}, true, false, 100, wsParseProtocolError})
	}

	for _, c := range cases {
		f, consumed := parseWSFrameOpts(c.wire, c.max, c.requireMasked, c.allowRSV1)
		if f != nil || consumed != c.want {
			t.Errorf("%s: got (frame=%v, %d), want (nil, %d)", c.name, f != nil, consumed, c.want)
		}
	}
}

// An oversized frame is refused from its header alone: the payload need not have
// arrived, and nothing is allocated for it.
func TestParseWSFrameRefusesOversizeBeforeReadingThePayload(t *testing.T) {
	header := []byte{0x82, 0x80 | 127, 0, 0, 0, 0, 0x40, 0, 0, 0, 1, 2, 3, 4} // 1 GiB announced
	f, consumed := parseWSFrameOpts(header, 4<<20, true, false)
	if f != nil || consumed != wsParseTooBig {
		t.Fatalf("got (%v, %d), want (nil, %d) from the header alone", f != nil, consumed, wsParseTooBig)
	}
}

func TestParseWSFrameAcceptsRSV1OnlyOnFirstDataFrames(t *testing.T) {
	for _, op := range []byte{wsOpText, wsOpBinary} {
		wire := wsRawEncode(wsRawFrame{fin: true, rsv1: true, opcode: op, payload: []byte("zz")}, true)
		f, consumed := parseWSFrameOpts(wire, 100, true, true)
		if f == nil || consumed != len(wire) || !f.rsv1 {
			t.Errorf("opcode %d: RSV1 should be accepted when compression is negotiated, got (%v, %d)", op, f, consumed)
		}
	}
}

func TestParseWSFrameWrappersKeepTheirContract(t *testing.T) {
	// parseWSFrame tolerates masked and unmasked frames and never RSV1; it is what the
	// client round-trip tests are written against.
	for _, mask := range []bool{false, true} {
		wire := wsRawEncode(wsBin([]byte("abc")), mask)
		if f, n := parseWSFrame(wire, 100); f == nil || n != len(wire) || string(f.payload) != "abc" {
			t.Errorf("parseWSFrame(mask=%v) = (%v, %d)", mask, f, n)
		}
	}
	if f, n := parseWSFrameWithMask(wsRawEncode(wsBin(nil), false), 100, true); f != nil || n != -1 {
		t.Errorf("parseWSFrameWithMask must still insist on masking: got (%v, %d)", f, n)
	}
}

// ─── Frame builder ───────────────────────────────────────────────────────────

func TestBuildWSFrameEx(t *testing.T) {
	for _, n := range []int{0, 125, 126, 65535, 65536} {
		payload := bytes.Repeat([]byte{0x5A}, n)
		for _, mask := range []bool{false, true} {
			for _, rsv1 := range []bool{false, true} {
				wire := buildWSFrameEx(wsOpText, payload, rsv1, mask)
				if wire == nil {
					t.Fatalf("n=%d: nil frame", n)
				}
				if (wire[0]&0x40 != 0) != rsv1 {
					t.Errorf("n=%d rsv1=%v: RSV1 bit is %v", n, rsv1, wire[0]&0x40 != 0)
				}
				if (wire[1]&0x80 != 0) != mask {
					t.Errorf("n=%d mask=%v: mask bit is %v", n, mask, wire[1]&0x80 != 0)
				}
				f, consumed := parseWSFrameOpts(wire, 1<<20, mask, rsv1)
				if f == nil || consumed != len(wire) || !bytes.Equal(f.payload, payload) || f.rsv1 != rsv1 {
					t.Errorf("n=%d mask=%v rsv1=%v: round trip failed (%v, %d)", n, mask, rsv1, f, consumed)
				}
				if got, want := len(wire)-n, wsFrameHeaderSize(n)+map[bool]int{false: 0, true: 4}[mask]; got != want {
					t.Errorf("n=%d mask=%v: header is %d bytes, want %d", n, mask, got, want)
				}
			}
		}
	}
}

// Masking keys must differ between frames (RFC 6455 §5.3).
func TestBuildWSFrameMaskedUsesAFreshKeyEachTime(t *testing.T) {
	seen := map[[4]byte]bool{}
	for i := 0; i < 64; i++ {
		w := buildWSFrameMasked(wsOpBinary, []byte("same payload"))
		var k [4]byte
		copy(k[:], w[2:6])
		seen[k] = true
	}
	if len(seen) < 60 {
		t.Fatalf("only %d distinct masking keys in 64 frames", len(seen))
	}
}

// ─── Fuzzing the parser ──────────────────────────────────────────────────────

// FuzzParseWSFrame feeds the parser arbitrary bytes. Whatever they are, it must not
// panic, must not claim to have consumed more than it was given, and must only ever
// hand back a frame that satisfies the protocol's own rules.
func FuzzParseWSFrame(f *testing.F) {
	f.Add([]byte{0x81, 0x85, 1, 2, 3, 4, 5, 6, 7, 8, 9}, true, false)
	f.Add([]byte{0x82, 0xFE, 0x01, 0x00}, true, true)
	f.Add([]byte{0x88, 0x82, 9, 9, 9, 9, 0x03, 0xE8}, true, false)
	f.Add([]byte{0xC1, 0x80, 0, 0, 0, 0}, true, true)
	f.Add([]byte{0x01, 0x7F, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, false, false)
	f.Fuzz(func(t *testing.T, buf []byte, requireMasked, allowRSV1 bool) {
		const max = 1 << 16
		fr, consumed := parseWSFrameOpts(buf, max, requireMasked, allowRSV1)
		switch {
		case consumed < 0:
			if fr != nil {
				t.Fatalf("refusal %d returned a frame", consumed)
			}
		case consumed == 0:
			if fr != nil {
				t.Fatal("(frame, 0): a frame must report what it consumed")
			}
		default:
			if fr == nil || consumed > len(buf) || consumed < 2 {
				t.Fatalf("consumed %d of %d, frame=%v", consumed, len(buf), fr)
			}
			if len(fr.payload) > max {
				t.Fatalf("payload of %d bytes exceeds the limit %d", len(fr.payload), max)
			}
			if fr.opcode >= wsOpClose && (!fr.fin || len(fr.payload) > wsMaxControlPayload || fr.rsv1) {
				t.Fatalf("a control frame broke the rules and was accepted: %+v", fr)
			}
			if fr.rsv1 && (!allowRSV1 || (fr.opcode != wsOpText && fr.opcode != wsOpBinary)) {
				t.Fatalf("RSV1 accepted where it is not allowed: %+v", fr)
			}
			switch fr.opcode {
			case wsOpContinuation, wsOpText, wsOpBinary, wsOpClose, wsOpPing, wsOpPong:
			default:
				t.Fatalf("reserved opcode %#x accepted", fr.opcode)
			}
			if requireMasked && buf[1]&0x80 == 0 {
				t.Fatal("an unmasked frame was accepted where masking is required")
			}
		}
	})
}

// FuzzWSFrameRoundTrip checks the builder and the parser against each other for any
// payload and header flags.
func FuzzWSFrameRoundTrip(f *testing.F) {
	f.Add([]byte("hello"), true, false, true)
	f.Add([]byte{}, false, true, false)
	f.Add(bytes.Repeat([]byte{7}, 70000), true, true, true)
	f.Fuzz(func(t *testing.T, payload []byte, text, rsv1, mask bool) {
		op := byte(wsOpBinary)
		if text {
			op = wsOpText
		}
		wire := buildWSFrameEx(op, payload, rsv1, mask)
		fr, consumed := parseWSFrameOpts(wire, len(payload)+1, mask, rsv1)
		if fr == nil || consumed != len(wire) {
			t.Fatalf("round trip refused: (%v, %d) for %d bytes", fr != nil, consumed, len(payload))
		}
		if !bytes.Equal(fr.payload, payload) || fr.opcode != op || fr.rsv1 != rsv1 || !fr.fin {
			t.Fatalf("round trip changed the frame: %+v", fr)
		}
	})
}

// ─── Streaming UTF-8 ─────────────────────────────────────────────────────────

// wsStreamValid feeds chunks through wsUTF8Advance the way the engine does for the
// fragments of one text message, and reports whether the message was accepted.
func wsStreamValid(chunks [][]byte) bool {
	var buf []byte
	checked := 0
	for i, c := range chunks {
		buf = append(buf, c...)
		n, ok := wsUTF8Advance(buf[checked:], i == len(chunks)-1)
		if !ok {
			return false
		}
		checked += n
	}
	return checked == len(buf)
}

func TestWSUTF8AdvanceKnownCases(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		{"empty", "", true},
		{"ascii", "hello", true},
		{"two-byte", "é", true},
		{"three-byte", "€", true},
		{"four-byte", "😀", true},
		{"max rune", "\U0010FFFF", true},
		{"U+D7FF", "\ud7ff", true},
		{"U+E000", "\ue000", true},
		{"lone continuation", "\x80", false},
		{"overlong NUL", "\xc0\x80", false},
		{"overlong slash", "\xc0\xaf", false},
		{"overlong three-byte", "\xe0\x80\x80", false},
		{"overlong four-byte", "\xf0\x80\x80\x80", false},
		{"surrogate U+D800", "\xed\xa0\x80", false},
		{"surrogate U+DFFF", "\xed\xbf\xbf", false},
		{"beyond U+10FFFF", "\xf4\x90\x80\x80", false},
		{"F5 can never start a rune", "\xf5\x80\x80\x80", false},
		{"FF", "\xff", false},
		{"truncated two-byte", "\xc3", false},
		{"truncated three-byte", "\xe2\x82", false},
		{"truncated four-byte", "\xf0\x9f\x98", false},
		{"a start byte then ASCII", "\xe2a", false},
	}
	for _, c := range cases {
		if got := wsStreamValid([][]byte{[]byte(c.data)}); got != c.want {
			t.Errorf("%s: valid=%v, want %v", c.name, got, c.want)
		}
		if got, want := wsStreamValid([][]byte{[]byte(c.data)}), utf8.ValidString(c.data); got != want {
			t.Errorf("%s: disagrees with utf8.ValidString (%v vs %v)", c.name, got, want)
		}
	}
}

// A rune cut by a fragment boundary at any point is not an error, for every length of
// rune and every cut.
func TestWSUTF8AdvanceAcceptsARuneSplitAcrossFragments(t *testing.T) {
	for _, s := range []string{"é", "€", "😀", "a€b😀c"} {
		b := []byte(s)
		for i := 0; i <= len(b); i++ {
			for j := i; j <= len(b); j++ {
				if !wsStreamValid([][]byte{b[:i], b[i:j], b[j:]}) {
					t.Errorf("%q split at %d,%d was rejected", s, i, j)
				}
			}
		}
	}
}

// An invalid sequence fails when it arrives, not when the message ends: the first
// fragment here can never be completed into valid UTF-8.
func TestWSUTF8AdvanceFailsFast(t *testing.T) {
	for _, bad := range []string{"\xff", "\xc0\x80", "\xed\xa0\x80", "\xf5", "ok\x80", "\xe0\x80"} {
		if n, ok := wsUTF8Advance([]byte(bad), false); ok {
			t.Errorf("%q was accepted as a non-final fragment (n=%d)", bad, n)
		}
	}
	// And the leftover is only ever a legitimate prefix.
	n, ok := wsUTF8Advance([]byte("ab\xe2\x82"), false)
	if !ok || n != 2 {
		t.Errorf("got (%d, %v), want the two ASCII bytes settled and the partial rune held back", n, ok)
	}
}

// For arbitrary bytes cut anywhere, the streaming check agrees with utf8.Valid on
// the whole. This is the property that makes it safe to fail early.
func TestWSUTF8AdvanceAgreesWithUTF8Valid(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	alphabet := []string{"a", "z", "é", "€", "😀", "\x80", "\xbf", "\xc3", "\xe2\x82", "\xf0\x9f", "\xed\xa0", "\xff", "\xc0", "\xf4\x90"}
	for iter := 0; iter < 20000; iter++ {
		var b []byte
		for i, n := 0, rng.Intn(8); i < n; i++ {
			b = append(b, alphabet[rng.Intn(len(alphabet))]...)
		}
		var chunks [][]byte
		for rest := b; ; {
			cut := 0
			if len(rest) > 0 {
				cut = rng.Intn(len(rest) + 1)
			}
			chunks = append(chunks, rest[:cut])
			rest = rest[cut:]
			if len(rest) == 0 {
				break
			}
		}
		if got, want := wsStreamValid(chunks), utf8.Valid(b); got != want {
			t.Fatalf("%q in chunks %q: streaming says %v, utf8.Valid says %v", b, chunks, got, want)
		}
	}
}

func FuzzWSUTF8Stream(f *testing.F) {
	f.Add([]byte("héllo €😀"), uint8(3), uint8(9))
	f.Add([]byte("\xf0\x9f\x98"), uint8(1), uint8(2))
	f.Add([]byte("\xed\xa0\x80"), uint8(0), uint8(2))
	f.Fuzz(func(t *testing.T, data []byte, a, b uint8) {
		i := int(a) % (len(data) + 1)
		j := i + int(b)%(len(data)-i+1)
		chunks := [][]byte{data[:i], data[i:j], data[j:]}
		if got, want := wsStreamValid(chunks), utf8.Valid(data); got != want {
			t.Fatalf("%q split at %d,%d: streaming=%v utf8.Valid=%v", data, i, j, got, want)
		}
	})
}

// ─── permessage-deflate: negotiation ─────────────────────────────────────────

func TestNegotiateWSDeflate(t *testing.T) {
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"permessage-deflate", true},
		{"PERMESSAGE-DEFLATE; Client_Max_Window_Bits", true},
		{"permessage-deflate; client_max_window_bits", true},
		{"permessage-deflate; client_max_window_bits=12", true},
		{"permessage-deflate; client_max_window_bits=\"15\"", true},
		{"permessage-deflate; server_max_window_bits=15", true},
		{"permessage-deflate; server_no_context_takeover; client_no_context_takeover", true},
		{"permessage-deflate; client_no_context_takeover", true},
		// Cannot be honoured: compress/flate always uses a 32 KiB window.
		{"permessage-deflate; server_max_window_bits=10", false},
		{"permessage-deflate; server_max_window_bits=8", false},
		// The next offer is tried when the first is declined.
		{"permessage-deflate; server_max_window_bits=10, permessage-deflate", true},
		{"x-unknown, permessage-deflate", true},
		// An offer the server must decline outright.
		{"permessage-deflate; unknown_param", false},
		{"permessage-deflate; server_no_context_takeover; server_no_context_takeover", false},
		{"permessage-deflate; client_max_window_bits; client_max_window_bits=9", false},
		{"permessage-deflate; server_no_context_takeover=1", false},
		{"permessage-deflate; server_max_window_bits", false},
		{"permessage-deflate; client_max_window_bits=7", false},
		{"permessage-deflate; client_max_window_bits=16", false},
		{"permessage-deflate; client_max_window_bits=08", false},
		{"permessage-deflate; client_max_window_bits=+9", false},
		{"permessage-deflate; client_max_window_bits=abc", false},
		{"x-webkit-deflate-frame", false},
		{"deflate-stream", false},
	}
	for _, c := range cases {
		if got := negotiateWSDeflate(c.header); got != c.want {
			t.Errorf("negotiateWSDeflate(%q) = %v, want %v", c.header, got, c.want)
		}
	}
}

func TestWSClientAcceptDeflate(t *testing.T) {
	cases := []struct {
		header  string
		agreed  bool
		wantErr bool
	}{
		{"", false, false},
		{"permessage-deflate; server_no_context_takeover; client_no_context_takeover", true, false},
		{"permessage-deflate; client_no_context_takeover; server_no_context_takeover", true, false},
		{"permessage-deflate; server_no_context_takeover", true, false},
		{"Permessage-Deflate;Server_No_Context_Takeover", true, false},
		// A client that cannot keep a window cannot accept one that is kept.
		{"permessage-deflate", false, true},
		{"permessage-deflate; client_no_context_takeover", false, true},
		// Parameters the client never offered.
		{"permessage-deflate; server_no_context_takeover; server_max_window_bits=10", false, true},
		{"permessage-deflate; server_no_context_takeover; client_max_window_bits=10", false, true},
		// An extension the client did not offer, or two of them.
		{"x-other", false, true},
		{"permessage-deflate; server_no_context_takeover, permessage-deflate; server_no_context_takeover", false, true},
		{"permessage-deflate; server_no_context_takeover=1", false, true},
	}
	for _, c := range cases {
		agreed, err := wsClientAcceptDeflate(c.header)
		if agreed != c.agreed || (err != nil) != c.wantErr {
			t.Errorf("wsClientAcceptDeflate(%q) = (%v, %v), want agreed=%v err=%v", c.header, agreed, err, c.agreed, c.wantErr)
		}
	}
}

func TestParseWSExtensionsKeepsOrderAndParameters(t *testing.T) {
	offers := parseWSExtensions(` permessage-deflate ; client_max_window_bits=12 ,x-foo;a="b";c, ,permessage-deflate`)
	if len(offers) != 3 {
		t.Fatalf("got %d offers, want 3: %+v", len(offers), offers)
	}
	if offers[0].name != "permessage-deflate" || len(offers[0].params) != 1 || offers[0].params[0].value != "12" {
		t.Errorf("first offer = %+v", offers[0])
	}
	if offers[1].name != "x-foo" || offers[1].params[0].value != "b" || offers[1].params[1].hasValue {
		t.Errorf("second offer = %+v", offers[1])
	}
	if offers[2].name != "permessage-deflate" || len(offers[2].params) != 0 {
		t.Errorf("third offer = %+v", offers[2])
	}
}

// ─── permessage-deflate: compression ─────────────────────────────────────────

func wsDeflateSamples() map[string][]byte {
	rng := rand.New(rand.NewSource(7))
	random := make([]byte, 5000)
	rng.Read(random)
	return map[string][]byte{
		"empty":        {},
		"one byte":     {'x'},
		"text":         []byte(`{"type":"tick","symbol":"BREEZE","price":123.45,"volume":1000}`),
		"repetitive":   bytes.Repeat([]byte("abcdefgh"), 5000),
		"zeros":        make([]byte, 100000),
		"incompress.":  random,
		"large random": append(append([]byte{}, random...), bytes.Repeat(random, 20)...),
	}
}

// Written by this package, read by compress/flate as RFC 7692 describes — and the
// other way round. Neither direction is checked by the other's own code.
func TestWSDeflateInteroperatesWithCompressFlate(t *testing.T) {
	for name, payload := range wsDeflateSamples() {
		for _, level := range []int{-2, -1, 1, 6, 9} {
			packed, err := wsDeflate(level, payload)
			if err != nil {
				t.Fatalf("%s level %d: %v", name, level, err)
			}
			if got := wsTestInflate(t, packed); !bytes.Equal(got, payload) {
				t.Errorf("%s level %d: compress/flate read back %d bytes, want %d", name, level, len(got), len(payload))
			}
		}

		out, err := wsInflate(wsTestDeflate(t, payload), len(payload))
		if err != nil || !bytes.Equal(out, payload) {
			t.Errorf("%s: wsInflate of a standard stream: len=%d err=%v", name, len(out), err)
		}
	}
}

func TestWSDeflateStripsTheSyncMarker(t *testing.T) {
	packed, err := wsDeflate(-1, []byte("some text some text some text"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasSuffix(packed, []byte{0, 0, 0xff, 0xff}) {
		t.Fatalf("the 00 00 ff ff tail must be removed (RFC 7692 §7.2.1): % x", packed)
	}
	// An empty message compresses to the single byte 0x00 (§7.2.3.6).
	if got, _ := wsDeflate(-1, nil); !bytes.Equal(got, []byte{0x00}) {
		t.Fatalf("empty message = % x, want 00", got)
	}
}

func TestWSDeflateConfigCompress(t *testing.T) {
	text := bytes.Repeat([]byte("compress me please "), 100)

	if got := (&wsDeflateConfig{level: -1}).compress(text); got == nil || len(got) >= len(text) {
		t.Errorf("a compressible message was not compressed: %d -> %d", len(text), len(got))
	}
	if got := (&wsDeflateConfig{level: -1, threshold: len(text) + 1}).compress(text); got != nil {
		t.Error("a message under the threshold was compressed")
	}
	if got := (&wsDeflateConfig{level: -1, threshold: len(text)}).compress(text); got == nil {
		t.Error("a message exactly at the threshold was not compressed")
	}
	if got := (&wsDeflateConfig{level: -1}).compress(nil); got != nil {
		t.Error("an empty message was compressed")
	}
	random := wsDeflateSamples()["incompress."]
	if got := (&wsDeflateConfig{level: -1}).compress(random); got != nil {
		t.Errorf("incompressible data was sent compressed (%d -> %d): the receiver would inflate it for nothing", len(random), len(got))
	}
}

// The limit bounds what the decoder PRODUCES. A megabyte of zeros is about a kilobyte
// of deflate; the check must stop the decoder, not measure the input.
func TestWSInflateEnforcesTheOutputLimit(t *testing.T) {
	bomb := wsTestDeflate(t, make([]byte, 1<<20))
	if len(bomb) > 2048 {
		t.Fatalf("test premise broken: the bomb is %d bytes", len(bomb))
	}

	if _, err := wsInflate(bomb, 1000); !errors.Is(err, errWSInflateTooLarge) {
		t.Errorf("a 1 MiB bomb with a 1000 byte limit: err=%v, want errWSInflateTooLarge", err)
	}
	out, err := wsInflate(bomb, 1<<20)
	if err != nil || len(out) != 1<<20 {
		t.Errorf("exactly at the limit: len=%d err=%v, want it accepted", len(out), err)
	}
	if _, err := wsInflate(bomb, 1<<20-1); !errors.Is(err, errWSInflateTooLarge) {
		t.Errorf("one byte over the limit: err=%v, want errWSInflateTooLarge", err)
	}
}

func TestWSInflateRejectsGarbageAndTruncation(t *testing.T) {
	good := wsTestDeflate(t, bytes.Repeat([]byte("hello hello "), 50))

	for name, in := range map[string][]byte{
		"random bytes":     {0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03},
		"truncated stream": good[:len(good)/2],
		"invalid block":    {0x07},
	} {
		if out, err := wsInflate(in, 1<<20); err == nil {
			t.Errorf("%s: accepted, produced %d bytes", name, len(out))
		}
	}
}

// Inflaters are pooled and reused; a failure on one message must not poison the next.
func TestWSInflateRecoversAfterAFailure(t *testing.T) {
	good := wsTestDeflate(t, []byte("a perfectly good message"))
	for i := 0; i < 20; i++ {
		_, _ = wsInflate([]byte{0xff, 0xff, 0xff}, 100)
		_, _ = wsInflate(wsTestDeflate(t, make([]byte, 5000)), 10)
		out, err := wsInflate(good, 100)
		if err != nil || string(out) != "a perfectly good message" {
			t.Fatalf("iteration %d: %q, %v", i, out, err)
		}
	}
}

func TestWSDeflateRefusesAnInvalidLevel(t *testing.T) {
	for _, level := range []int{-3, 10, 1 << 20, -1 << 20} {
		if _, err := wsDeflate(level, []byte("x")); err == nil {
			t.Errorf("level %d was accepted", level)
		}
	}
}

func FuzzWSInflate(f *testing.F) {
	f.Add([]byte{0xca, 0x48, 0xcd, 0xc9, 0xc9, 0x07, 0x00})
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff})
	f.Fuzz(func(t *testing.T, in []byte) {
		const limit = 4096
		out, err := wsInflate(in, limit)
		if err == nil && len(out) > limit {
			t.Fatalf("produced %d bytes past the %d limit", len(out), limit)
		}
	})
}

func FuzzWSDeflateRoundTrip(f *testing.F) {
	f.Add([]byte("hello hello hello"), int8(-1))
	f.Add([]byte{}, int8(1))
	f.Fuzz(func(t *testing.T, payload []byte, lvl int8) {
		level := int(uint8(lvl))%12 - 2 // -2..9
		packed, err := wsDeflate(level, payload)
		if err != nil {
			t.Fatal(err)
		}
		out, err := wsInflate(packed, len(payload))
		if err != nil || !bytes.Equal(out, payload) {
			t.Fatalf("level %d: round trip of %d bytes failed: %v", level, len(payload), err)
		}
	})
}
