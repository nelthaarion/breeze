package middleware

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/golang-jwt/jwt/v5"
)

// jwt_keys.go — verification keys and where they come from.
//
// # The rule that makes algorithm confusion impossible
//
// A VerificationKey carries the one algorithm it verifies. A token is checked with a
// key only when the token's "alg" header names exactly that algorithm, and the
// lookup itself is by (kid, alg): a token cannot reach an RSA key by claiming HS256,
// cannot reach an Ed25519 key by claiming ES256, and cannot reach anything by claiming
// "none". There is no HMAC algorithm in this path at all, so the classic RS256→HS256
// attack — an attacker "signing" with the public key as an HMAC secret — has nothing
// to land on.
//
// # Supported algorithms
//
// EdDSA (Ed25519), ES256 (ECDSA P-256 with SHA-256) and RS256 (RSASSA-PKCS1-v1_5 with
// SHA-256): the three an identity provider realistically issues, and the three whose
// verification cost is benchmarked in jwt_verify_bench_test.go.

// Algorithm names as they appear in a token's "alg" header.
const (
	AlgEdDSA = "EdDSA"
	AlgES256 = "ES256"
	AlgRS256 = "RS256"
)

type algID uint8

const (
	algInvalid algID = iota
	algEdDSA
	algES256
	algRS256
	algCount
)

func parseAlgID(s string) algID {
	switch s {
	case AlgEdDSA:
		return algEdDSA
	case AlgES256:
		return algES256
	case AlgRS256:
		return algRS256
	}
	return algInvalid
}

func (a algID) String() string {
	switch a {
	case algEdDSA:
		return AlgEdDSA
	case algES256:
		return AlgES256
	case algRS256:
		return AlgRS256
	}
	return "invalid"
}

// RSA bounds. 2048 is the NIST floor for RSA signatures; 8192 is the ceiling Go's own
// TLS stack applies, and it matters here too: verification cost grows with the
// square of the modulus, so a key set that slipped in a 16384-bit key would make
// every token for it a small denial of service.
const (
	minRSAKeyBits = 2048
	maxRSAKeyBits = 8192
)

// Key errors.
var (
	// ErrUnknownKID: no key in the source has the token's kid for its algorithm.
	ErrUnknownKID = errors.New("jwt: unknown key id")
	// ErrKIDRequired: the token has no kid and the source holds more than one key for
	// its algorithm, so there is no unambiguous key to verify it with.
	ErrKIDRequired = errors.New("jwt: token has no kid and the key is ambiguous")
	// ErrKeysUnavailable: the source has no usable keys (a JWKS that has never been
	// fetched, or whose last good copy is older than StaleIfError allows).
	ErrKeysUnavailable = errors.New("jwt: verification keys unavailable")
)

// VerificationKey is a public key bound to the single algorithm it verifies.
// It is immutable once built.
type VerificationKey struct {
	kid string
	alg algID
	ed  ed25519.PublicKey
	ec  *ecdsa.PublicKey
	rs  *rsa.PublicKey
}

// NewVerificationKey validates key for alg and binds the two.
//
// alg is AlgEdDSA (key an ed25519.PublicKey), AlgES256 (*ecdsa.PublicKey on P-256) or
// AlgRS256 (*rsa.PublicKey, 2048 to 8192 bits). A private key is refused: passing one
// is the usual sign that the wrong half of a key pair was deployed.
func NewVerificationKey(kid, alg string, key crypto.PublicKey) (*VerificationKey, error) {
	id := parseAlgID(alg)
	k := &VerificationKey{kid: kid, alg: id}
	switch id {
	case algEdDSA:
		pub, ok := key.(ed25519.PublicKey)
		if !ok {
			return nil, keyTypeError(alg, key, "ed25519.PublicKey")
		}
		if len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("jwt: Ed25519 public key is %d bytes, want %d", len(pub), ed25519.PublicKeySize)
		}
		k.ed = append(ed25519.PublicKey(nil), pub...)
	case algES256:
		pub, ok := key.(*ecdsa.PublicKey)
		if !ok || pub == nil {
			return nil, keyTypeError(alg, key, "*ecdsa.PublicKey")
		}
		if pub.Curve != elliptic.P256() {
			return nil, errors.New("jwt: ES256 requires a P-256 key")
		}
		// ECDH validates that the point is on the curve and not the identity; a
		// crafted off-curve point is the classic invalid-curve input.
		if _, err := pub.ECDH(); err != nil {
			return nil, fmt.Errorf("jwt: invalid P-256 public key: %w", err)
		}
		k.ec = pub
	case algRS256:
		pub, ok := key.(*rsa.PublicKey)
		if !ok || pub == nil || pub.N == nil {
			return nil, keyTypeError(alg, key, "*rsa.PublicKey")
		}
		if bits := pub.N.BitLen(); bits < minRSAKeyBits || bits > maxRSAKeyBits {
			return nil, fmt.Errorf("jwt: RSA key is %d bits; %d to %d are accepted", bits, minRSAKeyBits, maxRSAKeyBits)
		}
		if pub.E < 3 || pub.E&1 == 0 {
			return nil, errors.New("jwt: RSA public exponent must be odd and at least 3")
		}
		k.rs = pub
	default:
		return nil, fmt.Errorf("jwt: unsupported algorithm %q (supported: EdDSA, ES256, RS256)", alg)
	}
	return k, nil
}

func keyTypeError(alg string, key crypto.PublicKey, want string) error {
	switch key.(type) {
	case ed25519.PrivateKey, *ecdsa.PrivateKey, *rsa.PrivateKey:
		return fmt.Errorf("jwt: %s was given a private key (%T); verification needs the public key", alg, key)
	}
	return fmt.Errorf("jwt: %s verifies with a %s, got %T", alg, want, key)
}

// MustVerificationKey is NewVerificationKey that panics, for keys fixed at startup.
func MustVerificationKey(kid, alg string, key crypto.PublicKey) *VerificationKey {
	k, err := NewVerificationKey(kid, alg, key)
	if err != nil {
		panic(err)
	}
	return k
}

// KID returns the key id ("" for an unnamed key).
func (k *VerificationKey) KID() string { return k.kid }

// Algorithm returns the one algorithm the key verifies.
func (k *VerificationKey) Algorithm() string { return k.alg.String() }

// Public returns the public key.
func (k *VerificationKey) Public() crypto.PublicKey {
	switch k.alg {
	case algEdDSA:
		return k.ed
	case algES256:
		return k.ec
	case algRS256:
		return k.rs
	}
	return nil
}

// sameMaterial reports whether two keys are the same key for the same algorithm and
// id. A JWKS refresh uses it to keep the previous *VerificationKey for an unchanged
// key, so tokens cached against it stay cached across a refresh.
func (k *VerificationKey) sameMaterial(o *VerificationKey) bool {
	if k == nil || o == nil || k.alg != o.alg || k.kid != o.kid {
		return false
	}
	switch k.alg {
	case algEdDSA:
		return k.ed.Equal(o.ed)
	case algES256:
		return k.ec.Equal(o.ec)
	case algRS256:
		return k.rs.Equal(o.rs)
	}
	return false
}

// KeySource resolves the key a token is verified with.
//
// LookupKey is called on the request path, which may be a gnet event loop: it must
// be safe for concurrent use and must not block. A source that fetches keys over the
// network (JWKSKeySource) does so on its own goroutine and answers from memory.
type KeySource interface {
	// LookupKey returns the key whose id is kid and which verifies alg. kid is ""
	// for a token without one; a source answers that only when it holds exactly one
	// key for alg.
	LookupKey(kid, alg string) (*VerificationKey, error)
}

type kidAlg struct {
	kid string
	alg algID
}

// keySet is an immutable index of keys. Sources swap whole sets atomically, so a
// lookup never sees a half-applied rotation.
type keySet struct {
	byID   map[kidAlg]*VerificationKey
	only   [algCount]*VerificationKey // the single key for an algorithm, if there is exactly one
	counts [algCount]int
	list   []*VerificationKey
}

// newKeySet indexes keys. strict refuses a duplicate (kid, alg); otherwise the first
// one wins and the rest are reported in dropped.
func newKeySet(keys []*VerificationKey, strict bool) (set *keySet, dropped int, err error) {
	s := &keySet{byID: make(map[kidAlg]*VerificationKey, len(keys))}
	for _, k := range keys {
		if k == nil || k.alg == algInvalid || k.alg >= algCount {
			if strict {
				return nil, 0, errors.New("jwt: nil or invalid verification key")
			}
			dropped++
			continue
		}
		id := kidAlg{k.kid, k.alg}
		if _, dup := s.byID[id]; dup {
			if strict {
				return nil, 0, fmt.Errorf("jwt: duplicate key id %q for %s", k.kid, k.alg)
			}
			dropped++
			continue
		}
		s.byID[id] = k
		s.counts[k.alg]++
		s.only[k.alg] = k
		s.list = append(s.list, k)
	}
	for a := range s.only {
		if s.counts[a] != 1 {
			s.only[a] = nil
		}
	}
	return s, dropped, nil
}

func (s *keySet) lookup(kid string, alg algID) (*VerificationKey, error) {
	if alg == algInvalid || alg >= algCount {
		return nil, ErrUnknownKID
	}
	if kid == "" {
		if k := s.only[alg]; k != nil {
			return k, nil
		}
		if s.counts[alg] == 0 {
			return nil, ErrUnknownKID
		}
		return nil, ErrKIDRequired
	}
	if k := s.byID[kidAlg{kid, alg}]; k != nil {
		return k, nil
	}
	return nil, ErrUnknownKID
}

// StaticKeySource is a KeySource over keys the application supplies: a public key
// read from configuration, or a set it manages itself. SetKeys swaps the whole set
// atomically, which is how keys rotate without a restart.
type StaticKeySource struct {
	set atomic.Pointer[keySet]
}

// NewStaticKeySource returns a source holding keys. Every (kid, alg) must be unique.
func NewStaticKeySource(keys ...*VerificationKey) (*StaticKeySource, error) {
	s := &StaticKeySource{}
	if err := s.SetKeys(keys...); err != nil {
		return nil, err
	}
	return s, nil
}

// SetKeys replaces the key set. Requests in flight finish with whichever set they
// looked up; every later lookup sees the new one. Removing a key revokes it at once,
// including for tokens the verified-token cache holds.
func (s *StaticKeySource) SetKeys(keys ...*VerificationKey) error {
	if len(keys) == 0 {
		return errors.New("jwt: a key source needs at least one key")
	}
	set, _, err := newKeySet(keys, true)
	if err != nil {
		return err
	}
	s.set.Store(set)
	return nil
}

// LookupKey implements KeySource.
func (s *StaticKeySource) LookupKey(kid, alg string) (*VerificationKey, error) {
	set := s.set.Load()
	if set == nil {
		return nil, ErrKeysUnavailable
	}
	return set.lookup(kid, parseAlgID(alg))
}

// Keys returns the current keys.
func (s *StaticKeySource) Keys() []*VerificationKey {
	if set := s.set.Load(); set != nil {
		return append([]*VerificationKey(nil), set.list...)
	}
	return nil
}

// KeySourceKeyfunc adapts a KeySource to the jwt.Keyfunc that JWTAuthMiddleware's
// Keyfunc option takes, so the existing middleware can verify against a rotating
// JWKS. The key is looked up by the token's kid and alg, and the parser's pinned
// SigningMethod must name the same algorithm, so neither can be used to reach a key
// meant for another algorithm.
func KeySourceKeyfunc(src KeySource) jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		alg, _ := t.Header["alg"].(string)
		if t.Method == nil || t.Method.Alg() != alg {
			return nil, ErrTokenAlgorithm
		}
		kid, _ := t.Header["kid"].(string)
		k, err := src.LookupKey(kid, alg)
		if err != nil {
			return nil, err
		}
		return k.Public(), nil
	}
}
