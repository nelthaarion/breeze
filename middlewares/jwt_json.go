package middleware

import (
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// jwt_json.go — a strict, allocation-free reader for the two small JSON objects of a
// compact JWS: the protected header and the claims.
//
// # Why not encoding/json
//
// Three properties encoding/json does not have, and a token verifier wants:
//
//   - Member names are matched case-sensitively, as RFC 7515/7519 require.
//     encoding/json accepts "ALG" for a field tagged "alg", so it reads tokens no
//     other verifier would read the same way.
//   - A registered member that appears twice is an error, not "last one wins". A
//     header with two "alg" members is the textbook parser-differential input.
//   - Nothing is allocated to look at a value. Header and claim strings are views
//     into one buffer the verifier owns (or, for the header, a stack array), and a
//     verified token costs one allocation for all of its claim strings together.
//
// It is a validating parser: everything it skips is still checked against the JSON
// grammar, strings may not hold raw control characters, nesting is bounded, and
// trailing bytes after the object are refused. FuzzJWTJSON checks it against
// encoding/json.

const jsonMaxDepth = 16

type jsonCursor struct {
	b       []byte
	i       int
	members int
}

func (c *jsonCursor) skipWS() {
	for c.i < len(c.b) {
		switch c.b[c.i] {
		case ' ', '\t', '\n', '\r':
			c.i++
		default:
			return
		}
	}
}

// beginObject consumes the opening brace of an object.
func (c *jsonCursor) beginObject() bool {
	c.skipWS()
	if c.i < len(c.b) && c.b[c.i] == '{' {
		c.i++
		c.members = 0
		return true
	}
	return false
}

// nextKey advances to the next member of the object beginObject opened. It returns
// the member name as raw JSON string content (escaped reports backslashes in it),
// positioned at the value; done is true at the closing brace.
func (c *jsonCursor) nextKey() (key []byte, escaped, done, ok bool) {
	c.skipWS()
	if c.i >= len(c.b) {
		return nil, false, false, false
	}
	if c.b[c.i] == '}' {
		c.i++
		return nil, false, true, true
	}
	if c.members > 0 {
		if c.b[c.i] != ',' {
			return nil, false, false, false
		}
		c.i++
		c.skipWS()
	}
	key, escaped, ok = c.readString()
	if !ok {
		return nil, false, false, false
	}
	c.skipWS()
	if c.i >= len(c.b) || c.b[c.i] != ':' {
		return nil, false, false, false
	}
	c.i++
	c.skipWS()
	c.members++
	return key, escaped, false, true
}

// end reports whether only whitespace remains.
func (c *jsonCursor) end() bool {
	c.skipWS()
	return c.i == len(c.b)
}

// readString reads the JSON string at the cursor and returns its raw content.
func (c *jsonCursor) readString() (raw []byte, escaped, ok bool) {
	if c.i >= len(c.b) || c.b[c.i] != '"' {
		return nil, false, false
	}
	start := c.i + 1
	i := start
	for i < len(c.b) {
		ch := c.b[i]
		switch {
		case ch == '"':
			c.i = i + 1
			return c.b[start:i], escaped, true
		case ch == '\\':
			escaped = true
			if i+1 >= len(c.b) {
				return nil, false, false
			}
			switch c.b[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+6 > len(c.b) {
					return nil, false, false
				}
				for _, h := range c.b[i+2 : i+6] {
					if hexVal(h) < 0 {
						return nil, false, false
					}
				}
				i += 6
			default:
				return nil, false, false
			}
		case ch < 0x20:
			return nil, false, false
		default:
			i++
		}
	}
	return nil, false, false
}

// readNumber reads a JSON number and returns its text.
func (c *jsonCursor) readNumber() ([]byte, bool) {
	b, i := c.b, c.i
	start := i
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i >= len(b) {
		return nil, false
	}
	switch {
	case b[i] == '0':
		i++
	case b[i] >= '1' && b[i] <= '9':
		for i < len(b) && isDigit(b[i]) {
			i++
		}
	default:
		return nil, false
	}
	if i < len(b) && b[i] == '.' {
		i++
		if i >= len(b) || !isDigit(b[i]) {
			return nil, false
		}
		for i < len(b) && isDigit(b[i]) {
			i++
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		if i >= len(b) || !isDigit(b[i]) {
			return nil, false
		}
		for i < len(b) && isDigit(b[i]) {
			i++
		}
	}
	c.i = i
	return b[start:i], true
}

func (c *jsonCursor) literal(lit string) bool {
	if len(c.b)-c.i < len(lit) || string(c.b[c.i:c.i+len(lit)]) != lit {
		return false
	}
	c.i += len(lit)
	return true
}

// skipValue validates and skips one value of any type.
func (c *jsonCursor) skipValue(depth int) bool {
	if depth > jsonMaxDepth {
		return false
	}
	c.skipWS()
	if c.i >= len(c.b) {
		return false
	}
	switch c.b[c.i] {
	case '"':
		_, _, ok := c.readString()
		return ok
	case '{':
		c.i++
		c.skipWS()
		if c.i < len(c.b) && c.b[c.i] == '}' {
			c.i++
			return true
		}
		for {
			c.skipWS()
			if _, _, ok := c.readString(); !ok {
				return false
			}
			c.skipWS()
			if c.i >= len(c.b) || c.b[c.i] != ':' {
				return false
			}
			c.i++
			if !c.skipValue(depth + 1) {
				return false
			}
			c.skipWS()
			if c.i >= len(c.b) {
				return false
			}
			switch c.b[c.i] {
			case ',':
				c.i++
			case '}':
				c.i++
				return true
			default:
				return false
			}
		}
	case '[':
		c.i++
		c.skipWS()
		if c.i < len(c.b) && c.b[c.i] == ']' {
			c.i++
			return true
		}
		for {
			if !c.skipValue(depth + 1) {
				return false
			}
			c.skipWS()
			if c.i >= len(c.b) {
				return false
			}
			switch c.b[c.i] {
			case ',':
				c.i++
			case ']':
				c.i++
				return true
			default:
				return false
			}
		}
	case 't':
		return c.literal("true")
	case 'f':
		return c.literal("false")
	case 'n':
		return c.literal("null")
	}
	_, ok := c.readNumber()
	return ok
}

// stringValue reads a string value and returns it as a view, unescaping into a fresh
// allocation only when the JSON text used escapes. Invalid UTF-8 is refused.
func (c *jsonCursor) stringValue() (string, bool) {
	raw, escaped, ok := c.readString()
	if !ok {
		return "", false
	}
	if !escaped {
		if !utf8.Valid(raw) {
			return "", false
		}
		return bytesView(raw), true
	}
	out, ok := jsonUnescape(make([]byte, 0, len(raw)), raw)
	if !ok {
		return "", false
	}
	return bytesView(out), true
}

// keyIs reports whether the raw member name equals name, decoding escapes into a
// small stack buffer. A registered name spelled with escapes is still that name.
func keyIs(raw []byte, escaped bool, name string) bool {
	if !escaped {
		return string(raw) == name
	}
	if len(raw) > 6*len(name) {
		return false
	}
	var buf [64]byte
	out, ok := jsonUnescape(buf[:0], raw)
	return ok && string(out) == name
}

// jsonUnescape appends the decoded form of raw (JSON string content) to dst.
// It refuses invalid escapes, unpaired surrogates and invalid UTF-8.
func jsonUnescape(dst, raw []byte) ([]byte, bool) {
	for i := 0; i < len(raw); {
		ch := raw[i]
		if ch != '\\' {
			if ch < utf8.RuneSelf {
				dst = append(dst, ch)
				i++
				continue
			}
			r, size := utf8.DecodeRune(raw[i:])
			if r == utf8.RuneError && size <= 1 {
				return nil, false
			}
			dst = append(dst, raw[i:i+size]...)
			i += size
			continue
		}
		if i+1 >= len(raw) {
			return nil, false
		}
		switch raw[i+1] {
		case '"':
			dst = append(dst, '"')
		case '\\':
			dst = append(dst, '\\')
		case '/':
			dst = append(dst, '/')
		case 'b':
			dst = append(dst, '\b')
		case 'f':
			dst = append(dst, '\f')
		case 'n':
			dst = append(dst, '\n')
		case 'r':
			dst = append(dst, '\r')
		case 't':
			dst = append(dst, '\t')
		case 'u':
			r, ok := hex4(raw, i+2)
			if !ok {
				return nil, false
			}
			i += 6
			if utf16.IsSurrogate(r) {
				if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
					return nil, false
				}
				r2, ok := hex4(raw, i+2)
				if !ok {
					return nil, false
				}
				r = utf16.DecodeRune(r, r2)
				if r == utf8.RuneError {
					return nil, false
				}
				i += 6
			}
			dst = utf8.AppendRune(dst, r)
			continue
		default:
			return nil, false
		}
		i += 2
	}
	return dst, true
}

func hex4(b []byte, at int) (rune, bool) {
	if at+4 > len(b) {
		return 0, false
	}
	var r rune
	for _, h := range b[at : at+4] {
		v := hexVal(h)
		if v < 0 {
			return 0, false
		}
		r = r<<4 | rune(v)
	}
	return r, true
}

func hexVal(h byte) int {
	switch {
	case h >= '0' && h <= '9':
		return int(h - '0')
	case h >= 'a' && h <= 'f':
		return int(h-'a') + 10
	case h >= 'A' && h <= 'F':
		return int(h-'A') + 10
	}
	return -1
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// bytesView returns a string sharing b's memory. The caller guarantees b is never
// written again.
func bytesView(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

// stringBytes returns a read-only byte view of s. The callee must not write to it.
func stringBytes(s string) []byte {
	if s == "" {
		return nil
	}
	return unsafe.Slice(unsafe.StringData(s), len(s))
}
