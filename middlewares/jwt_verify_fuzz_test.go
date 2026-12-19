package middleware

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

// FuzzJWTJSON checks the strict header/claims reader against encoding/json: whatever
// it accepts must be valid JSON, and the members it extracts must be the ones
// encoding/json decodes (member names compared case-sensitively, as a map does).
func FuzzJWTJSON(f *testing.F) {
	for _, s := range []string{
		`{"alg":"EdDSA","kid":"k1","typ":"JWT"}`,
		`{"alg":"ES256","x":[1,{"y":null}],"kid":"\u006b"}`,
		`{"\u0061lg":"RS256"}`,
		`{"alg":"EdDSA","alg":"ES256"}`,
		`{"iss":"a","sub":"b","aud":["c","d"],"exp":1.5e9,"nbf":0,"iat":1,"scope":"x y","scp":["z"]}`,
		`{"exp":1e400}`, `{"aud":[]}`, `{}`, `[]`, `{"a":"\ud83d\ude00"}`, `{"a":"\ud83d"}`,
		"{\"a\":\"\x00\"}", `{"a":-0.0e+1}`, `{"a":01}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 4096 {
			return
		}
		h, herr := parseJWSHeader(b)
		var tok VerifiedToken
		cerr := parseJWTClaims(b, &tok)
		if herr != nil && cerr != nil {
			return
		}
		if !json.Valid(b) {
			t.Fatalf("accepted invalid JSON %q (header err %v, claims err %v)", b, herr, cerr)
		}
		// UseNumber: valid JSON may hold numbers no float64 can represent (1e700).
		var m map[string]any
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(&m); err != nil || m == nil {
			t.Fatalf("accepted %q that encoding/json cannot decode as an object: %v", b, err)
		}
		if herr == nil {
			if alg, _ := m["alg"].(string); alg != h.alg.String() {
				t.Fatalf("alg %q, encoding/json says %q", h.alg.String(), alg)
			}
			if kid, ok := m["kid"].(string); ok && kid != h.kid {
				t.Fatalf("kid %q, encoding/json says %q", h.kid, kid)
			}
		}
		if cerr == nil {
			for name, got := range map[string]string{"iss": tok.iss, "sub": tok.sub, "jti": tok.jti, "scope": tok.scope} {
				if want, ok := m[name].(string); ok && want != got {
					t.Fatalf("%s %q, encoding/json says %q", name, got, want)
				}
			}
			if n, ok := m["exp"].(json.Number); ok {
				if exp, err := strconv.ParseFloat(string(n), 64); err != nil || exp != tok.exp {
					t.Fatalf("exp %v, encoding/json says %v (%v)", tok.exp, n, err)
				}
			}
		}
	})
}

// FuzzJWTVerify feeds arbitrary tokens to a configured verifier: it must never panic
// and never accept anything not signed by its keys.
func FuzzJWTVerify(f *testing.F) {
	a, _ := keys(f)
	src, _ := NewStaticKeySource(a.verificationKeys("a")...)
	now := time.Unix(1_800_000_000, 0)
	v, err := newAsymVerifier(&JWTVerifyOptions{Keys: src, Now: func() time.Time { return now }})
	if err != nil {
		f.Fatal(err)
	}
	good := signTest(f, a, AlgEdDSA, "a-ed", baseClaims())
	f.Add(good)
	f.Add("eyJhbGciOiJub25lIn0.e30.")
	f.Add(good[:len(good)-2])
	enc := base64.RawURLEncoding
	f.Add(enc.EncodeToString([]byte(`{"alg":"ES256","kid":"a-ec"}`)) + "." + enc.EncodeToString([]byte(`{"exp":9e9}`)) + "." + enc.EncodeToString(make([]byte, 64)))
	f.Fuzz(func(t *testing.T, tok string) {
		vt, err := v.verify(tok)
		if err == nil && tok != good {
			// Only tokens signed with a's keys can verify; the fuzzer cannot forge one.
			t.Fatalf("verifier accepted a token it was never given: %q (%+v)", tok, vt)
		}
	})
}
