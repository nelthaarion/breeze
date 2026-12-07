package breeze

import "unicode/utf8"

// wsUTF8Advance validates the not-yet-checked tail p of a text message that may
// still be growing, and reports how much of it is settled.
//
// RFC 6455 §8.1 requires a text message to be valid UTF-8 and §5.6 says an
// endpoint that receives anything else must fail the connection. Waiting for the
// last fragment to find that out is correct but not what a strict peer or the
// Autobahn suite expects: a fragment that already contains a sequence which can
// never become valid is a failure now, and the connection should not sit
// buffering the rest of a message it is going to refuse.
//
// The one thing a fragment boundary can legitimately do is cut a multi-byte rune
// in half, so a trailing sequence that is merely incomplete is not an error yet.
// n is how many leading bytes of p are complete, valid UTF-8; the caller keeps
// the remainder (at most utf8.UTFMax-1 bytes) and passes it again, with whatever
// follows it, next time. ok is false when p contains a sequence that is invalid
// whatever bytes come after.
//
// final marks the last fragment: nothing can complete a trailing partial rune
// any more, so it counts as invalid and n is always len(p) when ok is true.
//
// utf8.FullRune is what separates "incomplete" from "invalid": it returns false
// only for a proper prefix of a valid encoding, and true for an invalid one,
// which utf8.Valid then rejects. The bulk of p goes through utf8.Valid, which has
// an ASCII fast path, so the common case costs a few cycles per word.
func wsUTF8Advance(p []byte, final bool) (n int, ok bool) {
	cut := len(p)
	if !final {
		// A rune is at most four bytes, so an incomplete one can only begin in the
		// last three positions.
		lo := max(0, len(p)-(utf8.UTFMax-1))
		for i := len(p) - 1; i >= lo; i-- {
			if p[i]&0xC0 != 0x80 { // a start byte, not a continuation byte
				if !utf8.FullRune(p[i:]) {
					cut = i
				}
				break
			}
		}
	}
	if !utf8.Valid(p[:cut]) {
		return 0, false
	}
	return cut, true
}
