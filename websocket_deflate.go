package breeze

// websocket_deflate.go — permessage-deflate (RFC 7692).
//
// # What is supported, and the one thing that is not
//
// Compression is negotiated on both the accepting and the dialling side, and every
// message is compressed on its own: no_context_takeover is agreed in BOTH
// directions, always. Carrying the LZ77 window from one message to the next would
// compress repetitive small messages better, but it makes every connection own a
// ~1 MiB compressor and a 32 KiB decompression window for its whole life. At ten
// thousand connections that is ten gigabytes spent on a feature that is meant to
// save bandwidth. Per-message compression lets a handful of pooled compressors
// serve every connection, and it is also what makes one compressed frame reusable
// for a whole broadcast (see WSPreparedMessage) — with takeover each connection's
// frames would differ.
//
// RFC 7692 §7.1.1 allows exactly this: a server may add server_no_context_takeover
// and client_no_context_takeover to its answer even if the offer did not contain
// them, and a client that cannot accept them simply fails the handshake. Browsers
// accept them.
//
// An offer with server_max_window_bits below 15 is declined, because compress/flate
// always compresses with the full 32 KiB window and a smaller one cannot be
// promised. client_max_window_bits is accepted and not echoed, which the RFC
// permits (the client then uses at most the size it offered, and Go's inflater
// handles any window up to 32 KiB).

import (
	"bytes"
	"compress/flate"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
)

const wsDeflateName = "permessage-deflate"

// wsDeflateResponse is the Sec-WebSocket-Extensions value a server answers with.
const wsDeflateResponse = wsDeflateName + "; server_no_context_takeover; client_no_context_takeover"

// wsDeflateOffer is what a dialling client offers.
const wsDeflateOffer = wsDeflateName + "; client_no_context_takeover; server_no_context_takeover"

// wsInflateTail is appended to a compressed payload before inflating it: the
// 00 00 FF FF a sender strips after a sync flush (RFC 7692 §7.2.2), then an empty
// final block so the decoder reports a clean EOF instead of waiting for more.
var wsInflateTail = []byte{0x00, 0x00, 0xff, 0xff, 0x01, 0x00, 0x00, 0xff, 0xff}

// errWSInflateTooLarge reports a compressed message whose decompressed size
// exceeds the connection's message limit. It is an error rather than a silent
// truncation because it is the signature of a decompression bomb.
var errWSInflateTooLarge = errors.New("websocket: decompressed message too large")

// ─── Negotiation ─────────────────────────────────────────────────────────────

type wsExtParam struct {
	name     string
	value    string
	hasValue bool
}

type wsExtOffer struct {
	name   string
	params []wsExtParam
}

// parseWSExtensions splits a Sec-WebSocket-Extensions header into its offers.
// Duplicate request headers have already been joined with ", " by the request
// parser, so one string holds them all.
func parseWSExtensions(header string) []wsExtOffer {
	var offers []wsExtOffer
	for _, raw := range strings.Split(header, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		parts := strings.Split(raw, ";")
		offer := wsExtOffer{name: strings.ToLower(strings.TrimSpace(parts[0]))}
		for _, p := range parts[1:] {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			name, value, has := strings.Cut(p, "=")
			param := wsExtParam{name: strings.ToLower(strings.TrimSpace(name))}
			if has {
				value = strings.TrimSpace(value)
				if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
					value = value[1 : len(value)-1]
				}
				param.value, param.hasValue = value, true
			}
			offer.params = append(offer.params, param)
		}
		offers = append(offers, offer)
	}
	return offers
}

// wsWindowBits parses an LZ77 window size parameter: a decimal integer from 8 to
// 15 without leading zeroes (RFC 7692 §7.1.2.1).
func wsWindowBits(s string) (int, bool) {
	if s == "" || s[0] == '0' || s[0] == '+' || s[0] == '-' {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 8 || n > 15 {
		return 0, false
	}
	return n, true
}

// wsAcceptDeflateOffer reports whether one extension offer is a permessage-deflate
// offer this implementation can honour. A server must decline an offer with an
// unknown or duplicated parameter, or a parameter whose value is not valid.
func wsAcceptDeflateOffer(o wsExtOffer) bool {
	if o.name != wsDeflateName {
		return false
	}
	var seenSNCT, seenCNCT, seenSMWB, seenCMWB bool
	for _, p := range o.params {
		switch p.name {
		case "server_no_context_takeover":
			if p.hasValue || seenSNCT {
				return false
			}
			seenSNCT = true
		case "client_no_context_takeover":
			if p.hasValue || seenCNCT {
				return false
			}
			seenCNCT = true
		case "server_max_window_bits":
			if !p.hasValue || seenSMWB {
				return false
			}
			seenSMWB = true
			// Always compressing with a 32 KiB window, a smaller one cannot be
			// promised, so the offer is declined rather than accepted dishonestly.
			if bits, ok := wsWindowBits(p.value); !ok || bits < 15 {
				return false
			}
		case "client_max_window_bits":
			if seenCMWB {
				return false
			}
			seenCMWB = true
			if p.hasValue {
				if _, ok := wsWindowBits(p.value); !ok {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// negotiateWSDeflate reports whether a client's Sec-WebSocket-Extensions header
// contains a permessage-deflate offer this server accepts. Offers are considered
// in the client's order and the first acceptable one wins.
func negotiateWSDeflate(header string) bool {
	if header == "" {
		return false
	}
	for _, o := range parseWSExtensions(header) {
		if wsAcceptDeflateOffer(o) {
			return true
		}
	}
	return false
}

// wsClientAcceptDeflate validates a server's answer to wsDeflateOffer. It reports
// whether compression was agreed, and an error for an answer a conforming server
// cannot give (RFC 6455 §4.1: the client fails the connection on an extension it
// did not offer; RFC 7692 §7.1.1: a server accepting server_no_context_takeover
// must say so, and this client cannot keep an inflate window).
func wsClientAcceptDeflate(header string) (bool, error) {
	offers := parseWSExtensions(header)
	if len(offers) == 0 {
		return false, nil
	}
	if len(offers) > 1 || offers[0].name != wsDeflateName {
		return false, errors.New("peer selected an extension that was not offered")
	}
	var sawServerNCT bool
	for _, p := range offers[0].params {
		switch p.name {
		case "server_no_context_takeover":
			if p.hasValue {
				return false, errors.New("malformed server_no_context_takeover")
			}
			sawServerNCT = true
		case "client_no_context_takeover":
			if p.hasValue {
				return false, errors.New("malformed client_no_context_takeover")
			}
		default:
			// server_max_window_bits and client_max_window_bits were never offered
			// by this client, so a server may not send them.
			return false, errors.New("peer sent an extension parameter that was not offered: " + p.name)
		}
	}
	if !sawServerNCT {
		return false, errors.New("peer accepted permessage-deflate without server_no_context_takeover")
	}
	return true, nil
}

// ─── Compression ─────────────────────────────────────────────────────────────

// wsDeflateConfig is a connection's send-side compression policy.
type wsDeflateConfig struct {
	level     int
	threshold int
}

// compress returns the deflated payload, or nil when the message should go out
// uncompressed: below the threshold, empty, or not actually smaller (compressing
// incompressible data grows it, and the receiver would pay to inflate it for
// nothing).
func (c *wsDeflateConfig) compress(payload []byte) []byte {
	if len(payload) == 0 || len(payload) < c.threshold {
		return nil
	}
	out, err := wsDeflate(c.level, payload)
	if err != nil || len(out) >= len(payload) {
		return nil
	}
	return out
}

// wsFlateWriterPools holds idle compressors by level (-2..9, offset by 2). A
// flate.Writer is large, so they are pooled rather than built per message;
// Reset clears one for reuse, and sync.Pool lets the GC reclaim idle ones.
var wsFlateWriterPools [flate.BestCompression - flate.HuffmanOnly + 1]sync.Pool

// wsDeflateBufPool recycles the buffers a compressor writes into.
var wsDeflateBufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// wsPooledBufMax keeps one huge message from pinning a huge buffer in the pool.
const wsPooledBufMax = 1 << 20

func wsValidDeflateLevel(level int) bool {
	return level >= flate.HuffmanOnly && level <= flate.BestCompression
}

// wsDeflate compresses src as one permessage-deflate message body: a sync-flushed
// DEFLATE stream with its 00 00 FF FF tail removed (RFC 7692 §7.2.1). It does not
// Close the writer, which would end the stream with a final block.
func wsDeflate(level int, src []byte) ([]byte, error) {
	if !wsValidDeflateLevel(level) {
		// Registration and DialWS reject a bad level up front; this is for a caller
		// that did not, and it is an error rather than an index out of range.
		return nil, errors.New("websocket: compression level out of range")
	}
	pool := &wsFlateWriterPools[level-flate.HuffmanOnly]

	buf := wsDeflateBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= wsPooledBufMax {
			wsDeflateBufPool.Put(buf)
		}
	}()

	fw, _ := pool.Get().(*flate.Writer)
	if fw == nil {
		var err error
		if fw, err = flate.NewWriter(buf, level); err != nil {
			return nil, err
		}
	} else {
		fw.Reset(buf)
	}

	_, err := fw.Write(src)
	if err == nil {
		err = fw.Flush()
	}
	if err != nil {
		return nil, err // the writer is dropped rather than pooled in an unknown state
	}
	pool.Put(fw)

	b := buf.Bytes()
	if n := len(b); n >= 4 && b[n-4] == 0x00 && b[n-3] == 0x00 && b[n-2] == 0xff && b[n-1] == 0xff {
		b = b[:n-4]
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out, nil
}

// ─── Decompression ───────────────────────────────────────────────────────────

// wsInflateSource feeds an inflater a compressed message followed by the tail
// without concatenating them. It implements io.ByteReader so compress/flate uses
// it directly instead of wrapping it in a bufio.Reader.
type wsInflateSource struct {
	p    []byte
	tail []byte
}

func (s *wsInflateSource) Read(b []byte) (int, error) {
	if len(s.p) > 0 {
		n := copy(b, s.p)
		s.p = s.p[n:]
		return n, nil
	}
	if len(s.tail) > 0 {
		n := copy(b, s.tail)
		s.tail = s.tail[n:]
		return n, nil
	}
	return 0, io.EOF
}

func (s *wsInflateSource) ReadByte() (byte, error) {
	if len(s.p) > 0 {
		c := s.p[0]
		s.p = s.p[1:]
		return c, nil
	}
	if len(s.tail) > 0 {
		c := s.tail[0]
		s.tail = s.tail[1:]
		return c, nil
	}
	return 0, io.EOF
}

// wsFlateReaderPool holds idle inflaters. Each carries a 32 KiB window, so reuse
// matters on a server decoding many small messages.
var wsFlateReaderPool sync.Pool

// wsEmptyInflateSource is what a pooled inflater points at while idle, so it
// does not keep the last message's payload alive.
var wsEmptyInflateSource = &wsInflateSource{}

// wsInflateWithRatio applies both independent output limits. The multiplication
// is done only when it cannot exceed the byte limit, so it cannot overflow.
func wsInflateWithRatio(src []byte, limit, ratio int) ([]byte, error) {
	if ratio > 0 && len(src) > 0 && int64(len(src)) <= int64(limit)/int64(ratio) {
		limit = len(src) * ratio
	}
	return wsInflate(src, limit)
}

// wsInflate decompresses one permessage-deflate message body.
//
// limit bounds the OUTPUT, not the input. A few kilobytes of deflate can describe
// gigabytes (a zip bomb), so the check has to sit on what the decoder produces and
// stop it early: reading is lazy, and nothing past limit+1 bytes is ever decoded.
func wsInflate(src []byte, limit int) ([]byte, error) {
	rd := &wsInflateSource{p: src, tail: wsInflateTail}

	var fr io.ReadCloser
	if v := wsFlateReaderPool.Get(); v != nil {
		fr = v.(io.ReadCloser)
		if err := fr.(flate.Resetter).Reset(rd, nil); err != nil {
			fr = nil
		}
	}
	if fr == nil {
		fr = flate.NewReader(rd)
	}

	// Start from a guess of the expansion, bounded by what is allowed.
	capacity := len(src) * 3
	if capacity < 512 {
		capacity = 512
	}
	if capacity > limit+1 {
		capacity = limit + 1
	}
	out := make([]byte, 0, capacity)
	lr := &io.LimitedReader{R: fr, N: int64(limit) + 1}

	for {
		if len(out) == cap(out) {
			out = append(out, 0)[:len(out)] // grow, amortised
		}
		n, err := lr.Read(out[len(out):cap(out)])
		out = out[:len(out)+n]
		if len(out) > limit {
			return nil, errWSInflateTooLarge // the inflater is dropped: it is mid-stream
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}

	if r, ok := fr.(flate.Resetter); ok {
		if r.Reset(wsEmptyInflateSource, nil) == nil {
			wsFlateReaderPool.Put(fr)
		}
	}
	return out, nil
}
