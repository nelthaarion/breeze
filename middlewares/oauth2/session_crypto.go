package oauth2

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"sync"
	"sync/atomic"
)

// aeadFor returns the AES-GCM instance for secret.
//
// Deriving the key, expanding the AES key schedule and building the GCM tables cost a
// couple of microseconds and about a dozen allocations, and they were redone for every
// session cookie read — that is, on every authenticated request — to arrive at the same
// object. The result depends on nothing but the secret, and cipher.AEAD from the standard
// library is safe for concurrent use, so it is built once per secret. A process has a
// handful of secrets (one per configuration), so the cache cannot grow with traffic.
func aeadFor(secret string) (cipher.AEAD, error) {
	if e := lastAEAD.Load(); e != nil && e.secret == secret {
		return e.aead, nil
	}
	if v, ok := aeadBySecret.Load(secret); ok {
		a := v.(cipher.AEAD)
		lastAEAD.Store(&aeadEntry{secret: secret, aead: a})
		return a, nil
	}
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	aeadBySecret.Store(secret, gcm)
	lastAEAD.Store(&aeadEntry{secret: secret, aead: gcm})
	return gcm, nil
}

type aeadEntry struct {
	secret string
	aead   cipher.AEAD
}

var (
	// lastAEAD is the entry used last: the common process has one secret, and this
	// answers it without touching the map.
	lastAEAD     atomic.Pointer[aeadEntry]
	aeadBySecret sync.Map // secret → cipher.AEAD
)

// sealSession encrypts authenticated session material before it is placed in a
// browser cookie. HMAC signing prevents tampering, but it does not prevent a
// browser extension, proxy, log collector, or user inspecting the cookie from
// reading the OAuth token embedded in it. AES-GCM provides confidentiality and
// integrity without introducing server-side session state.
func sealSession(secret, plaintext string) (string, error) {
	gcm, err := aeadFor(secret)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func openSession(secret, encoded string) (string, error) {
	gcm, err := aeadFor(secret)
	if err != nil {
		return "", err
	}
	sealed, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	if len(sealed) < gcm.NonceSize()+gcm.Overhead() {
		return "", errors.New("session cookie is too short")
	}
	nonce := sealed[:gcm.NonceSize()]
	plaintext, err := gcm.Open(nil, nonce, sealed[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("session cookie authentication failed")
	}
	return string(plaintext), nil
}
