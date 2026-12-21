package middleware

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

// jwt_verify.go — asymmetric JWT verification against a KeySource.
//
// JWTVerifyMiddleware is the opt-in successor to JWTAuthMiddleware for tokens an
// identity provider signs: keys come from a KeySource (a rotating JWKS or a static
// set), any of EdDSA, ES256 and RS256 may be accepted at once, the key is chosen by
// the token's kid, and the result is a typed, immutable *Principal on the request.
// JWTAuthMiddleware is unchanged.
//
// # What is checked, in order
//
//  1. Shape: three base64url segments, nothing outside the base64url alphabet, the
//     configured size cap (MaxTokenBytes), canonical (strict) base64.
//  2. Header: valid JSON object; "alg" one of the allowed algorithms (never "none",
//     never an HMAC); no "crit" (no extension is understood, RFC 7515 §4.1.11), no
//     "b64" (RFC 7797 changes the signing input), no JWE members ("enc", "zip"), no
//     nested JWT ("cty": "JWT"); "typ" when ExpectedType is set.
//  3. Key: KeySource.LookupKey(kid, alg) — the key must be bound to that exact alg.
//  4. Signature, over the exact bytes received.
//  5. Claims, only after the signature: "exp" required and in the future, "nbf" and
//     "iat" not in the future, all within Leeway; "iss" and "aud" against the
//     configured lists; MaxTokenAge against "iat"; RequiredScopes.
//
// Every rejection is a sentinel error OnUnauthorized can tell apart with errors.Is,
// and none of them is ever written to the response body.

// Verification errors.
var (
	ErrTokenMalformed     = errors.New("jwt: malformed token")
	ErrTokenTooLarge      = errors.New("jwt: token exceeds the size limit")
	ErrTokenAlgorithm     = errors.New("jwt: algorithm not allowed")
	ErrTokenHeader        = errors.New("jwt: unsupported token header")
	ErrTokenType          = errors.New("jwt: unexpected token type")
	ErrTokenSignature     = errors.New("jwt: signature verification failed")
	ErrTokenExpired       = errors.New("jwt: token expired")
	ErrTokenNoExpiry      = errors.New("jwt: token has no exp claim")
	ErrTokenNotYetValid   = errors.New("jwt: token not valid yet")
	ErrTokenIssuedFuture  = errors.New("jwt: token issued in the future")
	ErrTokenTooOld        = errors.New("jwt: token older than MaxTokenAge")
	ErrTokenIssuer        = errors.New("jwt: issuer not accepted")
	ErrTokenAudience      = errors.New("jwt: audience not accepted")
	ErrTokenClaims        = errors.New("jwt: malformed claims")
	ErrInsufficientScope  = errors.New("jwt: insufficient scope")
	ErrPrincipalRejected  = errors.New("auth: principal rejected")
	errTokenNoKeySource   = errors.New("jwt: JWTVerifyOptions.Keys is required")
	defaultJWTAlgorithms  = []string{AlgEdDSA, AlgES256, AlgRS256}
	jwtVerifyInstalled    atomic.Bool
	jwtVerifyFactsHandle  atomic.Pointer[jwtVerifyFacts]
	jwtVerifySourceHandle atomic.Pointer[keySourceHolder]
)

const (
	defaultMaxTokenBytes = 8 << 10
	// maxJWTHeaderBytes bounds the decoded protected header. Real headers are tens
	// of bytes; a header carrying an x5c chain is the largest legitimate one.
	maxJWTHeaderBytes = 2 << 10
)

// JWTVerifyOptions configures JWTVerifyMiddleware.
type JWTVerifyOptions struct {
	// Keys resolves verification keys. Required. Use NewJWKSKeySource for an identity
	// provider's JWKS endpoint, NewStaticKeySource for keys you hold.
	Keys KeySource

	// Algorithms are the accepted "alg" values: any of AlgEdDSA, AlgES256, AlgRS256.
	// Default all three. Anything else — "none", HS256 — is refused at construction.
	Algorithms []string

	// Issuers, when non-empty, requires "iss" to equal one of them exactly.
	Issuers []string

	// Audiences, when non-empty, requires "aud" to contain one of them. Set it for
	// any identity provider shared with other applications: without it a token the
	// provider issued to another application verifies here.
	Audiences []string

	// Leeway is the clock skew tolerated on exp, nbf and iat. Default 0.
	Leeway time.Duration

	// MaxTokenAge, when set, refuses tokens whose "iat" is older than this, and
	// requires an "iat".
	MaxTokenAge time.Duration

	// ExpectedType, when set, requires the "typ" header to match it (case-insensitive,
	// "application/" optional), e.g. "at+jwt" for RFC 9068 access tokens.
	ExpectedType string

	// RequiredScopes must all be granted ("scope" claim, space-separated, or "scp").
	// A token without them is answered 403 insufficient_scope.
	RequiredScopes []string

	// MaxTokenBytes caps the token length. Default 8 KiB.
	MaxTokenBytes int

	// TokenLookup extracts the token. Default: "Authorization: Bearer <token>".
	TokenLookup func(ctx *breeze.Context) (string, error)

	// Claims, when set, turns a verified token into the principal stored on the
	// request, or refuses it (the error goes to OnUnauthorized, as a 403). Default: a
	// *Principal built from the registered claims.
	Claims func(ctx *breeze.Context, token *VerifiedToken) (any, error)

	// ContextKey, when set, also stores the principal with ctx.Set(ContextKey, ...).
	// The principal is always available through ctx.Principal() / PrincipalFrom, which
	// costs no allocation; the store costs one map per request.
	ContextKey string

	// OnUnauthorized answers a rejected request. Default: 401 (403 for scope or
	// principal refusals) with an RFC 6750 WWW-Authenticate challenge.
	OnUnauthorized func(ctx *breeze.Context, err error)

	// CacheSize, when above zero, keeps up to that many verified tokens so a client
	// that repeats its token skips the signature check until the token's exp. A
	// cached token is re-checked against the key source on every use, so revoking or
	// rotating out its key takes effect immediately.
	CacheSize int

	// Events receives events.AuthenticationFailed for each rejection.
	Events *events.Bus

	// Now is the clock; tests replace it. Default time.Now.
	Now func() time.Time
}

// VerifiedToken is a token whose signature and claims have been verified. It is
// immutable and may be shared between requests.
type VerifiedToken struct {
	alg      algID
	hdrKid   string // the token's own "kid" ("" when absent): what cache re-checks look up
	typ      string
	sub      string
	iss      string
	jti      string
	scope    string
	clientID string
	aud      []string
	scp      []string
	exp      float64
	nbf      float64
	iat      float64
	hasNbf   bool
	hasIat   bool
	claims   string
	key      *VerificationKey
}

// Algorithm returns the verified "alg".
func (t *VerifiedToken) Algorithm() string { return t.alg.String() }

// KeyID returns the id of the key that verified the token.
func (t *VerifiedToken) KeyID() string { return t.key.kid }

// Type returns the "typ" header.
func (t *VerifiedToken) Type() string { return t.typ }

// Subject returns "sub".
func (t *VerifiedToken) Subject() string { return t.sub }

// Issuer returns "iss".
func (t *VerifiedToken) Issuer() string { return t.iss }

// ID returns "jti".
func (t *VerifiedToken) ID() string { return t.jti }

// ClientID returns "client_id" (RFC 9068).
func (t *VerifiedToken) ClientID() string { return t.clientID }

// Scope returns the "scope" claim as sent (space-separated).
func (t *VerifiedToken) Scope() string { return t.scope }

// Audience returns a copy of "aud".
func (t *VerifiedToken) Audience() []string { return append([]string(nil), t.aud...) }

// ExpiresAt returns "exp".
func (t *VerifiedToken) ExpiresAt() time.Time { return numericTime(t.exp) }

// NotBefore returns "nbf", or the zero time.
func (t *VerifiedToken) NotBefore() time.Time {
	if !t.hasNbf {
		return time.Time{}
	}
	return numericTime(t.nbf)
}

// IssuedAt returns "iat", or the zero time.
func (t *VerifiedToken) IssuedAt() time.Time {
	if !t.hasIat {
		return time.Time{}
	}
	return numericTime(t.iat)
}

// RawClaims returns the claims JSON exactly as signed.
func (t *VerifiedToken) RawClaims() string { return t.claims }

// DecodeClaims unmarshals the claims into v, for claims beyond the registered ones
// (roles, tenant, email...).
func (t *VerifiedToken) DecodeClaims(v any) error {
	return json.Unmarshal(stringBytes(t.claims), v)
}

func numericTime(f float64) time.Time {
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9))
}

// asymVerifier holds the compiled options.
type asymVerifier struct {
	keys          KeySource
	allowed       [algCount]bool
	issuers       []string
	audiences     []string
	leeway        float64
	maxAge        float64
	expectedType  string
	scopes        []string
	maxTokenBytes int
	now           func() time.Time
	cache         *tokenCache
	headers       headerCache
}

func newAsymVerifier(opts *JWTVerifyOptions) (*asymVerifier, error) {
	if opts.Keys == nil {
		return nil, errTokenNoKeySource
	}
	v := &asymVerifier{
		keys:          opts.Keys,
		issuers:       append([]string(nil), opts.Issuers...),
		audiences:     append([]string(nil), opts.Audiences...),
		leeway:        opts.Leeway.Seconds(),
		maxAge:        opts.MaxTokenAge.Seconds(),
		expectedType:  normalizeTyp(opts.ExpectedType),
		scopes:        append([]string(nil), opts.RequiredScopes...),
		maxTokenBytes: opts.MaxTokenBytes,
		now:           opts.Now,
	}
	if opts.Leeway < 0 || opts.MaxTokenAge < 0 {
		return nil, errors.New("jwt: Leeway and MaxTokenAge must not be negative")
	}
	algs := opts.Algorithms
	if len(algs) == 0 {
		algs = defaultJWTAlgorithms
	}
	for _, a := range algs {
		id := parseAlgID(a)
		if id == algInvalid {
			return nil, errors.New("jwt: algorithm " + strconv.Quote(a) + " is not supported; use EdDSA, ES256 or RS256")
		}
		v.allowed[id] = true
	}
	if v.maxTokenBytes <= 0 {
		v.maxTokenBytes = defaultMaxTokenBytes
	}
	if v.now == nil {
		v.now = time.Now
	}
	if opts.CacheSize > 0 {
		v.cache = newTokenCache(opts.CacheSize)
	}
	return v, nil
}

func normalizeTyp(t string) string {
	t = strings.ToLower(strings.TrimSpace(t))
	return strings.TrimPrefix(t, "application/")
}

// typMatches compares a "typ" header with a normalized expected value without
// allocating: media types are case-insensitive and "application/" may be omitted
// (RFC 7515 §4.1.9).
func typMatches(got, want string) bool {
	const app = "application/"
	if len(got) > len(app) && strings.EqualFold(got[:len(app)], app) {
		got = got[len(app):]
	}
	return strings.EqualFold(got, want)
}

// internTyp returns a heap copy of a "typ" value, without allocating for the values
// nearly every token carries.
func internTyp(t string) string {
	switch {
	case t == "":
		return ""
	case t == "JWT":
		return "JWT"
	case strings.EqualFold(t, "at+jwt"):
		return "at+jwt"
	}
	return strings.Clone(t)
}

// nowSeconds is the verifier's clock as fractional Unix seconds.
func (v *asymVerifier) nowSeconds() float64 {
	return float64(v.now().UnixNano()) / 1e9
}

// verify verifies token and returns the verified token. It is the middleware's
// whole decision minus the HTTP; exported through VerifyJWT for non-HTTP callers.
func (v *asymVerifier) verify(token string) (*VerifiedToken, error) {
	if len(token) > v.maxTokenBytes {
		return nil, ErrTokenTooLarge
	}
	// One pass: find both dots and refuse anything outside the base64url alphabet.
	// base64's decoder would otherwise skip '\r' and '\n', letting two different
	// strings decode to the same token.
	dot1, dot2 := -1, -1
	for i := 0; i < len(token); i++ {
		ch := token[i]
		if ch == '.' {
			if dot1 < 0 {
				dot1 = i
			} else if dot2 < 0 {
				dot2 = i
			} else {
				return nil, ErrTokenMalformed
			}
			continue
		}
		if !isBase64URL(ch) {
			return nil, ErrTokenMalformed
		}
	}
	if dot1 <= 0 || dot2 <= dot1+1 || dot2 == len(token)-1 {
		return nil, ErrTokenMalformed
	}
	headerB64 := token[:dot1]
	claimsB64 := token[dot1+1 : dot2]
	sigB64 := token[dot2+1:]

	// Header. Tokens from one issuer key share one header segment byte for byte,
	// so a parsed header is cached under that segment once its signature has
	// verified; after the first token from a key, the header costs a map lookup.
	hdr := v.headers.get(headerB64)
	fresh := hdr == nil
	if fresh {
		if base64.RawURLEncoding.DecodedLen(len(headerB64)) > maxJWTHeaderBytes {
			return nil, ErrTokenHeader
		}
		var hbuf [maxJWTHeaderBytes]byte
		hn, err := b64Strict.Decode(hbuf[:], stringBytes(headerB64))
		if err != nil {
			return nil, ErrTokenMalformed
		}
		h, err := parseJWSHeader(hbuf[:hn])
		if err != nil {
			return nil, err
		}
		// kid and typ are views into hbuf: copy them before anything can keep them.
		hdr = &parsedHeader{alg: h.alg, kid: strings.Clone(h.kid), typ: internTyp(h.typ)}
	}
	if hdr.alg == algInvalid || !v.allowed[hdr.alg] {
		return nil, ErrTokenAlgorithm
	}
	if v.expectedType != "" && !typMatches(hdr.typ, v.expectedType) {
		return nil, ErrTokenType
	}

	key, err := v.keys.LookupKey(hdr.kid, hdr.alg.String())
	if err != nil {
		return nil, err
	}
	if key == nil || key.alg != hdr.alg { // a KeySource that ignored the algorithm it was asked for
		return nil, ErrTokenAlgorithm
	}

	// Signature over the exact bytes received.
	var sbuf [maxRSAKeyBits / 8]byte
	if base64.RawURLEncoding.DecodedLen(len(sigB64)) > len(sbuf) {
		return nil, ErrTokenSignature
	}
	sn, err := b64Strict.Decode(sbuf[:], stringBytes(sigB64))
	if err != nil {
		return nil, ErrTokenMalformed
	}
	if !verifyJWSSignature(key, stringBytes(token[:dot2]), sbuf[:sn]) {
		return nil, ErrTokenSignature
	}
	if fresh {
		v.headers.put(headerB64, hdr)
	}

	// Claims: one allocation, which every claim string then views.
	cb := make([]byte, base64.RawURLEncoding.DecodedLen(len(claimsB64)))
	cn, err := b64Strict.Decode(cb, stringBytes(claimsB64))
	if err != nil {
		return nil, ErrTokenMalformed
	}
	t := &VerifiedToken{alg: hdr.alg, hdrKid: hdr.kid, typ: hdr.typ, key: key, claims: bytesView(cb[:cn])}
	if err := parseJWTClaims(cb[:cn], t); err != nil {
		return nil, err
	}
	if err := v.checkClaims(t, v.nowSeconds()); err != nil {
		return nil, err
	}
	return t, nil
}

// checkClaims applies the time, issuer and audience rules.
func (v *asymVerifier) checkClaims(t *VerifiedToken, now float64) error {
	if t.exp == 0 {
		return ErrTokenNoExpiry
	}
	if now >= t.exp+v.leeway {
		return ErrTokenExpired
	}
	if t.hasNbf && now < t.nbf-v.leeway {
		return ErrTokenNotYetValid
	}
	if t.hasIat && t.iat > now+v.leeway {
		return ErrTokenIssuedFuture
	}
	if v.maxAge > 0 && (!t.hasIat || now-t.iat > v.maxAge+v.leeway) {
		return ErrTokenTooOld
	}
	if len(v.issuers) > 0 && !inList(t.iss, v.issuers) {
		return ErrTokenIssuer
	}
	if len(v.audiences) > 0 {
		ok := false
		for _, a := range t.aud {
			if inList(a, v.audiences) {
				ok = true
				break
			}
		}
		if !ok {
			return ErrTokenAudience
		}
	}
	return nil
}

// stillValid re-applies the time rules to a cached token. Only exp can change the
// answer: nbf and iat were in the past when the token was cached and stay there.
func (v *asymVerifier) stillValid(t *VerifiedToken, now float64) bool {
	return now < t.exp+v.leeway && (v.maxAge <= 0 || now-t.iat <= v.maxAge+v.leeway)
}

var b64Strict = base64.RawURLEncoding.Strict()

func isBase64URL(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// verifyJWSSignature checks sig over input with key.
func verifyJWSSignature(key *VerificationKey, input, sig []byte) bool {
	switch key.alg {
	case algEdDSA:
		return len(sig) == ed25519.SignatureSize && ed25519.Verify(key.ed, input, sig)
	case algES256:
		// JWS carries ECDSA as fixed-width r||s (RFC 7518 §3.4). crypto/ecdsa takes
		// ASN.1, and VerifyASN1 avoids the big.Int round trip ecdsa.Verify makes, so
		// the 64 bytes are re-encoded as DER on the stack.
		if len(sig) != 64 {
			return false
		}
		digest := sha256.Sum256(input)
		var der [72]byte
		return ecdsa.VerifyASN1(key.ec, digest[:], ecdsaRawToDER(der[:0], sig[:32], sig[32:]))
	case algRS256:
		if len(sig) != key.rs.Size() {
			return false
		}
		digest := sha256.Sum256(input)
		return rsa.VerifyPKCS1v15(key.rs, crypto.SHA256, digest[:], sig) == nil
	}
	return false
}

// ecdsaRawToDER encodes SEQUENCE { INTEGER r, INTEGER s } minimally.
func ecdsaRawToDER(dst, r, s []byte) []byte {
	r = trimLeadingZeros(r)
	s = trimLeadingZeros(s)
	rl := len(r)
	if rl == 0 || r[0]&0x80 != 0 {
		rl++
	}
	sl := len(s)
	if sl == 0 || s[0]&0x80 != 0 {
		sl++
	}
	dst = append(dst, 0x30, byte(2+rl+2+sl))
	dst = appendDERInt(dst, r, rl)
	return appendDERInt(dst, s, sl)
}

func appendDERInt(dst, v []byte, l int) []byte {
	dst = append(dst, 0x02, byte(l))
	if l > len(v) {
		dst = append(dst, 0)
	}
	return append(dst, v...)
}

func trimLeadingZeros(b []byte) []byte {
	for len(b) > 0 && b[0] == 0 {
		b = b[1:]
	}
	return b
}

// jwsHeader is the part of the protected header the verifier acts on. kid and typ
// view the decode buffer and must be copied before they outlive it.
type jwsHeader struct {
	alg algID
	kid string
	typ string
}

const (
	hdrAlg = 1 << iota
	hdrKid
	hdrTyp
)

// parseJWSHeader parses and vets the protected header.
func parseJWSHeader(b []byte) (jwsHeader, error) {
	var h jwsHeader
	c := jsonCursor{b: b}
	if !c.beginObject() {
		return h, ErrTokenMalformed
	}
	seen := 0
	for {
		key, esc, done, ok := c.nextKey()
		if !ok {
			return h, ErrTokenMalformed
		}
		if done {
			break
		}
		switch {
		case keyIs(key, esc, "alg"):
			if seen&hdrAlg != 0 {
				return h, ErrTokenHeader
			}
			seen |= hdrAlg
			s, ok := c.stringValue()
			if !ok {
				return h, ErrTokenMalformed
			}
			h.alg = parseAlgID(s)
			if h.alg == algInvalid {
				return h, ErrTokenAlgorithm
			}
		case keyIs(key, esc, "kid"):
			if seen&hdrKid != 0 {
				return h, ErrTokenHeader
			}
			seen |= hdrKid
			s, ok := c.stringValue()
			if !ok {
				return h, ErrTokenMalformed
			}
			h.kid = s
		case keyIs(key, esc, "typ"):
			if seen&hdrTyp != 0 {
				return h, ErrTokenHeader
			}
			seen |= hdrTyp
			s, ok := c.stringValue()
			if !ok {
				return h, ErrTokenMalformed
			}
			h.typ = s
		case keyIs(key, esc, "crit"), keyIs(key, esc, "b64"), keyIs(key, esc, "enc"), keyIs(key, esc, "zip"):
			// No extension is understood (crit), RFC 7797 unencoded payloads change the
			// signing input (b64), and enc/zip mean JWE: refusing them all is what
			// RFC 7515 §4.1.11 asks for and closes JWS/JWE confusion.
			return h, ErrTokenHeader
		case keyIs(key, esc, "cty"):
			s, ok := c.stringValue()
			if !ok {
				return h, ErrTokenMalformed
			}
			if strings.EqualFold(s, "JWT") {
				return h, ErrTokenHeader // nested JWTs are not supported
			}
		default:
			// jku, jwk, x5u, x5c and friends are ignored on purpose: a key the token
			// names or carries is a key the attacker chose.
			if !c.skipValue(1) {
				return h, ErrTokenMalformed
			}
		}
	}
	if !c.end() {
		return h, ErrTokenMalformed
	}
	if seen&hdrAlg == 0 {
		return h, ErrTokenAlgorithm
	}
	return h, nil
}

const (
	clIss = 1 << iota
	clSub
	clAud
	clExp
	clNbf
	clIat
	clJti
	clScope
	clScp
	clClientID
)

// parseJWTClaims fills the registered claims of t from the claims JSON.
func parseJWTClaims(b []byte, t *VerifiedToken) error {
	c := jsonCursor{b: b}
	if !c.beginObject() {
		return ErrTokenClaims
	}
	seen := 0
	once := func(bit int) bool {
		if seen&bit != 0 {
			return false
		}
		seen |= bit
		return true
	}
	for {
		key, esc, done, ok := c.nextKey()
		if !ok {
			return ErrTokenClaims
		}
		if done {
			break
		}
		var good bool
		switch {
		case keyIs(key, esc, "iss"):
			good = once(clIss)
			t.iss, ok = c.stringValue()
		case keyIs(key, esc, "sub"):
			good = once(clSub)
			t.sub, ok = c.stringValue()
		case keyIs(key, esc, "jti"):
			good = once(clJti)
			t.jti, ok = c.stringValue()
		case keyIs(key, esc, "client_id"):
			good = once(clClientID)
			t.clientID, ok = c.stringValue()
		case keyIs(key, esc, "scope"):
			good = once(clScope)
			t.scope, ok = c.stringValue()
		case keyIs(key, esc, "aud"):
			good = once(clAud)
			t.aud, ok = c.stringOrList()
		case keyIs(key, esc, "scp"):
			good = once(clScp)
			t.scp, ok = c.stringOrList()
		case keyIs(key, esc, "exp"):
			good = once(clExp)
			t.exp, ok = c.numericDate()
			if ok && t.exp == 0 {
				ok = false // exp 0 is 1970: never a real expiry, and 0 means "absent" here
			}
		case keyIs(key, esc, "nbf"):
			good = once(clNbf)
			t.nbf, ok = c.numericDate()
			t.hasNbf = true
		case keyIs(key, esc, "iat"):
			good = once(clIat)
			t.iat, ok = c.numericDate()
			t.hasIat = true
		default:
			good, ok = true, c.skipValue(1)
		}
		if !good || !ok {
			return ErrTokenClaims
		}
	}
	if !c.end() {
		return ErrTokenClaims
	}
	return nil
}

// numericDate reads a NumericDate (RFC 7519 §2): a JSON number of seconds.
func (c *jsonCursor) numericDate() (float64, bool) {
	raw, ok := c.readNumber()
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(bytesView(raw), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || f < 0 || f > 1e13 {
		return 0, false
	}
	return f, true
}

// stringOrList reads a string or an array of strings (the shape of "aud" and "scp").
func (c *jsonCursor) stringOrList() ([]string, bool) {
	c.skipWS()
	if c.i < len(c.b) && c.b[c.i] == '"' {
		s, ok := c.stringValue()
		if !ok {
			return nil, false
		}
		return []string{s}, true
	}
	if c.i >= len(c.b) || c.b[c.i] != '[' {
		return nil, false
	}
	c.i++
	// Count first so the slice is allocated once at its final size.
	save := c.i
	n := 0
	c.skipWS()
	if c.i < len(c.b) && c.b[c.i] == ']' {
		c.i++
		return []string{}, true
	}
	for {
		c.skipWS()
		if _, _, ok := c.readString(); !ok {
			return nil, false
		}
		n++
		if n > 64 {
			return nil, false
		}
		c.skipWS()
		if c.i >= len(c.b) {
			return nil, false
		}
		if c.b[c.i] == ']' {
			break
		}
		if c.b[c.i] != ',' {
			return nil, false
		}
		c.i++
	}
	c.i = save
	out := make([]string, 0, n)
	for len(out) < n {
		c.skipWS()
		s, ok := c.stringValue()
		if !ok {
			return nil, false
		}
		out = append(out, s)
		c.skipWS()
		c.i++ // ',' or the final ']', both checked above
	}
	return out, true
}

// principalFor builds the default principal of a verified token.
func principalFor(t *VerifiedToken) *Principal {
	p := &Principal{
		Method:    AuthMethodJWT,
		Subject:   t.sub,
		Issuer:    t.iss,
		KeyID:     t.key.kid,
		TokenID:   t.jti,
		ExpiresAt: numericTime(t.exp),
		audience:  t.aud,
		scopeStr:  t.scope,
		scopes:    t.scp,
		token:     t,
	}
	return p
}

// VerifyJWT verifies a token outside an HTTP request — a WebSocket message, a queue
// payload — with the same rules as the middleware. opts.Keys is required; the HTTP
// fields (TokenLookup, OnUnauthorized, Claims, ContextKey, Events) are ignored.
// Build the verifier once with NewJWTVerifier when verifying many tokens.
func VerifyJWT(token string, opts JWTVerifyOptions) (*VerifiedToken, error) {
	opts.CacheSize = 0
	v, err := newAsymVerifier(&opts)
	if err != nil {
		return nil, err
	}
	return v.verify(token)
}

// JWTVerifier verifies tokens with fixed options. It is safe for concurrent use.
type JWTVerifier struct{ v *asymVerifier }

// NewJWTVerifier compiles opts for repeated verification. CacheSize applies.
func NewJWTVerifier(opts JWTVerifyOptions) (*JWTVerifier, error) {
	v, err := newAsymVerifier(&opts)
	if err != nil {
		return nil, err
	}
	return &JWTVerifier{v: v}, nil
}

// Verify verifies token (through the cache when one is configured).
func (j *JWTVerifier) Verify(token string) (*VerifiedToken, error) {
	e, err := j.v.verifyCached(token)
	if err != nil {
		return nil, err
	}
	return e.tok, nil
}

// verifyCached verifies through the cache when there is one. A hit is still checked
// against the clock and against the key source: a key that has been rotated out or
// removed invalidates every cached token it verified.
func (v *asymVerifier) verifyCached(token string) (*tokenEntry, error) {
	if v.cache != nil {
		if e := v.cache.get(token); e != nil {
			if v.stillValid(e.tok, v.nowSeconds()) {
				if k, err := v.keys.LookupKey(e.tok.hdrKid, e.tok.alg.String()); err == nil && k == e.tok.key {
					return e, nil
				}
			}
			v.cache.remove(token)
		}
	}
	t, err := v.verify(token)
	if err != nil {
		return nil, err
	}
	e := &tokenEntry{tok: t, principal: principalFor(t)}
	if v.cache != nil {
		v.cache.put(token, e)
	}
	return e, nil
}

// JWTVerifyMiddleware authenticates requests with asymmetric JWTs. See
// JWTVerifyOptions; it panics on options that cannot work (no key source, an
// unsupported algorithm), at startup, as JWTAuthMiddleware does.
func JWTVerifyMiddleware(opts JWTVerifyOptions) breeze.HandlerFunc {
	v, err := newAsymVerifier(&opts)
	if err != nil {
		panic("breeze/middleware: JWTVerifyMiddleware: " + err.Error())
	}
	lookup := opts.TokenLookup
	if lookup == nil {
		lookup = bearerToken
	}
	onUnauth := opts.OnUnauthorized
	if onUnauth == nil {
		onUnauth = defaultVerifyUnauthorized
	}
	hook, key, bus := opts.Claims, opts.ContextKey, opts.Events

	jwtVerifyInstalled.Store(true)
	jwtVerifyFactsHandle.Store(factsFor(&opts, v))
	jwtVerifySourceHandle.Store(&keySourceHolder{src: opts.Keys})

	reject := func(ctx *breeze.Context, err error) {
		onUnauth(ctx, err)
		jwtVerifyCounter.Miss()
		if bus != nil && events.HasAudienceBus[events.AuthenticationFailed](bus) {
			publishAuthFailureMethod(bus, ctx, "jwt", verifyFailureReason(err))
		}
	}

	return func(ctx *breeze.Context) error {
		token, err := lookup(ctx)
		if err != nil {
			reject(ctx, err)
			return nil
		}
		e, err := v.verifyCached(token)
		if err != nil {
			reject(ctx, err)
			return nil
		}
		if len(v.scopes) > 0 && !e.principal.HasAllScopes(v.scopes) {
			reject(ctx, ErrInsufficientScope)
			return nil
		}
		var principal any = e.principal
		if hook != nil {
			p, err := hook(ctx, e.tok)
			if err != nil {
				reject(ctx, errors.Join(ErrPrincipalRejected, err))
				return nil
			}
			principal = p
		}
		ctx.SetPrincipal(principal)
		if key != "" {
			ctx.Set(key, principal)
		}
		jwtVerifyCounter.Hit()
		return ctx.Next()
	}
}

// bearerToken reads "Authorization: Bearer <token>" (scheme case-insensitive).
func bearerToken(ctx *breeze.Context) (string, error) {
	tok, _, err := DefaultTokenLookup(ctx)
	return tok, err
}

// defaultVerifyUnauthorized answers with the RFC 6750 challenge for the failure.
func defaultVerifyUnauthorized(ctx *breeze.Context, err error) {
	switch {
	case errors.Is(err, ErrInsufficientScope):
		ctx.Status(403)
		ctx.SetHeader("WWW-Authenticate", `Bearer error="insufficient_scope"`)
		_ = ctx.WriteString("Forbidden")
		return
	case errors.Is(err, ErrPrincipalRejected):
		ctx.Status(403)
		_ = ctx.WriteString("Forbidden")
		return
	case errors.Is(err, ErrNoToken):
		ctx.Status(401)
		ctx.SetHeader("WWW-Authenticate", "Bearer")
	case errors.Is(err, ErrMalformedAuthorization):
		ctx.Status(401)
		ctx.SetHeader("WWW-Authenticate", `Bearer error="invalid_request"`)
	default:
		ctx.Status(401)
		ctx.SetHeader("WWW-Authenticate", `Bearer error="invalid_token"`)
	}
	_ = ctx.WriteString("Unauthorized")
}

// verifyFailureReason is a fixed phrase per failure, safe for logs and the dashboard.
func verifyFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrNoToken):
		return "no token presented"
	case errors.Is(err, ErrMalformedAuthorization):
		return "malformed authorization header"
	case errors.Is(err, ErrTokenExpired):
		return "token expired"
	case errors.Is(err, ErrTokenNotYetValid), errors.Is(err, ErrTokenIssuedFuture):
		return "token not valid yet"
	case errors.Is(err, ErrTokenAlgorithm):
		return "algorithm not allowed"
	case errors.Is(err, ErrUnknownKID), errors.Is(err, ErrKIDRequired):
		return "unknown signing key"
	case errors.Is(err, ErrKeysUnavailable):
		return "signing keys unavailable"
	case errors.Is(err, ErrTokenSignature):
		return "bad signature"
	case errors.Is(err, ErrTokenIssuer), errors.Is(err, ErrTokenAudience):
		return "issuer or audience not accepted"
	case errors.Is(err, ErrInsufficientScope):
		return "insufficient scope"
	case errors.Is(err, ErrPrincipalRejected):
		return "principal rejected"
	}
	return "invalid token"
}

// publishAuthFailureMethod emits AuthenticationFailed for any authenticator.
func publishAuthFailureMethod(bus *events.Bus, ctx *breeze.Context, method, reason string) {
	defer func() { _ = recover() }() // a listener's panic must not turn a 401 into a 500
	ip := ""
	if a := ctx.ClientIP(); a.IsValid() {
		ip = a.String()
	}
	_ = events.EmitBus(bus, events.AuthenticationFailed{
		Reason:    reason,
		Method:    method,
		RemoteIP:  ip,
		RequestID: strings.Clone(requestIDOf(ctx)),
		Time:      time.Now(),
	})
}
