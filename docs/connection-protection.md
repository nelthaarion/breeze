# Connection protection

Connection protection is opt-in. Configure it before `Run`; existing HTTP, WebSocket and JSON-RPC defaults remain unchanged when it is not called.

## HTTP and WebSocket

```go
err := app.SetConnectionProtection(breeze.ConnectionProtectionConfig{
	TrustedProxies: []string{"10.0.0.0/8", "127.0.0.1/32"},
	MaxConnections: 100000,
	MaxConnectionsPerIP: 100,
	AcceptRate: 10000,
	AcceptBurst: 1000,
	HandshakeTimeout: 5 * time.Second,
})
```

`Context.ClientIP()` returns the socket peer unless the immediate peer is trusted. With trusted proxy configuration, it walks `Forwarded` (preferred) or `X-Forwarded-For` from right to left and stops at the first untrusted hop. A malformed selected header fails closed to the immediate peer. WebSocket per-route limits use this resolved identity, and the default rate-limiter key follows the same rule. IPv4-mapped IPv6 addresses are unmapped before bucketing.

`ProxyProtocol` is a separate wire-protocol setting:

```go
err := app.SetConnectionProtection(breeze.ConnectionProtectionConfig{
	ProxyProtocol: breeze.ProxyProtocolConfig{
		Enabled: true,
		TrustedSources: []string{"10.0.0.0/8"},
	},
})
```

When enabled, strict PROXY v1/v2 parsing occurs before HTTP framing. Every connection must send a valid header, and its immediate socket peer must be in `TrustedSources`. Missing, malformed or untrusted headers close the connection before a route runs. `UNKNOWN`, `LOCAL` and UNSPEC preserve the socket peer. The parser is shared by Breeze and JSON-RPC through `internal/proxyproto`, including its fuzz tests.

Connection capacity is reserved at accept from the socket peer. After PROXY metadata is validated, its source replaces the admitted bucket if that bucket has capacity. If the resolved per-IP cap would be exceeded, the connection is closed and the original bucket is retained for close-time release. This prevents a proxy header from making an already saturated bucket larger.

## Raw TCP

`TCPServer` uses `TCPConfig.Protection`, the same configuration type. It applies connection caps, accept-rate limiting, strict PROXY parsing and first-frame handshake timeouts. `TCPConn.PeerAddr()` remains the actual socket peer; `ClientAddr()` is the validated PROXY source when one was accepted.

## JSON-RPC

```go
err := rpcServer.SetProxyProtocol(true, []string{"10.0.0.0/8"})
```

JSON-RPC currently supports only strict PROXY parsing. It does not share HTTP's global/per-IP connection caps, forwarding-header resolver or pre-auth timeout in this slice. Those remain separate listener-specific features rather than silently changing JSON-RPC framing or its historical defaults.

## Diagnostics

The `server`, `tcp` and `udp` diagnostics expose configured limits, configured event loops, live connection counts, exact transport counters and rejection counts when protection is installed. The HTTP probe does not claim a new HTTP wire-byte total: no unconditional hot-path atomic was added merely to create that number. The new UDP and TCP hosts provide their own exact byte counters.
