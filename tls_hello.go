package breeze

import "errors"

// tls_hello.go — framing of the first flight of a TLS connection.
//
// The event loop buffers a connection's first bytes until one complete ClientHello
// handshake message has arrived, and only then starts a handshake goroutine (see
// docs/adr/0001-native-tls.md). This file decides "complete", "need more" or "not
// TLS" from the record layer alone: content type, version byte, record lengths and the
// handshake message header. Everything inside the ClientHello is left to crypto/tls.

var (
	errHelloNotTLS    = errors.New("tls: connection did not start with a TLS handshake record")
	errHelloPlainHTTP = errors.New("tls: plain HTTP request on a TLS port")
	errHelloTooLarge  = errors.New("tls: ClientHello exceeds the size limit")
	errHelloBadRecord = errors.New("tls: malformed record in the first flight")
)

const (
	tlsRecordHeaderLen   = 5
	tlsRecordHandshake   = 0x16
	tlsHandshakeClientHi = 0x01
	tlsMaxPlaintextLen   = 1 << 14 // RFC 8446 §5.1: TLSPlaintext.length <= 2^14
)

// helloScanner frames the first flight incrementally. The event loop appends every
// read to one buffer and calls scan with all of it; scan resumes at the first record
// it has not finished, so a ClientHello trickled in tiny records costs O(bytes) in
// total rather than O(bytes²). The verdict for a byte stream does not depend on how
// it was cut into reads (FuzzTLSClientHelloFraming checks this).
type helloScanner struct {
	off     int     // offset of the first record not yet complete
	got     int     // handshake bytes carried by the complete records before off
	msgLen  int     // ClientHello body length, valid once haveLen
	haveLen bool    //
	hdr     [4]byte // the handshake message header, collected across records
}

// scan reports whether b, the whole first flight so far, holds a complete
// ClientHello. b must only ever grow by appending. max bounds the ClientHello
// message (header included); the caller bounds the bytes it buffers.
func (s *helloScanner) scan(b []byte, max int) (complete bool, err error) {
	if len(b) == 0 {
		return false, nil
	}
	if b[0] != tlsRecordHandshake {
		switch httpRequestPrefix(b) {
		case prefixYes:
			return false, errHelloPlainHTTP
		case prefixMaybe:
			return false, nil
		}
		return false, errHelloNotTLS
	}
	for {
		rec := b[s.off:]
		if len(rec) < tlsRecordHeaderLen {
			return false, nil
		}
		if rec[0] != tlsRecordHandshake {
			return false, errHelloBadRecord // the ClientHello must not be interleaved
		}
		if rec[1] != 0x03 || rec[2] > 0x04 {
			return false, errHelloNotTLS
		}
		n := int(rec[3])<<8 | int(rec[4])
		if n == 0 || n > tlsMaxPlaintextLen {
			return false, errHelloBadRecord
		}
		avail := len(rec) - tlsRecordHeaderLen
		take := min(n, avail)
		frag := rec[tlsRecordHeaderLen : tlsRecordHeaderLen+take]
		if s.got < len(s.hdr) {
			copy(s.hdr[s.got:], frag) // idempotent for a record that is still arriving
		}
		got := s.got + take
		if !s.haveLen && got >= len(s.hdr) {
			if s.hdr[0] != tlsHandshakeClientHi {
				return false, errHelloBadRecord
			}
			s.msgLen = int(s.hdr[1])<<16 | int(s.hdr[2])<<8 | int(s.hdr[3])
			s.haveLen = true
		}
		if s.haveLen {
			if s.msgLen+len(s.hdr) > max {
				return false, errHelloTooLarge
			}
			if got >= s.msgLen+len(s.hdr) {
				return true, nil
			}
		}
		if avail < n {
			return false, nil // the record itself is still arriving
		}
		s.got = got
		s.off += tlsRecordHeaderLen + n
	}
}

// scanClientHello is helloScanner.scan on a fresh scanner.
func scanClientHello(b []byte, max int) (complete bool, err error) {
	var s helloScanner
	return s.scan(b, max)
}

type prefixMatch uint8

const (
	prefixNo prefixMatch = iota
	prefixMaybe
	prefixYes
)

// httpRequestPrefix reports whether b starts like an HTTP/1.x request line: yes once
// three bytes match a method, maybe while fewer bytes than that match one.
func httpRequestPrefix(b []byte) prefixMatch {
	for _, m := range [...]string{"GET ", "POST ", "PUT ", "HEAD ", "DELETE ", "OPTIONS ", "PATCH ", "CONNECT ", "TRACE "} {
		n := min(len(b), len(m))
		if string(b[:n]) != m[:n] {
			continue
		}
		if n >= 3 {
			return prefixYes
		}
		return prefixMaybe
	}
	return prefixNo
}

// looksLikeHTTP reports whether b starts like an HTTP/1.x request line.
func looksLikeHTTP(b []byte) bool { return httpRequestPrefix(b) == prefixYes }

// tlsAlertHandshakeFailure is a plaintext fatal handshake_failure alert, sent before a
// handshake is refused for admission (rate or concurrency), so the client sees a TLS
// error instead of a reset.
var tlsAlertHandshakeFailure = []byte{0x15, 0x03, 0x03, 0x00, 0x02, 0x02, 0x28}
