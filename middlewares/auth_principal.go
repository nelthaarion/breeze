package middleware

import (
	"errors"
	"strings"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

// auth_principal.go — the identity the authentication middlewares agree on.
//
// JWTVerifyMiddleware, APIKeyMiddleware and HMACSignatureMiddleware each answer
// "who made this request", and a handler should not have to know which of them did.
// They all store a *Principal with ctx.SetPrincipal, which is a plain field on the
// Context and so costs no allocation, and PrincipalFrom reads it back.
//
// A Principal is immutable by construction: its fields are strings and times, and the
// lists (audience, scopes) are only reachable through methods that copy or search.
// That is what lets an authenticator hand the same *Principal to every request made
// with one credential — the verified-token cache does exactly that — without a
// handler on one request being able to change what another request sees.

// Authentication methods recorded in Principal.Method.
const (
	AuthMethodJWT    = "jwt"
	AuthMethodAPIKey = "apikey"
	AuthMethodHMAC   = "hmac"
)

// Principal is an authenticated caller.
type Principal struct {
	// Method is how the caller authenticated: AuthMethodJWT, AuthMethodAPIKey or
	// AuthMethodHMAC.
	Method string
	// Subject is the caller's identity: a token's "sub", the owner of an API key, the
	// key id of a signed request.
	Subject string
	// Issuer is a token's "iss"; empty for other methods.
	Issuer string
	// KeyID identifies the credential: the "kid" that verified a token, the public id
	// of an API key, the signing key of a request.
	KeyID string
	// Tenant is the tenant the credential belongs to, when the credential says.
	Tenant string
	// TokenID is a token's "jti", when it has one.
	TokenID string
	// ExpiresAt is when the credential stops being valid; zero when it does not say.
	ExpiresAt time.Time

	audience []string
	// scopes is either a space-separated list (scopeStr) or an explicit list; one of
	// the two is set. Keeping the OAuth "scope" claim as the string it arrived in means
	// a verified token does not allocate a slice for it.
	scopeStr string
	scopes   []string
	token    *VerifiedToken
}

// ErrNoPrincipal is returned by MustPrincipal-style helpers when the request was not
// authenticated by one of this package's authenticators.
var ErrNoPrincipal = errors.New("middleware: request has no authenticated principal")

// PrincipalFrom returns the principal an authenticator stored on the request.
func PrincipalFrom(ctx *breeze.Context) (*Principal, bool) {
	if ctx == nil {
		return nil, false
	}
	p, ok := ctx.Principal().(*Principal)
	return p, ok && p != nil
}

// HasScope reports whether the principal was granted scope.
func (p *Principal) HasScope(scope string) bool {
	if p == nil || scope == "" {
		return false
	}
	if p.scopes != nil {
		for _, s := range p.scopes {
			if s == scope {
				return true
			}
		}
		return false
	}
	return scopeListHas(p.scopeStr, scope)
}

// HasAllScopes reports whether every scope in required was granted.
func (p *Principal) HasAllScopes(required []string) bool {
	for _, s := range required {
		if !p.HasScope(s) {
			return false
		}
	}
	return true
}

// Scopes returns a copy of the granted scopes.
func (p *Principal) Scopes() []string {
	if p == nil {
		return nil
	}
	if p.scopes != nil {
		return append([]string(nil), p.scopes...)
	}
	return strings.Fields(p.scopeStr)
}

// Audience returns a copy of the audiences a token was issued for.
func (p *Principal) Audience() []string {
	if p == nil {
		return nil
	}
	return append([]string(nil), p.audience...)
}

// HasAudience reports whether the principal's token was issued for aud.
func (p *Principal) HasAudience(aud string) bool {
	if p == nil {
		return false
	}
	for _, a := range p.audience {
		if a == aud {
			return true
		}
	}
	return false
}

// Token returns the verified token a JWT principal was built from, or nil for the
// other methods. Use VerifiedToken.DecodeClaims for claims beyond the registered ones.
func (p *Principal) Token() *VerifiedToken {
	if p == nil {
		return nil
	}
	return p.token
}

// scopeListHas reports whether the space-separated list holds scope, without
// splitting it.
func scopeListHas(list, scope string) bool {
	for len(list) > 0 {
		i := strings.IndexByte(list, ' ')
		var item string
		if i < 0 {
			item, list = list, ""
		} else {
			item, list = list[:i], list[i+1:]
		}
		if item == scope {
			return true
		}
	}
	return false
}
