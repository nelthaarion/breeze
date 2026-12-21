package middleware

// jwks_ec_test.go — the EC half of the JWK encoding.
//
// A P-256 coordinate is 32 bytes on the wire whatever its value (RFC 7518 §6.2.1).
// One in 128 keys has a coordinate whose first byte is zero, and an encoder that goes
// through a big integer drops it unless it pads, so the property is tested on such a
// key and not on whichever key the generator happens to produce.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"
)

// p256KeyWithALeadingZeroCoordinate generates keys until one has an X or a Y that
// starts with a zero byte. About 128 tries on average; the bound is there so that a
// broken generator fails the test instead of hanging it.
func p256KeyWithALeadingZeroCoordinate(t *testing.T) *ecdsa.PublicKey {
	t.Helper()
	for i := 0; i < 100000; i++ {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		point, err := priv.PublicKey.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		if point[1] == 0 || point[33] == 0 {
			return &priv.PublicKey
		}
	}
	t.Fatal("no P-256 key with a leading zero coordinate in 100000 tries")
	return nil
}

func TestJWKSDocumentWritesECCoordinatesAtFullWidthAndReadsThemBack(t *testing.T) {
	pub := p256KeyWithALeadingZeroCoordinate(t)
	key, err := NewVerificationKey("ec", AlgES256, pub)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := JWKSDocument(key)
	if err != nil {
		t.Fatal(err)
	}

	var parsed struct {
		Keys []struct {
			Kty, Crv, X, Y string
		} `json:"keys"`
	}
	if err := json.Unmarshal(doc, &parsed); err != nil || len(parsed.Keys) != 1 {
		t.Fatalf("document %s: %v", doc, err)
	}
	jwk := parsed.Keys[0]
	if jwk.Kty != "EC" || jwk.Crv != "P-256" {
		t.Fatalf("kty/crv = %q/%q, want EC/P-256", jwk.Kty, jwk.Crv)
	}
	for name, coordinate := range map[string]string{"x": jwk.X, "y": jwk.Y} {
		raw, err := base64.RawURLEncoding.DecodeString(coordinate)
		if err != nil || len(raw) != 32 {
			t.Errorf("%s is %d bytes (%v), want exactly 32: a leading zero byte was dropped", name, len(raw), err)
		}
	}

	var allowed [algCount]bool
	allowed[algES256] = true
	keys, skipped, err := parseJWKS(doc, allowed, 8, nil)
	if err != nil || skipped != 0 || len(keys) != 1 {
		t.Fatalf("reading the document back: %d key(s), %d skipped, %v", len(keys), skipped, err)
	}
	if !keys[0].sameMaterial(key) {
		t.Fatal("the key read back from the document is not the key that was written")
	}
}
