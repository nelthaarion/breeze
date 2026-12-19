# Composite rate limiting and per-route limits

`middleware.CompositeRateLimit` is an opt-in limiter for multi-tenant APIs. The existing
`NewRateLimiter` (fixed window, one key) is unchanged.

```go
router.Use(middleware.JWTVerifyMiddleware(jwtOpts)) // or APIKeyMiddleware: establishes the principal
router.Use(middleware.CompositeRateLimit(middleware.CompositeRateLimitOptions{
    Keys: []middleware.KeySpec{
        middleware.KeyClientIP().WithLimit(middleware.PerSecond(20, 40)),
        middleware.KeyTenant().WithLimit(middleware.LimitEvery(6000, time.Minute)).
            WithPerKeyLimit(func(tenant string, _ netip.Addr) (middleware.Limit, bool) {
                if premium[tenant] { return middleware.PerSecond(500, 1000), true }
                return middleware.Limit{}, false
            }),
        middleware.KeyPrincipal().WithLimit(middleware.PerSecond(10, 20)),
    },
    MaxKeys: 1 << 17,
}))
router.Handle(breeze.POST, "/login", login,
    middleware.CompositeRateLimit(middleware.CompositeRateLimitOptions{
        Keys: []middleware.KeySpec{middleware.KeyRouteClass("login").WithLimit(middleware.PerSecond(50, 100))}}),
    middleware.RouteLimits(middleware.RouteLimitOptions{MaxBodyBytes: 4 << 10}))
```

## Semantics

* **All dimensions must admit.** A dimension that refuses refunds the tokens the earlier ones took, so a request
  rejected for its tenant does not eat its IP's budget.
* **Token bucket (GCRA).** `Limit{Rate, Burst}`: `Burst` requests at once, then `Rate` per second. `LimitEvery(n, d)` =
  `n` per `d` with burst `n`. A dimension whose key is absent (no principal, no tenant) does not apply.
* **Keys.** `KeyClientIP()` — the trusted client IP from `ctx.ClientIP()` (the socket peer, or what a proxy listed in
  `ConnectionProtectionConfig.TrustedProxies` reported; a forged `X-Forwarded-For` from anyone else is ignored), IPv6
  aggregated to /64 (`WithIPv6Prefix`). `KeyPrincipal()`, `KeyTenant()` — from the principal an authenticator
  stored. `KeyRouteClass(name)` — one budget shared by everyone through that middleware instance. `KeyHeader(dim,
  header)` — only for a header a trusted proxy sets. `KeyFrom(dim, fn)` — custom.
* **Per-key limits:** `WithPerKeyLimit` overrides the dimension's limit for chosen keys.
* **Response:** 429 with `Retry-After` and `RateLimit-Limit`/`-Remaining`/`-Reset` (draft-ietf-httpapi-ratelimit-headers)
  of the refusing dimension. `Headers: HeadersAlways` also sends the RateLimit fields on admitted requests (a few
  allocations each); `HeadersNone` sends none. `OnLimited` replaces the response.
* `NewCompositeRateLimiter(...).Allow(ctx)` decides without writing a response (for WebSocket messages, jobs).

## Memory and concurrency

* The key table is allocated once: `MaxKeys` (default 65536, rounded up) × 16 bytes, in 128 shards of 8-slot
  groups. A new key takes a free slot or evicts the most idle entry of its group. An entry whose bucket has refilled
  carries no information, so evictions lose nothing until a whole group is busy; under extreme key churn an evicted
  key may receive a fresh burst. **The table never grows.** With 1,000,000 distinct keys and 8192 slots,
  `TestCompositeLimiterMemoryBoundedUnderChurn` checks that the increase in post-GC heap is at most 1 MiB,
  not that the entire heap fits in 1 MiB. Only a 64-bit keyed hash of each key is stored.
* One shard lock at a time; no lock spans shards. The monotonic clock is read once per request.
* The admitted-request diagnostic counter is gated rather than updated unconditionally.

## Measured (Windows/amd64, fixed CPU affinity, 10 samples per case)

| | `NewRateLimiter` | `CompositeRateLimit` |
|---|---|---|
| one client | 228 ns | 189 ns (p=0.052, not significant) |
| parallel, a client per goroutine | 36.4 ns | 37.0 ns (no significant difference) |
| every request a new client | 355 ns, 4 B/op | 282 ns, 0 B/op (−20.6 %) |

The policies differ under churn. A full shard of `NewRateLimiter` refuses a previously unseen key;
other shards may still admit keys. The composite limiter evicts within a group instead. The churn
comparison therefore measures different admission policies, not an equivalent-work speedup.

## `RouteLimits(RouteLimitOptions)`

* `MaxBodyBytes`: 413 for a larger body on this route. The server-wide `SetMaxRequestBody` (8 MiB default) still
  bounds buffering, and is enforced by the parser before the body arrives; the per-route limit runs once the route is
  known, on the buffered body.
* `Timeout`: cooperative. `middleware.RequestContext(ctx)` returns a `context.Context` with the deadline; pass it to
  database and HTTP calls. If the chain returns an error caused by the deadline, the response is 504. Go cannot stop a
  handler that ignores the context, and answering while it still runs would race with it, so it is not cut off. Use
  on `HandleBlocking` routes.

## Diagnostics

Probe `ratelimit_composite`: capacity, tracked keys, evictions, rejections per dimension, route-limit rejections, and a
note when the table is over 90 % full and evicting.
