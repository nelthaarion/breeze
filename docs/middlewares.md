# Middleware

Every middleware Breeze ships, what each one does, and the order to install them
in.

```go
import middleware "github.com/nelthaarion/breeze/v2/middlewares"

router.Use(middleware.RecoveryMiddleware())            // outermost
router.Use(middleware.LoggingMiddleware())
router.Use(middleware.NewRateLimiter(middleware.RateLimiterOptions{
    Requests: 100,
    Per:      time.Minute,
}))
router.Use(middleware.CORSMiddleware(middleware.CORSOptions{AllowOrigins: "*"}))
router.Use(middleware.DefaultSecurityMiddleware())
router.Use(middleware.CompressionMiddleware())         // innermost
```

The package is `middlewares` on disk and `middleware` in Go. Every import site
aliases it, as above — see
[`repository-structure.md`](./repository-structure.md#known-deviation-kept-deliberately)
for why that is not being fixed.

## The middleware contract

A middleware is a `breeze.HandlerFunc`. It runs before the handler, calls
`ctx.Next()` to continue, and returns an `error` — the same signature as a handler,
so there is one type to learn and a middleware can terminate a request by simply
not calling `Next`:

```go
func requireAPIKey(ctx *breeze.Context) error {
    if ctx.Req.Header["x-api-key"] != wantKey {
        ctx.Status(401)
        return ctx.JSON(map[string]string{"error": "api key required"})
    }
    return ctx.Next()
}
```

`router.Use` prepends to every route's chain, including routes registered before
the `Use` call — the chain is rebuilt, so installation order in the file does not
have to match registration order. Per-route middleware goes as trailing arguments
to `Handle`, and runs after all global middleware.

The chain is composed once at registration time, not per request. A route with no
`:params` costs zero allocations to dispatch.

### Capture before `Next`

Anything read from `ctx.Req` must be read **before** `ctx.Next()`. Strings on the
request point into a pooled read buffer that the next request on that connection
reuses, so a middleware that logs `ctx.Req.Path` after `Next` returns may log a
different request's path. Copy with `strings.Clone` if a value must outlive the
handler.

### Response headers set before `Next` survive the handler

Setting a response header is the other half, and it goes the same way round: a
middleware calls `ctx.SetHeader` **before** `Next`, because after `Next` returns the
handler has already written the response.

That works. `ctx.JSON`, `ctx.WriteString` and `ctx.HTML` merge their content type into
whatever headers are already on the response rather than replacing them, and a
`Content-Type` the caller set explicitly wins over the body method's default — which is
what makes `application/problem+json` possible from `ctx.JSON`.

A *previous body method's* content type does not win, which is the distinction worth
knowing: `ctx.WriteString(...)` followed by `ctx.JSON(...)` sends
`application/json`, not `text/plain`. Only a type set through `SetHeader` is treated as
a choice.

It did not always work. Until recently the body methods assigned a shared header map
outright, so every header CORS and the security middleware computed was silently
discarded by the handler's `ctx.JSON` call. Nothing errored; a browser simply reported
a CORS failure. See the CHANGELOG entry *Response headers set by middleware were
discarded by the handler* — the regression tests live in
`middlewares/header_preservation_test.go`, because the bug was only observable through
a real chain.

## Installation order

Order is not a preference. Each of these is a consequence of what the middleware
does to the request or the response:

| # | Middleware | Why here |
|---|---|---|
| 1 | `RecoveryMiddleware` | Outermost, or it cannot catch a panic raised by anything installed after it. |
| 2 | `LoggingMiddleware` | Outside the rate limiter, so a rejected request still appears in the log. |
| 3 | `NewRateLimiter` | Before auth and before any handler work, so a flood costs a map lookup rather than a token verification. |
| 4 | `LocaleMiddleware` | Before anything that renders text. |
| 5 | `CORSMiddleware` | Must answer the `OPTIONS` preflight before auth rejects it — a preflight carries no `Authorization` header. |
| 6 | `SecurityMiddleware` | After CORS: it only adds response headers, and putting it first means CORS can overwrite them. |
| 7 | `JWTAuthMiddleware` | After CORS, before the handler. |
| 8 | `ETagMiddleware` | Inside auth, so a 304 is only ever served to a caller who was allowed to see the body. |
| 9 | `CompressionMiddleware` | Innermost. It rewrites the finished body, so everything that inspects or sets the body must already have run. |

`ScalarMiddleware` is a route, not a chain member — install it once, not with
`Use`.

## The middlewares

### `RecoveryMiddleware()` / `RecoveryMiddlewareWith(RecoveryOptions)`

Recovers a panic, logs it with the stack, and returns a 500. Also feeds the
`recovery` diagnostic probe with the count, the time and the value of the most
recent panic — the three facts nothing else in the process retains.

The 500 is sent with `Cache-Control: no-store`: a handler that had marked its
response `public, max-age=3600` and then panicked used to turn that into an hour of
cached errors.

| Field | Meaning |
|---|---|
| `Output` | where the `[Breeze][PANIC] …` report goes, in one write; default stdout, `io.Discard` to silence it |
| `Events` | an `*events.Bus` that receives `events.RequestPanicked` (value and stack); the dashboard files it on its panic tab |
| `Handler` | writes the response instead of the plain 500 (a JSON body, a page); if it panics or writes nothing the default is sent |

Panic facts are counted **ungated**, unlike every other counter here: a panic is
rare by definition, so the atomic increment is not on a hot path, and a probe that
answered "counting was off" to "did anything panic?" would be useless.

### `LoggingMiddleware()` / `LoggingMiddlewareWith(LoggingOptions)`

One line per request: method, path, status, duration. The logger captures the
request method and path before `Next` and records the result afterwards.

```
[Breeze][2026-10-28T09:30:00Z] GET /path -> 200 (1.5ms)
```

| Field | Meaning |
|---|---|
| `Output` | destination; default stdout. `io.Discard` turns line output off and formats nothing — use it when only `Events` is wanted |
| `Buffered`, `FlushInterval`, `BufferSize` | batch the writes on a background goroutine instead of one `write(2)` per request. A graceful `Stop` flushes it (it subscribes to `events.ApplicationStopping`); call `FlushLogs` on any other exit path. Lines still buffered when the process is killed are lost |
| `Format` | `LogText` (default) or `LogJSON`: one escaped JSON object per line (`time`, `method`, `path`, `status`, `duration_ns`, `bytes`, and `request_id` / `error` when there are any) |
| `Events`, `Router` | publish `events.RequestFinished` for every logged request; `Router` fills `Route` with the matched pattern. See below |
| `SkipPaths`, `Skip` | requests that are neither logged nor published: health checks, metrics scrapes |

**Output failures.** A write error, incomplete write or panic from `Output` does not
replace the handler's response or error. The same applies when recovery writes a panic
report: listeners and the response handler still receive the original panic. The logger
counts failed writes, not individual lines in a buffered batch. It does not retry a
partial write. Check `write_failures` in the logging diagnostic probe.

**Events and the dashboard.** With `Events: events.Default` (or your own bus) the logger
publishes one `RequestFinished` per request. It is built to cost almost nothing when no one
is watching — the event is only constructed when a listener, an observer or a bus
middleware would receive it (`events.HasAudienceBus`) — and when someone is, the strings in it
are copies, because the request's own are views into a buffer that is reused. The
dashboard's Events page shows each dispatch, and `Collector.AttachEvents` also files each
`RequestFinished` on the Logs page's `http` tab, so an application no longer has to wrap
the logger's `Output` to feed that tab (a wrapper receives text, and in buffered mode a whole
batch of lines in one write). A recovered panic reaches the `panic` tab the same way, with
`RecoveryOptions.Events`. If you set both the old `Output` wrapper and `Events`, the tab shows
each request twice: choose one.

Measured on this repository's benchmark (one core, `go test ./middlewares -bench Logger`),
buffered output costs about 120 ns and no allocations per request, against about 195 ns
and a reallocated buffer under sustained backpressure before; synchronous output is unchanged
at about 110 ns.

### `NewRateLimiter(RateLimiterOptions)`

Fixed-window counting, keyed by client IP with the port stripped so a reconnect
shares its counter.

| Field | Type | Default | Meaning |
|---|---|---|---|
| `Requests` | `int` | values ≤ 0 become 1 | requests allowed per window |
| `Per` | `time.Duration` | values ≤ 0 become 1s | the window |
| `Message` | `string` | `"Rate limit exceeded: max N requests per D"` | 429 body |

Set both `Requests` and `Per`. A value at or below zero is not an error: the constructor
replaces it with 1 request and 1 second respectively, so an unset limit is a very strict one.

The lock is held for the map lookup and the counter update only, never across
`ctx.Next()`. An earlier version held it across the handler, which serialised
every request and defeated the worker pool entirely. There is no background goroutine:
each shard sweeps its expired entries from the request path, at most once a minute.

Once it tracks 100,000 clients (1,562 per shard) it answers **every new client** with 429
until entries expire, which a client churning source addresses can trigger. For a limiter
with bounded memory that evicts instead, several dimensions (IP, tenant, principal, route
class) and `Retry-After`/`RateLimit-*` headers, see `CompositeRateLimit` in
[`ratelimit.md`](./ratelimit.md).

### `CORSMiddleware(CORSOptions)`

All fields are `string`, matching the header values they become — no join step,
and what you configure is what goes on the wire.

| Field | Example |
|---|---|
| `AllowOrigins` | `"*"` or `"https://example.com"` |
| `AllowMethods` | `"GET,POST,PUT,DELETE"` |
| `AllowHeaders` | `"Content-Type,Authorization"` |
| `ExposeHeaders` | `"X-Request-Id"` |
| `AllowCredentials` | `"true"` |
| `MaxAge` | `"86400"` (seconds) |
| `AllowOriginFunc` | `func(origin string) bool`, asked about origins `AllowOrigins` did not allow |

`AllowOrigins` is a single origin, `"*"`, or a comma-separated list. A list entry of the form
`https://*.example.com` allows any subdomain over that scheme, at any depth but never the bare
domain; a malformed pattern allows nothing, and the `cors` diagnostic probe names it. `"*"`
inside a list matches nothing — "echo whatever origin asks" is the classic CORS hole and has to
be written as an `AllowOriginFunc`.

With a list, the request's origin is echoed back when it matches and the response carries
`Vary: Origin`. The headers for every listed origin are rendered when the middleware is
constructed, so the common case costs no more than a single origin.

`Access-Control-Allow-Methods`, `-Allow-Headers` and `-Max-Age` are sent on the answer to
`OPTIONS` only. The browser reads them nowhere else, and on a small JSON API they were a third
of every response's header bytes.

`AllowOrigins: "*"` with `AllowCredentials: "true"` is rejected by browsers, not
by this middleware. Name the origin when you need credentials.

### `SecurityMiddleware(SecurityOptions)` / `DefaultSecurityMiddleware()`

`DefaultSecurityMiddleware()` sends eleven response headers: CSP, `X-Frame-Options`,
`X-Content-Type-Options`, `Referrer-Policy`, HSTS, `Permissions-Policy`, `X-XSS-Protection: 0`,
the three `Cross-Origin-*-Policy` headers, and `Cache-Control`. `SecurityOptions` can also send
`Expect-CT`, `X-DNS-Prefetch-Control`, `X-Permitted-Cross-Domain-Policies`,
`Origin-Agent-Cluster` and `X-Download-Options`; none is a default.

`SecurityMiddleware(opts)` sends exactly the headers `opts` names. To change some of the defaults,
merge onto them:

```go
router.Use(middleware.DefaultSecurityMiddlewareWith(
    middleware.WithContentSecurityPolicy("default-src 'self'; img-src *"),
    middleware.WithXFrameOptions("SAMEORIGIN"),
    middleware.SecurityOptions{CrossOriginEmbedderPolicy: middleware.SecurityOff}, // drop one
))
```

`DefaultSecurityOptions().Merge(...)` does the same for a value you want to keep. An empty field
in an override leaves the default; `SecurityOff` removes the header.

Three defaults changed because the old ones did not do what they said:

- `Permissions-Policy` was written in the old Feature-Policy syntax
  (`geolocation 'none'`), which a browser cannot parse as a Permissions-Policy — it ignored the
  whole header. It is now `geolocation=(), microphone=(), camera=()`. `FeaturePolicy` still
  works as an alias of `PermissionsPolicy`, but its value must be in the new syntax.
- `X-XSS-Protection` is `0`. The browser XSS auditors it controlled were removed because they
  could be abused to leak data or break pages.
- `Expect-CT` is no longer sent; browsers have ignored it since 2022.

The `security` diagnostic probe flags a configured value in the old syntax, a `1; mode=block`
and an `Expect-CT`, since a header scan that only checks presence passes all three.

### `CompressionMiddleware()` / `CompressionMiddlewareWith(CompressionOptions)`

Negotiates `Accept-Encoding` and compresses with brotli, gzip or deflate. The client's own
ranking decides (`gzip;q=1, br;q=0.5` gets gzip); among equals brotli beats gzip beats deflate,
since brotli wins on ratio for text and every browser that sends `br` supports it. `deflate` is
the zlib format RFC 9110 specifies; it used to be raw DEFLATE, which strict clients cannot decode.

A response is left alone when it is already encoded, partial (`206` or `Content-Range`),
body-less (`1xx`, `204`, `205`, `304`), marked `Cache-Control: no-transform`, or has a
`Content-Type` that is already compressed (images other than SVG, audio, video, archives, PDF,
fonts) — and when compressing would not make it smaller, which with the default `MinSize` of 0
used to make small bodies larger. `Vary: Accept-Encoding` is added to any existing `Vary`.

| Field | Meaning |
|---|---|
| `MinSize` | bodies shorter than this are never compressed (0: every body compression shrinks) |
| `Skip` | `func(*Context) bool`: veto compression for a response |
| `BrotliLevel`, `GzipLevel`, `DeflateLevel` | 0 is the default (6); brotli 1–11, gzip/deflate 1–9. On a 120 KB JSON body brotli 4 takes about half the time of brotli 6 for 9% more output, and gzip 1 about half the time of gzip 6 for a third more |

Encoders are pooled per algorithm. Allocating a fresh brotli encoder costs 4–8 KB,
and doing that per response put the allocation on the hot path for no benefit. Output buffers
over 1 MiB are not returned to the pool.

### `NewETagCache()` + `ETagMiddleware()`

MD5 of the response body as a strong ETag, and a 304 when `If-None-Match` matches.
The cache key includes the query string, so `?page=1` and `?page=2` get distinct
ETags.

MD5 rather than a faster hash because it is already in the standard library and
the body is already in memory; this is not a security boundary, it is a change
detector.

**The store is unbounded.** It is written on every response and read only on an
`If-None-Match` request, so it exists for observability rather than for serving
from cache. Do not install this on an endpoint with unbounded distinct URLs
without adding eviction.
### `JWTAuthMiddleware(JWTOptions)`

| Field | Type | Purpose |
|---|---|---|
| `AccessSecret` | `string` | HMAC key — **required** |
| `RefreshSecret` | `string` | key for refresh tokens |
| `SigningMethod` | `jwt.SigningMethod` | pinned; e.g. `jwt.SigningMethodHS256` |
| `TokenLookup` | `func(*Context) (string, string, error)` | defaults to `Authorization: Bearer` |
| `OnUnauthorized` | `func(*Context, error)` | defaults to a 401 with a `WWW-Authenticate` challenge |
| `UserContextKey` | `string` | where claims land in `ctx` |
| `RequiredRoles` | `[]string` | role gate |
| `RoleClaim` | `string` | claim the role gate reads (default `role`); a string or an array of strings |
| `ClaimsValidator` | `func(jwt.MapClaims) bool` | extra claim checks |
| `EnableRefreshToken` | `bool` | accept and rotate refresh tokens |
| `RefreshedAccessTTL` | `time.Duration` | lifetime of the access token minted from a refresh token (default 15 minutes) |
| `AccessKey` | `any` | public key for RS256/PS256/ES256/EdDSA tokens (set instead of `AccessSecret`) |
| `Keyfunc` | `jwt.Keyfunc` | per-token key lookup, e.g. a JWKS set by `kid` |
| `Issuer`, `Audience`, `Leeway` | | require `iss` / `aud`; tolerate clock skew |
| `Events` | `*events.Bus` | receives `events.AuthenticationFailed` for each rejection |
| `CacheSize` | `int` | verified-token cache |

Set exactly one of `AccessSecret`, `AccessKey` and `Keyfunc`. With an identity provider's
tokens (`AccessKey`/`Keyfunc`) set `Audience`: without it a token issued to another application
is accepted — the `jwt` probe says so. Every token must carry an `exp`; the algorithm is pinned.

`OnUnauthorized` receives one of `ErrNoToken`, `ErrMalformedAuthorization`, `ErrInvalidToken`,
`ErrInsufficientRole`, `ErrClaimsRejected` (use `errors.Is`). `CookieTokenLookup`,
`QueryTokenLookup` and `ChainTokenLookup` build a `TokenLookup`; a token in a query string ends up
in logs and `Referer` headers, so use that one only where a header cannot be set.

A refresh keeps every claim of the refresh token except its own `exp`, `iat`, `nbf`, `jti` and
`type`, so a tenant or scopes survive it; the handler sees the claims of the new access token.

It **refuses to construct without `AccessSecret`** (or `AccessKey`/`Keyfunc`). An empty HMAC key verifies any
token an attacker signs with an empty key, so a missing secret is not a degraded
configuration — it is an open door, and failing at startup is the only safe
response.

`SigningMethod` is pinned rather than read from the token's own header, which is
what closes the `alg: none` and RS256→HS256 confusion attacks.

`GenerateJWT` and `GenerateRefreshToken` are exported for the login handler.

For tokens an identity provider signs (EdDSA/ES256/RS256 from a JWKS endpoint with rotation, kid
selection and a typed principal), API keys and HMAC-signed requests, see
[`authentication.md`](./authentication.md).

### `LocaleMiddleware(*breeze.I18n)`

Resolves the request locale from `?lang=`, then the `breeze_locale` cookie, then
`Accept-Language`, and puts it on the context for the template engine. `LocaleMiddlewareWith`
takes `LocaleOptions`: `QueryParam`, `CookieName`, `CookieMaxAge`, `CookieSecure`,
`DisableCookie` and `DisableVary`.

It sets `Content-Language` unless the handler already did, and `Vary: Accept-Language, Cookie`
(not for a locale chosen by `?lang=`, which is part of the URL; not when only one locale is
loaded).

For `Accept-Language`, the highest positive weight with a match wins. Ties keep header
order. A malformed or out-of-range `q` value skips that range. Each tag is matched
case-insensitively, trying the full tag before its primary language. For example,
`PT-br, en;q=0.7` selects `pt-BR` when both `pt-BR.json` and `pt.json` are loaded.
The filename spelling goes to `ctx.Locale()`, `Content-Language` and dictionary lookup.
Removing the regional file and successfully reloading switches the same header to `pt`.

The middleware remembers answers in a bounded cache per header value. A successful
reload invalidates the cache (`I18n.Generation`); a failed reload keeps the previous
translations and matches. Explicit query and cookie choices still use loaded names.

### `ScalarMiddleware(router, ScalarOptions)`

Not a chain middleware — it registers the OpenAPI JSON and the Scalar UI as routes.
See [`scalar.md`](./scalar.md).

## Diagnostics

Nine of these register a `diag` probe, so `GET /dashboard/api/diagnostics` reports
whether each is installed and what it has done. See [`diag.md`](./diag.md).

The distinction the probes are careful about: "not installed" and "installed and
quiet" are both a zero count, and they want opposite next actions. Each
constructor sets an installed flag so its probe can tell them apart.

Counted middlewares (compression, ETag, rate limit) count only once
`diag.EnableCounters()` has been called. A counter shared across cores moves a
cache line on every request, and that coherence traffic — not the increment
itself — is the cost.

## See also

- [`../README.md`](../README.md) — the tour's production-middleware list
- [`../middlewares/oauth2/README.md`](../middlewares/oauth2/README.md) — OAuth2 login, a separate package
- [`scalar.md`](./scalar.md) — `ScalarMiddleware` and route docs
- [`diag.md`](./diag.md) — the probe registry these report into


