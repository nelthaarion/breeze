package middleware

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	jwtlib "github.com/golang-jwt/jwt/v5"
	"github.com/nelthaarion/breeze/v2"
)

// testKeys are generated once per test binary: RSA key generation is slow.
type testKeyPair struct {
	edPriv ed25519.PrivateKey
	ecPriv *ecdsa.PrivateKey
	rsPriv *rsa.PrivateKey
}

var (
	testKeysOnce sync.Once
	testKeysA    testKeyPair
	testKeysB    testKeyPair
)

func keys(t testing.TB) (a, b testKeyPair) {
	t.Helper()
	testKeysOnce.Do(func() {
		gen := func() testKeyPair {
			_, ed, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				panic(err)
			}
			ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				panic(err)
			}
			rs, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			return testKeyPair{ed, ec, rs}
		}
		testKeysA, testKeysB = gen(), gen()
	})
	return testKeysA, testKeysB
}

func (p testKeyPair) verificationKeys(prefix string) []*VerificationKey {
	return []*VerificationKey{
		MustVerificationKey(prefix+"-ed", AlgEdDSA, p.edPriv.Public()),
		MustVerificationKey(prefix+"-ec", AlgES256, &p.ecPriv.PublicKey),
		MustVerificationKey(prefix+"-rs", AlgRS256, &p.rsPriv.PublicKey),
	}
}

// signTest signs claims with golang-jwt, an implementation independent of the
// verifier under test.
func signTest(t testing.TB, p testKeyPair, alg, kid string, claims jwtlib.MapClaims) string {
	t.Helper()
	var method jwtlib.SigningMethod
	var key any
	switch alg {
	case AlgEdDSA:
		method, key = jwtlib.SigningMethodEdDSA, p.edPriv
	case AlgES256:
		method, key = jwtlib.SigningMethodES256, p.ecPriv
	case AlgRS256:
		method, key = jwtlib.SigningMethodRS256, p.rsPriv
	default:
		t.Fatalf("bad alg %s", alg)
	}
	tok := jwtlib.NewWithClaims(method, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	s, err := tok.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// signRaw builds a token from an arbitrary header and claims JSON, signed with the
// given algorithm's key from p (or with sig when sig is non-nil).
func signRaw(t testing.TB, p testKeyPair, alg, header, claims string) string {
	t.Helper()
	enc := base64.RawURLEncoding
	input := enc.EncodeToString([]byte(header)) + "." + enc.EncodeToString([]byte(claims))
	var method jwtlib.SigningMethod
	var key any
	switch alg {
	case AlgEdDSA:
		method, key = jwtlib.SigningMethodEdDSA, p.edPriv
	case AlgES256:
		method, key = jwtlib.SigningMethodES256, p.ecPriv
	case AlgRS256:
		method, key = jwtlib.SigningMethodRS256, p.rsPriv
	}
	sig, err := method.Sign(input, key)
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + enc.EncodeToString(sig)
}

var fixedNow = time.Unix(1_800_000_000, 0)

func baseClaims() jwtlib.MapClaims {
	return jwtlib.MapClaims{
		"iss":   "https://idp.example",
		"sub":   "user-42",
		"aud":   "orders-api",
		"exp":   fixedNow.Add(time.Hour).Unix(),
		"iat":   fixedNow.Add(-time.Minute).Unix(),
		"scope": "orders:read orders:write",
	}
}

func newTestVerifier(t testing.TB, mod func(*JWTVerifyOptions)) (*asymVerifier, testKeyPair, *StaticKeySource) {
	t.Helper()
	a, _ := keys(t)
	src, err := NewStaticKeySource(a.verificationKeys("a")...)
	if err != nil {
		t.Fatal(err)
	}
	opts := JWTVerifyOptions{
		Keys:      src,
		Issuers:   []string{"https://idp.example"},
		Audiences: []string{"orders-api"},
		Now:       func() time.Time { return fixedNow },
	}
	if mod != nil {
		mod(&opts)
	}
	v, err := newAsymVerifier(&opts)
	if err != nil {
		t.Fatal(err)
	}
	return v, a, src
}

func TestJWTVerifyAcceptsEachAlgorithm(t *testing.T) {
	v, a, _ := newTestVerifier(t, nil)
	for _, alg := range []string{AlgEdDSA, AlgES256, AlgRS256} {
		kid := map[string]string{AlgEdDSA: "a-ed", AlgES256: "a-ec", AlgRS256: "a-rs"}[alg]
		tok := signTest(t, a, alg, kid, baseClaims())
		vt, err := v.verify(tok)
		if err != nil {
			t.Fatalf("%s: %v", alg, err)
		}
		if vt.Subject() != "user-42" || vt.Issuer() != "https://idp.example" || vt.Algorithm() != alg || vt.KeyID() != kid {
			t.Fatalf("%s: wrong token fields: %+v", alg, vt)
		}
		p := principalFor(vt)
		if !p.HasScope("orders:write") || p.HasScope("orders") || !p.HasAudience("orders-api") {
			t.Fatalf("%s: wrong principal %+v", alg, p)
		}
	}
}

func TestJWTVerifyRejectsNoneAlgorithm(t *testing.T) {
	v, _, _ := newTestVerifier(t, nil)
	claims, _ := json.Marshal(baseClaims())
	enc := base64.RawURLEncoding
	for _, alg := range []string{"none", "None", "NONE", "nOnE", ""} {
		hdr := enc.EncodeToString([]byte(`{"alg":"` + alg + `","typ":"JWT"}`))
		body := enc.EncodeToString(claims)
		for _, sig := range []string{"", "AAAA", enc.EncodeToString(make([]byte, 64))} {
			tok := hdr + "." + body + "." + sig
			_, err := v.verify(tok)
			if err == nil {
				t.Fatalf("alg %q with sig %q was accepted", alg, sig)
			}
			if sig != "" && !errors.Is(err, ErrTokenAlgorithm) {
				t.Fatalf("alg %q: err = %v, want ErrTokenAlgorithm", alg, err)
			}
		}
	}
}

func TestJWTVerifyAlgorithmConfusion(t *testing.T) {
	v, a, _ := newTestVerifier(t, nil)

	t.Run("HS256 signed with the RSA public key", func(t *testing.T) {
		der, _ := x509.MarshalPKIXPublicKey(&a.rsPriv.PublicKey)
		pemKey := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
		for _, secret := range [][]byte{pemKey, der} {
			tok := jwtlib.NewWithClaims(jwtlib.SigningMethodHS256, baseClaims())
			tok.Header["kid"] = "a-rs"
			s, err := tok.SignedString(secret)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := v.verify(s); !errors.Is(err, ErrTokenAlgorithm) {
				t.Fatalf("err = %v, want ErrTokenAlgorithm", err)
			}
		}
	})
	t.Run("RS256 header pointing at the ES256 key", func(t *testing.T) {
		tok := signTest(t, a, AlgRS256, "a-ec", baseClaims())
		if _, err := v.verify(tok); !errors.Is(err, ErrUnknownKID) {
			t.Fatalf("err = %v, want ErrUnknownKID", err)
		}
	})
	t.Run("EdDSA header pointing at the RSA key", func(t *testing.T) {
		tok := signTest(t, a, AlgEdDSA, "a-rs", baseClaims())
		if _, err := v.verify(tok); !errors.Is(err, ErrUnknownKID) {
			t.Fatalf("err = %v, want ErrUnknownKID", err)
		}
	})
	t.Run("ES256 header with an RSA signature", func(t *testing.T) {
		rs := signTest(t, a, AlgRS256, "a-rs", baseClaims())
		parts := strings.Split(rs, ".")
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"a-ec"}`))
		if _, err := v.verify(hdr + "." + parts[1] + "." + parts[2]); !errors.Is(err, ErrTokenSignature) {
			t.Fatalf("err = %v, want ErrTokenSignature", err)
		}
	})
	t.Run("algorithm outside the allowed list", func(t *testing.T) {
		v2, a2, _ := newTestVerifier(t, func(o *JWTVerifyOptions) { o.Algorithms = []string{AlgES256} })
		tok := signTest(t, a2, AlgEdDSA, "a-ed", baseClaims())
		if _, err := v2.verify(tok); !errors.Is(err, ErrTokenAlgorithm) {
			t.Fatalf("err = %v, want ErrTokenAlgorithm", err)
		}
	})
	t.Run("constructor refuses HMAC and none", func(t *testing.T) {
		for _, alg := range []string{"HS256", "none", "PS256"} {
			src, _ := NewStaticKeySource(a.verificationKeys("x")...)
			if _, err := newAsymVerifier(&JWTVerifyOptions{Keys: src, Algorithms: []string{alg}}); err == nil {
				t.Fatalf("%s accepted at construction", alg)
			}
		}
	})
	t.Run("a key can only be bound to its algorithm", func(t *testing.T) {
		if _, err := NewVerificationKey("k", AlgES256, &a.rsPriv.PublicKey); err == nil {
			t.Fatal("RSA key bound to ES256")
		}
		if _, err := NewVerificationKey("k", AlgEdDSA, a.edPriv); err == nil {
			t.Fatal("private key accepted")
		}
		small, _ := rsa.GenerateKey(rand.Reader, 1024)
		if _, err := NewVerificationKey("k", AlgRS256, &small.PublicKey); err == nil {
			t.Fatal("1024-bit RSA key accepted")
		}
	})
}

func TestJWTVerifyTimeClaims(t *testing.T) {
	cases := []struct {
		name   string
		mod    func(jwtlib.MapClaims)
		leeway time.Duration
		maxAge time.Duration
		want   error
	}{
		{"valid", func(c jwtlib.MapClaims) {}, 0, 0, nil},
		{"expired", func(c jwtlib.MapClaims) { c["exp"] = fixedNow.Add(-time.Second).Unix() }, 0, 0, ErrTokenExpired},
		{"expires exactly now", func(c jwtlib.MapClaims) { c["exp"] = fixedNow.Unix() }, 0, 0, ErrTokenExpired},
		{"expired within leeway", func(c jwtlib.MapClaims) { c["exp"] = fixedNow.Add(-20 * time.Second).Unix() }, 30 * time.Second, 0, nil},
		{"expired beyond leeway", func(c jwtlib.MapClaims) { c["exp"] = fixedNow.Add(-31 * time.Second).Unix() }, 30 * time.Second, 0, ErrTokenExpired},
		{"no exp", func(c jwtlib.MapClaims) { delete(c, "exp") }, 0, 0, ErrTokenNoExpiry},
		{"exp is a string", func(c jwtlib.MapClaims) { c["exp"] = "9999999999" }, 0, 0, ErrTokenClaims},
		{"not yet valid", func(c jwtlib.MapClaims) { c["nbf"] = fixedNow.Add(time.Minute).Unix() }, 0, 0, ErrTokenNotYetValid},
		{"nbf within leeway", func(c jwtlib.MapClaims) { c["nbf"] = fixedNow.Add(10 * time.Second).Unix() }, 30 * time.Second, 0, nil},
		{"nbf now", func(c jwtlib.MapClaims) { c["nbf"] = fixedNow.Unix() }, 0, 0, nil},
		{"issued in the future", func(c jwtlib.MapClaims) { c["iat"] = fixedNow.Add(time.Hour).Unix() }, 0, 0, ErrTokenIssuedFuture},
		{"too old", func(c jwtlib.MapClaims) { c["iat"] = fixedNow.Add(-2 * time.Hour).Unix() }, 0, time.Hour, ErrTokenTooOld},
		{"max age without iat", func(c jwtlib.MapClaims) { delete(c, "iat") }, 0, time.Hour, ErrTokenTooOld},
		{"fractional exp", func(c jwtlib.MapClaims) { c["exp"] = float64(fixedNow.Unix()) + 0.5 }, 0, 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, a, _ := newTestVerifier(t, func(o *JWTVerifyOptions) { o.Leeway = tc.leeway; o.MaxTokenAge = tc.maxAge })
			c := baseClaims()
			tc.mod(c)
			_, err := v.verify(signTest(t, a, AlgEdDSA, "a-ed", c))
			if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestJWTVerifyIssuerAndAudience(t *testing.T) {
	v, a, _ := newTestVerifier(t, nil)
	check := func(name string, mod func(jwtlib.MapClaims), want error) {
		t.Helper()
		c := baseClaims()
		mod(c)
		_, err := v.verify(signTest(t, a, AlgES256, "a-ec", c))
		if !errors.Is(err, want) || (want == nil && err != nil) {
			t.Fatalf("%s: err = %v, want %v", name, err, want)
		}
	}
	check("wrong issuer", func(c jwtlib.MapClaims) { c["iss"] = "https://evil.example" }, ErrTokenIssuer)
	check("issuer differs in case", func(c jwtlib.MapClaims) { c["iss"] = "https://IDP.example" }, ErrTokenIssuer)
	check("no issuer", func(c jwtlib.MapClaims) { delete(c, "iss") }, ErrTokenIssuer)
	check("wrong audience", func(c jwtlib.MapClaims) { c["aud"] = "billing-api" }, ErrTokenAudience)
	check("no audience", func(c jwtlib.MapClaims) { delete(c, "aud") }, ErrTokenAudience)
	check("audience list with a match", func(c jwtlib.MapClaims) { c["aud"] = []string{"billing-api", "orders-api"} }, nil)
	check("audience list without a match", func(c jwtlib.MapClaims) { c["aud"] = []string{"billing-api"} }, ErrTokenAudience)
	check("empty audience list", func(c jwtlib.MapClaims) { c["aud"] = []string{} }, ErrTokenAudience)
	check("audience of the wrong type", func(c jwtlib.MapClaims) { c["aud"] = 7 }, ErrTokenClaims)
}

func TestJWTVerifyKeyIDSelection(t *testing.T) {
	v, a, src := newTestVerifier(t, nil)
	if _, err := v.verify(signTest(t, a, AlgEdDSA, "nope", baseClaims())); !errors.Is(err, ErrUnknownKID) {
		t.Fatalf("unknown kid: err = %v", err)
	}
	// One key per algorithm: a token without a kid is unambiguous.
	if _, err := v.verify(signTest(t, a, AlgEdDSA, "", baseClaims())); err != nil {
		t.Fatalf("single key without kid: %v", err)
	}
	// Two EdDSA keys: a token without a kid is ambiguous.
	_, b := keys(t)
	if err := src.SetKeys(append(a.verificationKeys("a"), MustVerificationKey("b-ed", AlgEdDSA, b.edPriv.Public()))...); err != nil {
		t.Fatal(err)
	}
	if _, err := v.verify(signTest(t, a, AlgEdDSA, "", baseClaims())); !errors.Is(err, ErrKIDRequired) {
		t.Fatalf("ambiguous: err = %v, want ErrKIDRequired", err)
	}
	if _, err := v.verify(signTest(t, b, AlgEdDSA, "b-ed", baseClaims())); err != nil {
		t.Fatalf("second key by kid: %v", err)
	}
	// The other key's kid with this key's signature fails on the signature.
	if _, err := v.verify(signTest(t, a, AlgEdDSA, "b-ed", baseClaims())); !errors.Is(err, ErrTokenSignature) {
		t.Fatalf("cross-signed: err = %v", err)
	}
}

func TestJWTVerifyHeaderStrictness(t *testing.T) {
	v, a, _ := newTestVerifier(t, nil)
	claims, _ := json.Marshal(baseClaims())
	cases := []struct {
		header string
		want   error
	}{
		{`{"alg":"EdDSA","kid":"a-ed"}`, nil},
		{`{"alg":"EdDSA","kid":"a-ed","jku":"https://evil.example/jwks","jwk":{"kty":"OKP"},"x5c":["AAAA"]}`, nil},
		{`{"\u0061lg":"EdDSA","kid":"a-ed"}`, nil},
		{`{"alg":"Ed\u0044SA","kid":"a-ed"}`, nil},
		{`{"alg":"EdDSA","kid":"a-ed","crit":["exp"]}`, ErrTokenHeader},
		{`{"alg":"EdDSA","kid":"a-ed","b64":false}`, ErrTokenHeader},
		{`{"alg":"EdDSA","kid":"a-ed","enc":"A256GCM"}`, ErrTokenHeader},
		{`{"alg":"EdDSA","kid":"a-ed","zip":"DEF"}`, ErrTokenHeader},
		{`{"alg":"EdDSA","kid":"a-ed","cty":"JWT"}`, ErrTokenHeader},
		{`{"alg":"EdDSA","alg":"EdDSA","kid":"a-ed"}`, ErrTokenHeader},
		{`{"alg":"EdDSA","kid":"a-ed","kid":"a-ed"}`, ErrTokenHeader},
		{`{"ALG":"EdDSA","kid":"a-ed"}`, ErrTokenAlgorithm},
		{`{"kid":"a-ed"}`, ErrTokenAlgorithm},
		{`{"alg":"EdDSA","kid":"a-ed",}`, ErrTokenMalformed},
		{`{"alg":"EdDSA","kid":"a-ed"} x`, ErrTokenMalformed},
		{`["alg","EdDSA"]`, ErrTokenMalformed},
		{`{"alg":"EdDSA","kid":"a-ed","x":` + strings.Repeat("[", 40) + strings.Repeat("]", 40) + `}`, ErrTokenMalformed},
		{"{\"alg\":\"EdDSA\",\"kid\":\"a-\x01ed\"}", ErrTokenMalformed},
	}
	for _, tc := range cases {
		tok := signRaw(t, a, AlgEdDSA, tc.header, string(claims))
		_, err := v.verify(tok)
		if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("header %s: err = %v, want %v", tc.header, err, tc.want)
		}
	}

	t.Run("expected type", func(t *testing.T) {
		v2, a2, _ := newTestVerifier(t, func(o *JWTVerifyOptions) { o.ExpectedType = "at+jwt" })
		ok := signRaw(t, a2, AlgEdDSA, `{"alg":"EdDSA","kid":"a-ed","typ":"application/AT+JWT"}`, string(claims))
		if _, err := v2.verify(ok); err != nil {
			t.Fatalf("typ application/AT+JWT: %v", err)
		}
		bad := signRaw(t, a2, AlgEdDSA, `{"alg":"EdDSA","kid":"a-ed","typ":"JWT"}`, string(claims))
		if _, err := v2.verify(bad); !errors.Is(err, ErrTokenType) {
			t.Fatalf("typ JWT: err = %v", err)
		}
	})
}

func TestJWTVerifyMalformedAndTampered(t *testing.T) {
	v, a, _ := newTestVerifier(t, nil)
	good := signTest(t, a, AlgES256, "a-ec", baseClaims())
	parts := strings.Split(good, ".")
	flip := func(s string, i int) string {
		b := []byte(s)
		if b[i] == 'A' {
			b[i] = 'B'
		} else {
			b[i] = 'A'
		}
		return string(b)
	}
	cases := map[string]struct {
		tok  string
		want error
	}{
		"two segments":       {parts[0] + "." + parts[1], ErrTokenMalformed},
		"four segments":      {good + ".x", ErrTokenMalformed},
		"empty signature":    {parts[0] + "." + parts[1] + ".", ErrTokenMalformed},
		"empty header":       {"." + parts[1] + "." + parts[2], ErrTokenMalformed},
		"newline inside":     {parts[0] + ".\n" + parts[1] + "." + parts[2], ErrTokenMalformed},
		"padding":            {parts[0] + "=." + parts[1] + "." + parts[2], ErrTokenMalformed},
		"std alphabet":       {parts[0] + "." + parts[1] + ".+" + parts[2][1:], ErrTokenMalformed},
		"slash":              {parts[0] + "." + parts[1] + "./" + parts[2][1:], ErrTokenMalformed},
		"tampered claims":    {parts[0] + "." + flip(parts[1], 10) + "." + parts[2], ErrTokenSignature},
		"tampered signature": {parts[0] + "." + parts[1] + "." + flip(parts[2], 5), ErrTokenSignature},
		"too large":          {good + strings.Repeat("A", 9000), ErrTokenTooLarge},
	}
	for name, tc := range cases {
		if _, err := v.verify(tc.tok); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	// A signature segment with non-zero trailing bits is a second encoding of the same
	// bytes; strict decoding refuses it.
	sig := parts[2]
	last := sig[len(sig)-1]
	alt := strings.IndexByte("AQgw", last) // 64-byte sig: 86 chars, last char carries 2 bits
	if alt >= 0 {
		noncanon := sig[:len(sig)-1] + string("BRhx"[alt])
		if _, err := v.verify(parts[0] + "." + parts[1] + "." + noncanon); err == nil {
			t.Error("non-canonical base64 signature accepted")
		}
	}
	// Claims that are not a JSON object, under a valid signature.
	for _, claims := range []string{`[1,2]`, `{"exp":1,"exp":2}`, `{"sub":"a"`, `null`, `{"exp":` + "1e400" + `}`} {
		tok := signRaw(t, a, AlgES256, `{"alg":"ES256","kid":"a-ec"}`, claims)
		if _, err := v.verify(tok); !errors.Is(err, ErrTokenClaims) {
			t.Errorf("claims %s: err = %v, want ErrTokenClaims", claims, err)
		}
	}
	// An ASN.1 (DER) ECDSA signature where JWS requires raw r||s.
	input := parts[0] + "." + parts[1]
	digest := sha256Sum(input)
	der, _ := ecdsa.SignASN1(rand.Reader, a.ecPriv, digest[:])
	if _, err := v.verify(input + "." + base64.RawURLEncoding.EncodeToString(der)); !errors.Is(err, ErrTokenSignature) {
		t.Errorf("DER signature: err = %v", err)
	}
}

func TestJWTVerifyCacheHonoursRotationAndRevocation(t *testing.T) {
	v, a, src := newTestVerifier(t, func(o *JWTVerifyOptions) { o.CacheSize = 128 })
	tok := signTest(t, a, AlgRS256, "a-rs", baseClaims())
	e1, err := v.verifyCached(tok)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := v.verifyCached(tok)
	if err != nil || e2 != e1 {
		t.Fatalf("second verification did not hit the cache: %v", err)
	}
	// Rotate a-rs out: the cached token must stop working on the next request.
	_, b := keys(t)
	if err := src.SetKeys(b.verificationKeys("b")...); err != nil {
		t.Fatal(err)
	}
	if _, err := v.verifyCached(tok); !errors.Is(err, ErrUnknownKID) {
		t.Fatalf("revoked key still accepted: err = %v", err)
	}
	// The new key works without a restart.
	if _, err := v.verifyCached(signTest(t, b, AlgRS256, "b-rs", baseClaims())); err != nil {
		t.Fatalf("rotated-in key: %v", err)
	}
	// A cached token expires with its exp.
	c := baseClaims()
	c["exp"] = fixedNow.Add(2 * time.Second).Unix()
	short := signTest(t, b, AlgEdDSA, "b-ed", c)
	if _, err := v.verifyCached(short); err != nil {
		t.Fatal(err)
	}
	later := fixedNow.Add(3 * time.Second)
	v.now = func() time.Time { return later }
	if _, err := v.verifyCached(short); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired cached token: err = %v", err)
	}
}

func runVerifyMiddleware(mw breeze.HandlerFunc, hdr map[string]string) (*breeze.Context, bool) {
	ctx := breeze.NewContext(breeze.GET, "/orders")
	for k, v := range hdr {
		ctx.Req.Header[k] = v
	}
	reached := false
	ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error {
		reached = true
		return c.WriteString("ok")
	})
	_ = ctx.Next()
	return ctx, reached
}

func TestJWTVerifyMiddlewarePrincipalAndScopes(t *testing.T) {
	a, _ := keys(t)
	src, _ := NewStaticKeySource(a.verificationKeys("a")...)
	base := JWTVerifyOptions{Keys: src, Audiences: []string{"orders-api"}, Now: func() time.Time { return fixedNow }}
	tok := signTest(t, a, AlgEdDSA, "a-ed", baseClaims())

	opts := base
	opts.ContextKey = "user"
	ctx, reached := runVerifyMiddleware(JWTVerifyMiddleware(opts), map[string]string{"authorization": "Bearer " + tok})
	if !reached {
		t.Fatalf("valid token refused: %d", ctx.Res.Status)
	}
	p, ok := PrincipalFrom(ctx)
	if !ok || p.Subject != "user-42" || p.Method != AuthMethodJWT || p.KeyID != "a-ed" {
		t.Fatalf("principal = %+v", p)
	}
	if v, _ := ctx.Get("user"); v != any(p) {
		t.Fatal("ContextKey did not store the principal")
	}

	opts = base
	opts.RequiredScopes = []string{"orders:admin"}
	ctx, reached = runVerifyMiddleware(JWTVerifyMiddleware(opts), map[string]string{"authorization": "Bearer " + tok})
	if reached || ctx.Res.Status != 403 || !strings.Contains(ctx.GetHeader("WWW-Authenticate"), "insufficient_scope") {
		t.Fatalf("missing scope: reached=%v status=%d", reached, ctx.Res.Status)
	}

	opts = base
	opts.Claims = func(_ *breeze.Context, vt *VerifiedToken) (any, error) {
		var extra struct {
			Tenant string `json:"tenant"`
		}
		if err := vt.DecodeClaims(&extra); err != nil {
			return nil, err
		}
		if extra.Tenant == "" {
			return nil, errors.New("no tenant")
		}
		return extra.Tenant, nil
	}
	ctx, reached = runVerifyMiddleware(JWTVerifyMiddleware(opts), map[string]string{"authorization": "Bearer " + tok})
	if reached || ctx.Res.Status != 403 {
		t.Fatalf("claims hook refusal: reached=%v status=%d", reached, ctx.Res.Status)
	}
	c := baseClaims()
	c["tenant"] = "acme"
	ctx, reached = runVerifyMiddleware(JWTVerifyMiddleware(opts), map[string]string{"authorization": "Bearer " + signTest(t, a, AlgEdDSA, "a-ed", c)})
	if !reached || ctx.Principal() != "acme" {
		t.Fatalf("claims hook principal = %v", ctx.Principal())
	}

	for _, hdr := range []map[string]string{nil, {"authorization": "Basic abc"}, {"authorization": "Bearer " + tok + "x"}} {
		ctx, reached = runVerifyMiddleware(JWTVerifyMiddleware(base), hdr)
		if reached || ctx.Res.Status != 401 || ctx.GetHeader("WWW-Authenticate") == "" {
			t.Fatalf("header %v: reached=%v status=%d", hdr, reached, ctx.Res.Status)
		}
		if ctx.Principal() != nil {
			t.Fatal("principal set on a rejected request")
		}
	}
}

func TestKeySourceKeyfuncBridgesJWTAuthMiddleware(t *testing.T) {
	a, _ := keys(t)
	src, _ := NewStaticKeySource(a.verificationKeys("a")...)
	mw := JWTAuthMiddleware(JWTOptions{Keyfunc: KeySourceKeyfunc(src), SigningMethod: jwtlib.SigningMethodES256})
	c := baseClaims()
	c["exp"] = time.Now().Add(time.Hour).Unix()
	c["iat"] = time.Now().Unix()
	_, reached := runVerifyMiddleware(mw, map[string]string{"authorization": "Bearer " + signTest(t, a, AlgES256, "a-ec", c)})
	if !reached {
		t.Fatal("bridged Keyfunc refused a valid token")
	}
	_, reached = runVerifyMiddleware(mw, map[string]string{"authorization": "Bearer " + signTest(t, a, AlgES256, "a-ed", c)})
	if reached {
		t.Fatal("bridged Keyfunc accepted a token whose kid names a key of another algorithm")
	}
}

func sha256Sum(s string) [32]byte {
	return sha256.Sum256([]byte(s))
}
