package middleware

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

// JWTOptions defines configurable JWT authentication behavior.
type JWTOptions struct {
	AccessSecret       string                                            // Secret key for access tokens (HMAC)
	RefreshSecret      string                                            // Secret key for refresh tokens
	SigningMethod      jwt.SigningMethod                                 // e.g., jwt.SigningMethodHS256
	TokenLookup        func(ctx *breeze.Context) (string, string, error) // returns (accessToken, refreshToken, error)
	OnUnauthorized     func(ctx *breeze.Context, err error)              // Optional: custom 401 handler
	UserContextKey     string                                            // Key to store claims in ctx store
	RequiredRoles      []string                                          // Optional: roles required to access the route
	ClaimsValidator    func(claims jwt.MapClaims) bool                   // Optional: extra claim validation
	EnableRefreshToken bool                                              // Enable refresh token support

	// AccessKey is the key access tokens are verified with, for the algorithms that
	// do not use a shared secret: a *rsa.PublicKey for RS256/PS256 and friends, a
	// *ecdsa.PublicKey for ES256, an ed25519.PublicKey for EdDSA — the case where an
	// identity provider (Auth0, Keycloak, Cognito, Firebase) signs the tokens and this
	// service only checks them. SigningMethod must name the algorithm; it is pinned, so a
	// token cannot pick its own, which is what stops an attacker presenting an HS256
	// token "signed" with your public key.
	//
	// Set exactly one of AccessSecret, AccessKey and Keyfunc. Refresh tokens are not
	// supported with AccessKey or Keyfunc: the middleware would have to sign the new
	// access token itself, and the issuer owns the key that can.
	AccessKey any

	// Keyfunc chooses the verification key per token, for keys that rotate: look the
	// token's "kid" header up in a JWKS set. The algorithm is still pinned to
	// SigningMethod before Keyfunc is called. See AccessKey for the rest.
	Keyfunc jwt.Keyfunc

	// Issuer, when set, requires the token's "iss" claim to equal it.
	Issuer string

	// Audience, when set, requires the token's "aud" claim to include it. Without
	// this a token minted for another service that shares the signing key is accepted
	// here.
	Audience string

	// Leeway is how far the clocks of issuer and verifier may disagree: exp and nbf
	// are checked that much more leniently. Default none.
	Leeway time.Duration

	// RoleClaim is the claim RequiredRoles is checked against. Default "role". The
	// claim may be a string or an array of strings ("roles": ["admin", "user"]); the
	// request passes if any value is one of RequiredRoles. A token without the claim
	// has no role.
	RoleClaim string

	// RefreshedAccessTTL is the lifetime of the access token minted from a valid
	// refresh token (sent back in X-New-Access-Token). Default 15 minutes.
	RefreshedAccessTTL time.Duration

	// Events, when non-nil, receives an events.AuthenticationFailed for every
	// request this middleware rejects, so rejected logins appear on the dashboard's
	// Events page and anything subscribed (an audit trail, a rate limiter, an alert on
	// a burst) sees them as data. Published only when something would receive the
	// event. The reason is a short fixed phrase; the token and the error text, which
	// can echo parts of it, are never published.
	Events *events.Bus

	// CacheSize, when above zero, keeps up to that many verified access tokens in
	// memory (sharded, evicting an arbitrary entry when full) and accepts a cached
	// token without verifying its signature again until the token's own exp. For a
	// client that sends the same token on every request this removes the HMAC and
	// JSON decoding from the request path. RequiredRoles and ClaimsValidator still
	// run on every request, against a private copy of the claims. Off by default:
	// it trades a little memory, and re-verification on each request, for speed.
	CacheSize int
}

// The reasons a request is turned away, as the error OnUnauthorized receives. They are
// sentinels so a handler can tell them apart with errors.Is; the messages are unchanged.
var (
	// ErrNoToken: the request carried no credentials.
	ErrNoToken = errors.New("authorization header missing")
	// ErrMalformedAuthorization: the Authorization header was not "Bearer <token>".
	ErrMalformedAuthorization = errors.New("invalid authorization header format")
	// ErrInvalidToken: the token failed verification — bad signature, expired, wrong
	// issuer or audience, wrong type or algorithm.
	ErrInvalidToken = errors.New("invalid token")
	// ErrInsufficientRole: a valid token whose role is not one of RequiredRoles.
	ErrInsufficientRole = errors.New("insufficient role")
	// ErrClaimsRejected: a valid token that ClaimsValidator refused.
	ErrClaimsRejected = errors.New("claims validation failed")
)

// TokenLookupFunc is the shape of JWTOptions.TokenLookup: it returns the access token,
// the refresh token if the request carries one, and an error if there is no usable
// access token.
type TokenLookupFunc = func(ctx *breeze.Context) (string, string, error)

// CookieTokenLookup reads the access token from a cookie. A cookie is sent by the
// browser on every request to the site, including ones another site tricks it into
// making, so a cookie-borne token needs CSRF protection the Authorization header does
// not.
func CookieTokenLookup(name string) TokenLookupFunc {
	return func(ctx *breeze.Context) (string, string, error) {
		if v := cookieValue(ctx.Req.Header["cookie"], name); v != "" {
			return v, "", nil
		}
		return "", "", ErrNoToken
	}
}

// QueryTokenLookup reads the access token from a query parameter. Use it only where a
// header cannot be set — a WebSocket upgrade or EventSource from a browser, a download
// link. URLs end up in logs, browser history and Referer headers, so a token there is
// exposed in ways a header is not; prefer short-lived tokens.
func QueryTokenLookup(param string) TokenLookupFunc {
	return func(ctx *breeze.Context) (string, string, error) {
		if v := ctx.Query(param); v != "" {
			return v, "", nil
		}
		return "", "", ErrNoToken
	}
}

// ChainTokenLookup tries each lookup in order and uses the first that yields a token.
// When none does, the error is the first lookup's, which is the one most likely to say
// what the client should have sent.
func ChainTokenLookup(lookups ...TokenLookupFunc) TokenLookupFunc {
	return func(ctx *breeze.Context) (string, string, error) {
		var first error
		for _, l := range lookups {
			access, refresh, err := l(ctx)
			if err == nil && access != "" {
				return access, refresh, nil
			}
			if first == nil {
				first = err
			}
		}
		if first == nil {
			first = ErrNoToken
		}
		return "", "", first
	}
}

// DefaultTokenLookup extracts access token from Authorization header.
//
// FIX: Header keys are stored lowercased by breeze.ParseHTTPRequest
// (request.go, lowerHeaderKey). The previous code looked up
// ctx.Req.Header["Authorization"] (mixed case) which always returned ""
// in production, causing every authenticated request to be rejected as
// "authorization header missing". The bench setup masked this because
// it set the key with the mixed case the middleware expected.
func DefaultTokenLookup(ctx *breeze.Context) (string, string, error) {
	authHeader := ctx.Req.Header["authorization"]
	if authHeader == "" {
		return "", "", ErrNoToken
	}
	// "Bearer <token>" with exactly one space. Parsed in place: strings.Split
	// allocated a slice on every authenticated request just to count two fields.
	const scheme = "Bearer"
	if len(authHeader) <= len(scheme)+1 || authHeader[len(scheme)] != ' ' ||
		!strings.EqualFold(authHeader[:len(scheme)], scheme) {
		return "", "", ErrMalformedAuthorization
	}
	token := authHeader[len(scheme)+1:]
	if strings.IndexByte(token, ' ') >= 0 {
		return "", "", ErrMalformedAuthorization
	}
	return token, "", nil
}

// DefaultUnauthorizedHandler returns 401 Unauthorized with the WWW-Authenticate
// challenge RFC 9110 requires on every 401 (and RFC 6750 defines for bearer tokens): a
// client, and the browser's own authentication UI, learn from it which scheme to retry
// with. The challenge names an error only where RFC 6750 says to — "invalid_request" for
// a malformed header and "invalid_token" for a token that failed verification — and is a
// bare "Bearer" when the request carried nothing to complain about.
func DefaultUnauthorizedHandler(ctx *breeze.Context, err error) {
	ctx.Status(401)
	ctx.SetHeader("WWW-Authenticate", bearerChallenge(err))
	ctx.WriteString("Unauthorized")
}

func bearerChallenge(err error) string {
	switch {
	case errors.Is(err, ErrMalformedAuthorization):
		return `Bearer error="invalid_request"`
	case errors.Is(err, ErrInvalidToken):
		return `Bearer error="invalid_token"`
	}
	return "Bearer"
}

// JWTAuthMiddleware returns a JWT authentication middleware.
//
// # An empty secret is refused
//
// This panics when AccessSecret is empty (and neither AccessKey nor Keyfunc is set), and
// when EnableRefreshToken is set without a RefreshSecret. That is not defensiveness about
// a typo; it closes a complete authentication bypass.
//
// HS256 signs with whatever key it is given, including a zero-length one. A
// middleware constructed with no secret therefore accepts any token an attacker
// signs with "" — which anyone can do, because the key is public knowledge. Every
// request would arrive authenticated, with attacker-chosen claims, including
// "role": "admin". Nothing in the request or the logs would look wrong.
//
// A panic at construction is the only correct response. Returning an error would
// have to be checked, and a middleware constructor's error is exactly the kind
// that gets assigned to _ in a setup function; refusing every request would turn a
// misconfiguration into an outage with no explanation. This fails at startup, in
// the developer's terminal, naming the field — the same choice oauth2's
// mustNormalize makes for the same reason. The other contradictions in the options
// (two kinds of key, an asymmetric algorithm with a shared secret, refresh tokens
// without a secret to sign them) are refused the same way.
//
// # Claims storage
//
// FIX: The original code stored claims via ctx.SetParam with
// fmt.Sprintf("%v", claims), which produced an unparseable Go map
// representation like "map[exp:...]". Downstream handlers could not
// recover the claims. We now use ctx.Set (typed store) so handlers
// can retrieve claims with a type assertion:
//
//	claims, ok := ctx.Get("user").(jwt.MapClaims)
//
// Performance: ctx.Set lazy-allocates the store map on first use (one
// allocation, capacity 4). This is cheaper than fmt.Sprintf + SetParam
// which allocated a formatted string on every authenticated request.
//
// # Refresh
//
// When the access token is missing or invalid and EnableRefreshToken is set, a valid
// refresh token (type "refresh", signed with RefreshSecret) is exchanged for a new
// access token, sent back in X-New-Access-Token and used for this request. The new token
// carries the refresh token's claims, minus its own lifecycle ones (exp, iat, nbf, jti,
// type), so identity claims beyond user_id and role — a tenant, scopes, an email — are not
// lost across a refresh; the handler sees exactly the claims the new token holds.
func JWTAuthMiddleware(opts JWTOptions) breeze.HandlerFunc {
	hmacMode := opts.AccessKey == nil && opts.Keyfunc == nil
	switch {
	case hmacMode && opts.AccessSecret == "":
		panic("breeze/middleware: JWTAuthMiddleware requires a non-empty AccessSecret. " +
			"An empty secret is a valid HMAC key, so every token an attacker signs with \"\" " +
			"would be accepted with whatever claims they chose — including any role. Set " +
			"AccessSecret from the environment.")
	case !hmacMode && (opts.AccessSecret != "" || (opts.AccessKey != nil && opts.Keyfunc != nil)):
		panic("breeze/middleware: JWTAuthMiddleware was given more than one way to verify tokens. " +
			"Set exactly one of AccessSecret, AccessKey and Keyfunc.")
	case !hmacMode && opts.SigningMethod == nil:
		panic("breeze/middleware: JWTAuthMiddleware with AccessKey or Keyfunc requires SigningMethod. " +
			"The algorithm is pinned so that a token cannot choose how it is verified; there is " +
			"no safe default when the key is not a shared secret.")
	case !hmacMode && opts.EnableRefreshToken:
		panic("breeze/middleware: JWTAuthMiddleware cannot refresh with AccessKey or Keyfunc. " +
			"A refresh exchanges the refresh token for an access token this middleware signs, " +
			"and with a public key it cannot: the identity provider that holds the private key " +
			"must issue the refresh as well.")
	}
	if opts.EnableRefreshToken && opts.RefreshSecret == "" {
		panic("breeze/middleware: JWTAuthMiddleware has EnableRefreshToken set but no " +
			"RefreshSecret. Refresh tokens would then be verified against an empty key, so an " +
			"attacker-signed refresh token would mint a valid access token. Set RefreshSecret, " +
			"or leave EnableRefreshToken off.")
	}

	// Recorded before the defaults below overwrite the nils, or every report
	// would claim a custom lookup and a custom 401 handler.
	facts := jwtFacts{
		SecretBytes:     len(opts.AccessSecret),
		RefreshEnabled:  opts.EnableRefreshToken,
		RefreshBytes:    len(opts.RefreshSecret),
		RequiredRoles:   opts.RequiredRoles,
		CustomLookup:    opts.TokenLookup != nil,
		CustomValidator: opts.ClaimsValidator != nil,
		CustomUnauth:    opts.OnUnauthorized != nil,
		Issuer:          opts.Issuer != "",
		Audience:        opts.Audience != "",
		Leeway:          opts.Leeway,
		PublishesEvents: opts.Events != nil,
		RotatingKeys:    opts.Keyfunc != nil,
	}

	if opts.SigningMethod == nil {
		opts.SigningMethod = jwt.SigningMethodHS256
	}
	if opts.UserContextKey == "" {
		opts.UserContextKey = "user"
	}
	if opts.RoleClaim == "" {
		opts.RoleClaim = "role"
	}
	if opts.RefreshedAccessTTL <= 0 {
		opts.RefreshedAccessTTL = 15 * time.Minute
	}
	if opts.TokenLookup == nil {
		opts.TokenLookup = func(ctx *breeze.Context) (string, string, error) {
			tk, _, err := DefaultTokenLookup(ctx)
			// The refresh token travels in X-Refresh-Token. It used to be
			// discarded here, so EnableRefreshToken did nothing at all unless the
			// caller wrote their own TokenLookup.
			return tk, ctx.Req.Header["x-refresh-token"], err
		}
	}
	if opts.OnUnauthorized == nil {
		opts.OnUnauthorized = DefaultUnauthorizedHandler
	}

	// The verification key. For a shared secret it is the secret's bytes, converted
	// once here and not on every request.
	var keyfunc jwt.Keyfunc
	switch {
	case opts.Keyfunc != nil:
		keyfunc = opts.Keyfunc
	case opts.AccessKey != nil:
		mustMatchKeyType(opts.SigningMethod, opts.AccessKey)
		if b, ok := opts.AccessKey.([]byte); ok {
			facts.SecretBytes = len(b)
		}
		key := opts.AccessKey
		keyfunc = func(*jwt.Token) (any, error) { return key, nil }
	default:
		keyfunc = staticKey([]byte(opts.AccessSecret))
	}

	jwtInstalled.Store(true)
	// The facts the probe reports, held separately from opts on purpose: opts
	// carries the secrets, jwtFacts carries their lengths. See jwtFacts.
	facts.Algorithm = opts.SigningMethod.Alg()
	facts.ContextKey = opts.UserContextKey
	facts.RoleClaim = opts.RoleClaim
	jwtConfig.Store(&facts)

	var cache *jwtCache
	if opts.CacheSize > 0 {
		cache = newJWTCache(opts.CacheSize)
	}

	// One parser per key, built once. jwt.Parse builds a parser and a closure on every
	// call; these are goroutine-safe and carry the algorithm pin and the claim checks.
	parse := jwtParseOptions(&opts)
	access := &jwtVerifier{parser: jwt.NewParser(parse...), keyfunc: keyfunc}
	var refresh *jwtVerifier
	if opts.EnableRefreshToken {
		refresh = &jwtVerifier{parser: jwt.NewParser(parse...), keyfunc: staticKey([]byte(opts.RefreshSecret))}
	}
	accessKey := []byte(opts.AccessSecret)

	return func(ctx *breeze.Context) error {
		accessToken, refreshToken, err := opts.TokenLookup(ctx)
		if err != nil {
			reject(&opts, ctx, err)
			return nil
		}

		claims, valid := verifyAccess(cache, accessToken, access)
		if !valid && refresh != nil && refreshToken != "" {
			// Attempt refresh token. A refresh token is never accepted as an access token.
			if c, ok := refreshAccess(ctx, refresh, refreshToken, accessKey, &opts); ok {
				claims, valid = c, true
			}
		}

		if !valid {
			reject(&opts, ctx, ErrInvalidToken)
			return nil
		}

		// Check roles if specified.
		if len(opts.RequiredRoles) > 0 && !hasRole(claims, opts.RoleClaim, opts.RequiredRoles) {
			reject(&opts, ctx, ErrInsufficientRole)
			return nil
		}

		// Extra claims validation.
		if opts.ClaimsValidator != nil && !opts.ClaimsValidator(claims) {
			reject(&opts, ctx, ErrClaimsRejected)
			return nil
		}

		// FIX: Store claims as a typed value instead of a fmt.Sprintf string.
		// Downstream handlers retrieve with:
		//   claims, ok := ctx.Get("user").(jwt.MapClaims)
		ctx.Set(opts.UserContextKey, claims)
		jwtCounter.Hit()
		return ctx.Next()
	}
}

// reject answers an unauthenticated request: the application's handler, the count, and
// the event.
func reject(opts *JWTOptions, ctx *breeze.Context, err error) {
	opts.OnUnauthorized(ctx, err)
	jwtCounter.Miss()
	if opts.Events != nil && events.HasAudienceBus[events.AuthenticationFailed](opts.Events) {
		publishAuthFailure(opts.Events, ctx, err)
	}
}

func publishAuthFailure(bus *events.Bus, ctx *breeze.Context, err error) {
	defer func() { _ = recover() }() // a listener's panic must not turn a 401 into a 500
	ip := ctx.RemoteAddr()
	if host, _, splitErr := net.SplitHostPort(ip); splitErr == nil {
		ip = host
	}
	_ = events.EmitBus(bus, events.AuthenticationFailed{
		Reason:    authFailureReason(err),
		Method:    "jwt",
		RemoteIP:  ip,
		RequestID: strings.Clone(requestIDOf(ctx)),
		Time:      time.Now(),
	})
}

// authFailureReason is a fixed phrase for each way of failing. The error's own text is
// not used: a custom lookup's error can quote the header it choked on, and this event
// reaches logs and the dashboard.
func authFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrNoToken):
		return "no token presented"
	case errors.Is(err, ErrMalformedAuthorization):
		return "malformed authorization header"
	case errors.Is(err, ErrInvalidToken):
		return "invalid or expired token"
	case errors.Is(err, ErrInsufficientRole):
		return "role not permitted"
	case errors.Is(err, ErrClaimsRejected):
		return "claims rejected"
	}
	return "token lookup failed"
}

// refreshAccess exchanges a valid refresh token for a new access token: it is sent back in
// X-New-Access-Token, and its claims are the claims of this request.
func refreshAccess(ctx *breeze.Context, refresh *jwtVerifier, refreshToken string, accessKey []byte, opts *JWTOptions) (jwt.MapClaims, bool) {
	rc, ok := refresh.verify(refreshToken, "refresh")
	if !ok {
		return nil, false
	}
	// Everything the refresh token says about the user carries over; what is about
	// the refresh token itself does not. (This used to copy user_id and role and
	// nothing else, so a tenant, scopes or an email were gone after a refresh.)
	claims := make(jwt.MapClaims, len(rc)+1)
	for k, v := range rc {
		switch k {
		case "exp", "iat", "nbf", "jti", "type":
			continue
		}
		claims[k] = v
	}
	exp := time.Now().Add(opts.RefreshedAccessTTL).Unix()
	claims["exp"] = exp
	signed, err := jwt.NewWithClaims(opts.SigningMethod, claims).SignedString(accessKey)
	if err != nil {
		return nil, false
	}
	// A parsed token's numbers are float64; the handler gets the same type here, so a
	// refreshed request and an ordinary one look alike.
	claims["exp"] = float64(exp)
	ctx.SetHeader("X-New-Access-Token", signed)
	return claims, true
}

// hasRole reports whether the claim holds one of the required roles. It is a string or
// an array of strings; a token without the claim has no role, and so matches nothing.
func hasRole(claims jwt.MapClaims, claim string, required []string) bool {
	switch v := claims[claim].(type) {
	case string:
		return inList(v, required)
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && inList(s, required) {
				return true
			}
		}
	case []string:
		for _, s := range v {
			if inList(s, required) {
				return true
			}
		}
	}
	return false
}

func inList(s string, list []string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// --- Verification ---

// staticKey returns a Keyfunc that always answers with the same key.
func staticKey(key any) jwt.Keyfunc {
	return func(*jwt.Token) (any, error) { return key, nil }
}

// jwtParseOptions are the options every verification here uses: the algorithm is
// pinned (a token cannot choose how it is verified — "none", or HS256 against an RSA
// public key, are the classic attacks), an expiry is required (a bearer token without
// one can be replayed forever; MapClaims treats a missing exp as valid), and the
// configured issuer, audience and leeway are applied.
func jwtParseOptions(opts *JWTOptions) []jwt.ParserOption {
	po := []jwt.ParserOption{
		jwt.WithValidMethods([]string{opts.SigningMethod.Alg()}),
		jwt.WithExpirationRequired(),
	}
	if opts.Leeway > 0 {
		po = append(po, jwt.WithLeeway(opts.Leeway))
	}
	if opts.Issuer != "" {
		po = append(po, jwt.WithIssuer(opts.Issuer))
	}
	if opts.Audience != "" {
		po = append(po, jwt.WithAudience(opts.Audience))
	}
	return po
}

// mustMatchKeyType panics unless key is the kind of key method verifies with. Without
// this a private key where the public one belongs, or an HMAC secret handed to RS256,
// would make every token fail verification with nothing to say why.
func mustMatchKeyType(method jwt.SigningMethod, key any) {
	var ok bool
	var want string
	switch method.(type) {
	case *jwt.SigningMethodRSA, *jwt.SigningMethodRSAPSS:
		_, ok = key.(*rsa.PublicKey)
		want = "*rsa.PublicKey"
	case *jwt.SigningMethodECDSA:
		_, ok = key.(*ecdsa.PublicKey)
		want = "*ecdsa.PublicKey"
	case *jwt.SigningMethodEd25519:
		_, ok = key.(ed25519.PublicKey)
		want = "ed25519.PublicKey"
	case *jwt.SigningMethodHMAC:
		_, ok = key.([]byte)
		want = "[]byte"
	default:
		return // a method this package does not know: the library will say if it is wrong
	}
	if !ok {
		panic(fmt.Sprintf("breeze/middleware: JWTAuthMiddleware AccessKey is a %T, but %s verifies with a %s "+
			"(the public key, not the private one)", key, method.Alg(), want))
	}
}

// jwtVerifier verifies tokens of one kind with one key.
type jwtVerifier struct {
	parser  *jwt.Parser
	keyfunc jwt.Keyfunc
}

// verify parses and validates a token, and checks it is of the expected type. A token
// with a "type" claim must have the expected one; a refresh token must have type
// "refresh". An access token without a type claim is accepted, as it always was.
func (v *jwtVerifier) verify(tokenString, expectedType string) (jwt.MapClaims, bool) {
	token, err := v.parser.Parse(tokenString, v.keyfunc)
	if err != nil || !token.Valid {
		return nil, false
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, false
	}
	if typ, ok := claims["type"].(string); ok && typ != expectedType {
		return nil, false
	}
	if expectedType == "refresh" && claims["type"] != "refresh" {
		return nil, false
	}
	return claims, true
}

// validateJWT parses and validates a token string.
func validateJWT(tokenString, secret string, method jwt.SigningMethod) (jwt.MapClaims, bool) {
	return validateJWTType(tokenString, secret, method, "access")
}

func validateJWTType(tokenString, secret string, method jwt.SigningMethod, expectedType string) (jwt.MapClaims, bool) {
	return validateJWTKey(tokenString, []byte(secret), method, expectedType)
}

// validateJWTKey is validateJWTType with the HMAC key already converted to bytes. It
// builds a verifier per call, which the middleware does not: it exists for the helpers
// above and for tests.
func validateJWTKey(tokenString string, key []byte, method jwt.SigningMethod, expectedType string) (jwt.MapClaims, bool) {
	v := &jwtVerifier{
		parser:  jwt.NewParser(jwt.WithValidMethods([]string{method.Alg()}), jwt.WithExpirationRequired()),
		keyfunc: staticKey(key),
	}
	return v.verify(tokenString, expectedType)
}

// GenerateJWT generates a new JWT token.
func GenerateJWT(secret string, claims jwt.MapClaims, duration time.Duration, method jwt.SigningMethod) (string, error) {
	return GenerateJWTWithKey([]byte(secret), claims, duration, method)
}

// GenerateJWTWithKey is GenerateJWT for any signing method: key is whatever method signs
// with — a []byte secret for HS256, a *rsa.PrivateKey for RS256, a *ecdsa.PrivateKey
// for ES256, an ed25519.PrivateKey for EdDSA.
func GenerateJWTWithKey(key any, claims jwt.MapClaims, duration time.Duration, method jwt.SigningMethod) (string, error) {
	if method == nil {
		method = jwt.SigningMethodHS256
	}
	cloned := make(jwt.MapClaims, len(claims)+1)
	for k, v := range claims {
		cloned[k] = v
	}
	cloned["exp"] = time.Now().Add(duration).Unix()
	token := jwt.NewWithClaims(method, cloned)
	return token.SignedString(key)
}

// GenerateRefreshToken generates a refresh token.
func GenerateRefreshToken(secret string, claims jwt.MapClaims, duration time.Duration, method jwt.SigningMethod) (string, error) {
	if method == nil {
		method = jwt.SigningMethodHS256
	}
	cloned := make(jwt.MapClaims, len(claims)+2)
	for k, v := range claims {
		cloned[k] = v
	}
	cloned["exp"] = time.Now().Add(duration).Unix()
	cloned["type"] = "refresh"
	token := jwt.NewWithClaims(method, cloned)
	return token.SignedString([]byte(secret))
}
