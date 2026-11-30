package middleware

import (
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/nelthaarion/breeze/v2"
)

// JWTOptions defines configurable JWT authentication behavior.
type JWTOptions struct {
	AccessSecret       string                                            // Secret key for access tokens
	RefreshSecret      string                                            // Secret key for refresh tokens
	SigningMethod      jwt.SigningMethod                                 // e.g., jwt.SigningMethodHS256
	TokenLookup        func(ctx *breeze.Context) (string, string, error) // returns (accessToken, refreshToken, error)
	OnUnauthorized     func(ctx *breeze.Context, err error)              // Optional: custom 401 handler
	UserContextKey     string                                            // Key to store claims in ctx store
	RequiredRoles      []string                                          // Optional: roles required to access the route
	ClaimsValidator    func(claims jwt.MapClaims) bool                   // Optional: extra claim validation
	EnableRefreshToken bool                                              // Enable refresh token support

	// CacheSize, when above zero, keeps up to that many verified access tokens in
	// memory (sharded, evicting an arbitrary entry when full) and accepts a cached
	// token without verifying its signature again until the token's own exp. For a
	// client that sends the same token on every request this removes the HMAC and
	// JSON decoding from the request path. RequiredRoles and ClaimsValidator still
	// run on every request, against a private copy of the claims. Off by default:
	// it trades a little memory, and re-verification on each request, for speed.
	CacheSize int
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
		return "", "", fmt.Errorf("authorization header missing")
	}
	// "Bearer <token>" with exactly one space. Parsed in place: strings.Split
	// allocated a slice on every authenticated request just to count two fields.
	const scheme = "Bearer"
	if len(authHeader) <= len(scheme)+1 || authHeader[len(scheme)] != ' ' ||
		!strings.EqualFold(authHeader[:len(scheme)], scheme) {
		return "", "", fmt.Errorf("invalid authorization header format")
	}
	token := authHeader[len(scheme)+1:]
	if strings.IndexByte(token, ' ') >= 0 {
		return "", "", fmt.Errorf("invalid authorization header format")
	}
	return token, "", nil
}

// DefaultUnauthorizedHandler returns 401 Unauthorized.
func DefaultUnauthorizedHandler(ctx *breeze.Context, _ error) {
	ctx.Status(401)
	ctx.WriteString("Unauthorized")
}

// JWTAuthMiddleware returns a JWT authentication middleware.
//
// # An empty secret is refused
//
// This panics when AccessSecret is empty, and when EnableRefreshToken is set
// without a RefreshSecret. That is not defensiveness about a typo; it closes a
// complete authentication bypass.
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
// mustNormalize makes for the same reason.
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
func JWTAuthMiddleware(opts JWTOptions) breeze.HandlerFunc {
	if opts.AccessSecret == "" {
		panic("breeze/middleware: JWTAuthMiddleware requires a non-empty AccessSecret. " +
			"An empty secret is a valid HMAC key, so every token an attacker signs with \"\" " +
			"would be accepted with whatever claims they chose — including any role. Set " +
			"AccessSecret from the environment.")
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
	}

	if opts.SigningMethod == nil {
		opts.SigningMethod = jwt.SigningMethodHS256
	}
	if opts.UserContextKey == "" {
		opts.UserContextKey = "user"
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

	jwtInstalled.Store(true)
	// The facts the probe reports, held separately from opts on purpose: opts
	// carries the secrets, jwtFacts carries their lengths. See jwtFacts.
	facts.Algorithm = opts.SigningMethod.Alg()
	facts.ContextKey = opts.UserContextKey
	jwtConfig.Store(&facts)
	var cache *jwtCache
	if opts.CacheSize > 0 {
		cache = newJWTCache(opts.CacheSize)
	}
	accessKey := []byte(opts.AccessSecret)

	return func(ctx *breeze.Context) error {
		accessToken, refreshToken, err := opts.TokenLookup(ctx)
		if err != nil {
			opts.OnUnauthorized(ctx, err)
			jwtCounter.Miss()
			return nil
		}

		claims, valid := verifyAccess(cache, accessToken, accessKey, opts.SigningMethod)
		if !valid && opts.EnableRefreshToken && refreshToken != "" {
			// Attempt refresh token. A refresh token is never accepted as an access token.
			refreshClaims, ok := validateJWTType(refreshToken, opts.RefreshSecret, opts.SigningMethod, "refresh")
			if ok {
				// Issue new access token.
				newAccessToken, err := GenerateJWT(opts.AccessSecret, jwt.MapClaims{
					"user_id": refreshClaims["user_id"],
					"role":    refreshClaims["role"],
				}, 15*time.Minute, opts.SigningMethod)
				if err == nil {
					ctx.SetHeader("X-New-Access-Token", newAccessToken)
					claims = refreshClaims
					valid = true
				}
			}
		}

		if !valid {
			opts.OnUnauthorized(ctx, fmt.Errorf("invalid token"))
			jwtCounter.Miss()
			return nil
		}

		// Check roles if specified.
		if len(opts.RequiredRoles) > 0 {
			role, _ := claims["role"].(string)
			found := false
			for _, r := range opts.RequiredRoles {
				if r == role {
					found = true
					break
				}
			}
			if !found {
				opts.OnUnauthorized(ctx, fmt.Errorf("insufficient role"))
				jwtCounter.Miss()
				return nil
			}
		}

		// Extra claims validation.
		if opts.ClaimsValidator != nil && !opts.ClaimsValidator(claims) {
			opts.OnUnauthorized(ctx, fmt.Errorf("claims validation failed"))
			jwtCounter.Miss()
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

// --- Helpers ---

// validateJWT parses and validates a token string.
func validateJWT(tokenString, secret string, method jwt.SigningMethod) (jwt.MapClaims, bool) {
	return validateJWTType(tokenString, secret, method, "access")
}

func validateJWTType(tokenString, secret string, method jwt.SigningMethod, expectedType string) (jwt.MapClaims, bool) {
	return validateJWTKey(tokenString, []byte(secret), method, expectedType)
}

// validateJWTKey is validateJWTType with the HMAC key already converted to bytes,
// so the middleware converts its secret once instead of on every request.
func validateJWTKey(tokenString string, key []byte, method jwt.SigningMethod, expectedType string) (jwt.MapClaims, bool) {
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (any, error) {
		if token.Method.Alg() != method.Alg() {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return key, nil
	})
	if err != nil || !token.Valid {
		return nil, false
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, false
	}
	// Expiration is mandatory for a bearer token. MapClaims treats a missing exp
	// as valid, which would create a token with no upper bound on replay.
	if _, ok := claims["exp"]; !ok {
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

// GenerateJWT generates a new JWT token.
func GenerateJWT(secret string, claims jwt.MapClaims, duration time.Duration, method jwt.SigningMethod) (string, error) {
	if method == nil {
		method = jwt.SigningMethodHS256
	}
	cloned := make(jwt.MapClaims, len(claims)+1)
	for k, v := range claims {
		cloned[k] = v
	}
	cloned["exp"] = time.Now().Add(duration).Unix()
	token := jwt.NewWithClaims(method, cloned)
	return token.SignedString([]byte(secret))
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
