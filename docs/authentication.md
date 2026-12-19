# Authentication: JWT/JWKS, API keys, signed requests

Three opt-in middlewares in `middlewares` (`import middleware "github.com/nelthaarion/breeze/v2/middlewares"`).
`JWTAuthMiddleware` remains available. By default these middlewares use `ctx.SetPrincipal` to
store a `*middleware.Principal` directly on the context. A custom claims hook may return another type.
Treat the stored principal as read-only:

```go
p, ok := middleware.PrincipalFrom(ctx) // p.Method is "jwt", "apikey" or "hmac"
if ok && p.HasScope("orders:write") { ... }
```

## `JWTVerifyMiddleware(JWTVerifyOptions)` — tokens from an identity provider

```go
src, err := middleware.NewJWKSKeySource(middleware.JWKSOptions{URL: "https://idp.example/.well-known/jwks.json"})
if err != nil { log.Fatal(err) } // keep the source open for the lifetime of the service
router.Use(middleware.JWTVerifyMiddleware(middleware.JWTVerifyOptions{
    Keys:      src,
    Issuers:   []string{"https://idp.example/"},
    Audiences: []string{"orders-api"},
    Leeway:    30 * time.Second,
    CacheSize: 10_000,
}))
```

| Field | Default | Meaning |
|---|---|---|
| `Keys` | required | `KeySource`: `NewJWKSKeySource` or `NewStaticKeySource` |
| `Algorithms` | EdDSA, ES256, RS256 | accepted `alg`; anything else (`none`, `HS*`, `PS*`) is refused at construction |
| `Issuers` / `Audiences` | none | exact `iss`; `aud` must contain one |
| `Leeway` | 0 | clock skew on `exp`/`nbf`/`iat` |
| `MaxTokenAge` | 0 | refuse tokens whose `iat` is older (requires `iat`) |
| `ExpectedType` | "" | e.g. `at+jwt` (RFC 9068), case-insensitive, `application/` optional |
| `RequiredScopes` | none | all must be in `scope` (space-separated) or `scp`; else 403 `insufficient_scope` |
| `Claims` | built-in | hook `(ctx, *VerifiedToken) (principal any, error)`; an error is a 403 |
| `ContextKey` | "" | also `ctx.Set(key, principal)` (costs the store map) |
| `CacheSize` | 0 | verified-token cache (see below) |
| `MaxTokenBytes` | 8 KiB | |
| `TokenLookup`, `OnUnauthorized`, `Events`, `Now` | | as in the other auth middlewares |

**Security properties.** A `VerificationKey` is bound to one algorithm, and a key is looked up by the token's
`(kid, alg)`: there is no HMAC algorithm in this path, so `alg: none` and the RS256→HS256 confusion attack
have nothing to land on. The header is parsed by a strict reader (case-sensitive member names, duplicate
`alg`/`kid`/`typ` refused, raw control characters refused); `crit`, `b64`, `enc`, `zip` and `cty: JWT` are
refused; `jku`/`jwk`/`x5u`/`x5c` are ignored (a key the token names is a key the attacker chose). Tokens with
characters outside base64url, padding or non-canonical base64 are refused. `exp` is required; ES256 signatures
must be the JWS raw `r||s` form.

**Cache.** A verified token is kept until its own `exp`. Every hit re-asks the key source for the token's
`(kid, alg)` and requires the *same key object*: removing or rotating out a key revokes every cached token it
signed on the next request after that change is visible to the source.

**Errors** for `OnUnauthorized` (`errors.Is`): `ErrTokenMalformed`, `ErrTokenTooLarge`, `ErrTokenAlgorithm`,
`ErrTokenHeader`, `ErrTokenType`, `ErrTokenSignature`, `ErrTokenExpired`, `ErrTokenNoExpiry`,
`ErrTokenNotYetValid`, `ErrTokenIssuedFuture`, `ErrTokenTooOld`, `ErrTokenIssuer`, `ErrTokenAudience`,
`ErrTokenClaims`, `ErrUnknownKID`, `ErrKIDRequired`, `ErrKeysUnavailable`, `ErrInsufficientScope`,
`ErrPrincipalRejected`. None of them is written to the response body.

`VerifyJWT(token, opts)` and `NewJWTVerifier(opts).Verify(token)` apply the same rules outside HTTP
(WebSocket messages, queue payloads). `KeySourceKeyfunc(src)` lets the existing `JWTAuthMiddleware` verify
against a rotating key source through its `Keyfunc` option.

### Key sources

`NewStaticKeySource(keys...)` holds keys you supply; `SetKeys` swaps the set atomically (rotation without a
restart). `NewVerificationKey(kid, alg, publicKey)` validates the key: Ed25519 (32 bytes), P-256 (point
validated on the curve), RSA 2048–8192 bits; a private key is refused.

`NewJWKSKeySource(JWKSOptions)` follows a JWKS URL:

* **Refresh on demand.** Lookups use the in-memory set. Background refreshes run one at a
  time. A token naming an unknown `kid` triggers a refresh (at most once per `MinRefreshInterval`, default
  30 s) and is refused until it lands.
* **Freshness** from `Cache-Control: max-age`, clamped to `[MinRefreshInterval, MaxRefreshInterval]`
  (30 s – 24 h), else `RefreshInterval` (15 min). `ETag`/`304` supported.
* **Failure:** keeps the last good set, retries with exponential backoff (1 s doubling to `MaxBackoff`, 5 min,
  ±20 % jitter). The stale set stays usable for `StaleIfError` (24 h) past its freshness, then lookups fail
  closed with `ErrKeysUnavailable`. A negative `StaleIfError` keeps it forever.
* **Hardening:** https only (unless `AllowInsecureHTTP`), 1 MiB document cap, 100 keys, TLS ≥ 1.2, ≤ 3
  redirects and never to http. Keys with `use` ≠ `sig`, `key_ops` without `verify`, private material (`d`),
  unsupported types/curves, small RSA, off-curve points or an `alg` that disagrees with the key type are
  skipped and counted; a document with no usable key is an error that keeps the previous set. An unchanged
  key keeps its identity across refreshes, so cached tokens stay cached.
* `Refresh(ctx)`, `Stats()`, `Close()`; `OnRefresh` observes every fetch. `JWKSDocument(keys...)` renders a
  set for an issuer built on Breeze.

## `APIKeyMiddleware(APIKeyOptions)`

Keys are `<id>.<secret>`: the id is public (stored as `Principal.KeyID`), the secret is 32 random bytes in
base64url and only its hash is stored — `HMAC-SHA256(pepper, secret)`, or SHA-256 without a pepper. A fast hash
is correct for a 256-bit secret; a slow one would only be a denial-of-service lever.

```go
key, rec, _ := middleware.GenerateAPIKey("live", pepper) // give key to the client once; store rec
store := middleware.NewMemoryAPIKeyStore(0)
_ = store.Put(*rec)
router.Use(middleware.APIKeyMiddleware(middleware.APIKeyOptions{Store: store, Pepper: pepper,
    RequiredScopes: []string{"orders:read"}}))
```

* Header `X-API-Key`, or `Authorization: ApiKey <key>`.
* Fixed-size digest comparison; an unknown id still computes a hash and uses a dummy digest.
  This is not a constant-time guarantee for the entire request, cache or external store. A disabled or
  expired key is reported only after the secret matches.
* `NegativeCacheTTL` (30 s) keeps floods of made-up ids off the store; `PositiveCacheTTL` (off) trades
  revocation latency for store load; both bounded by `CacheSize`.
* Brute force: `Throttle` (`AuthThrottle`); default `NewFailureThrottle` — 20 failures per minute per client
  (trusted client IP via `ctx.ClientIP()`, IPv6 by /64) → blocked for a minute (429 + `Retry-After`). A success
  never lifts a block. Bounded by `MaxClients`.
* The store runs on the request path: use an in-memory store (`MemoryAPIKeyStore`: `Put`/`Delete` take effect
  for the next request), or `HandleBlocking` routes for a store that does I/O.

## `HMACSignatureMiddleware(HMACSignatureOptions)` and `SignRequest`

For webhooks and service calls. The MAC (HMAC-SHA256) covers
`BREEZE-HMAC-SHA256-V1 \n keyID \n timestamp \n nonce \n METHOD \n rawPath \n canonicalQuery \n base64url(SHA-256(body))`,
sent as `X-Signature-Key`, `X-Signature-Timestamp`, `X-Signature-Nonce`, `X-Content-SHA256`,
`X-Signature: v1=<mac>`.

```go
h, _ := middleware.SignRequest("POST", "/hooks/orders?x=1", body, "partner-1", secret, time.Now())
h.Apply(req.Header.Set)            // or middleware.SignHTTPRequest(req, "partner-1", secret)
```

* `Window` (5 min) either side of the server clock; a nonce is accepted once per key within it. Nonces are
  recorded only after the MAC verified; the bounded cache sweeps expired entries; when full of live nonces it
  refuses (503) instead of forgetting one. Nonces are held in the middleware instance; replay protection
  does not extend across independent instances or restarts. Use TLS to protect requests in transit.
* `SigningKeyStore` returns all currently valid secrets for a key, so secrets rotate with an overlap
  (`MemorySigningKeyStore.Set(id, newSecret, oldSecret)`).
* Every secret is tried (constant work); body hash and MAC comparisons are constant-time.

## Diagnostics

Probes `jwt_verify`, `apikey`, `hmac_signature` (JWKS freshness, failures, unknown kids, cache sizes, live
nonces). They never expose a key or a secret.

## Measured costs (Windows/amd64, Go 1.27.4, fixed CPU affinity, 10 samples per case)

| | time/op | allocs/op |
|---|---|---|
| verify EdDSA / ES256 / RS256, uncached | 172 µs / 195 µs / 147 µs | 3 / 13 / 12 |
| same through golang-jwt (`JWTAuthMiddleware`'s parser) | 221 µs / 229 µs / 145 µs | 44 / 66 / 55 |
| middleware, verified-token cache hit | 0.28–0.35 µs | 0 |
| API key (HMAC pepper, in-memory store) | 0.84 µs | 2 |

Results are workload-specific. The allocation column is the integer value reported by Go benchmarks.
