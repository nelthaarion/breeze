# Native TLS: HTTPS, WSS and TLS for the TCP host

Breeze can terminate TLS itself, on its own event loops, for the HTTP server (HTTPS, and WSS for
WebSocket routes) and for the raw TCP host. It is opt-in: a server without `SetTLS` (or without
`TCPConfig.TLS`) keeps the plaintext handler. Review the release gates below. The design is
in [`adr/0001-native-tls.md`](./adr/0001-native-tls.md).

## Turning it on

```go
app := breeze.New(router, breeze.NewEventLoopWorkerPool(runtime.NumCPU()))
if err := app.SetTLS(breeze.TLSConfig{CertFile: "fullchain.pem", KeyFile: "privkey.pem"}); err != nil {
    log.Fatal(err) // a missing, unparsable or expired certificate fails here, not at the first handshake
}
log.Fatal(app.Run(443, true))
```

A runnable version, with HTTPS, WSS, mutual TLS and certificate hot reload, is
[`cmd/tls-example`](../cmd/tls-example).

The TCP host takes the same configuration: `breeze.NewTCPServer(breeze.TCPConfig{..., TLS: &breeze.TLSConfig{...}}, framer, protocol)`.
Application frames are plaintext inside the protocol. TCP `OnOpen` precedes the handshake: do not treat it as a verified identity.

In a handler, `c.TLS()` returns the connection's `*tls.ConnectionState` (nil on plaintext): version,
cipher suite, group and ALPN. In mutual TLS mode check that the peer was verified and a certificate
is present before indexing `PeerCertificates`, especially in optional mode. Do not modify shared state.

Mutual TLS:

```go
if err := app.SetTLS(breeze.TLSConfig{
    CertFile: "server.pem", KeyFile: "server.key",
    ClientAuth:   breeze.TLSClientAuthRequired, // or TLSClientAuthOptional
    ClientCAFile: "clients-ca.pem",              // reloaded when it changes, like the certificate
}); err != nil { log.Fatal(err) }
```

Operations: `app.ReloadTLSCertificates()` re-reads the files now (for a SIGHUP handler); files are also
polled every `ReloadInterval` (default 1 minute). A pair that fails to load or validate is refused and the
one in service stays. `app.TLSStats()` returns counters; the diagnostic probe `tls` (`tcp_tls` for the TCP
host) reports them and turns *degraded* when the certificate expires within 14 days or the last reload
failed.

## Defaults

These are defaults, not constraints on custom configuration. Review overrides before enabling TLS.

| | default | |
|---|---|---|
| Versions | TLS 1.2 – 1.3 | below 1.2 is refused at configuration time |
| TLS 1.2 suites | ECDHE + AES-128/256-GCM or ChaCha20-Poly1305 | Go's own default still enables ECDHE CBC-SHA; Breeze does not. `CipherSuites` overrides |
| TLS 1.3 suites | AES-128-GCM, AES-256-GCM, ChaCha20-Poly1305 | not configurable in `crypto/tls` |
| Groups | Go's defaults: X25519MLKEM768 (post-quantum hybrid), X25519, P-256, P-384, P-521 | `CurvePreferences` overrides |
| ALPN | `http/1.1` (HTTP server); none (TCP host) | a client offering only `h2` is refused, not misunderstood |
| Session tickets | on; key rotated every hour, 11 previous keys kept (tickets resume for up to 12 h) | `SessionTicketKeys` for a fleet-shared key set; `SessionTicketsDisabled` |
| ClientHello timeout / handshake timeout | 10 s / 10 s | no TLS handshake goroutine before ClientHello |
| Handshakes in progress | 4096 | beyond: refused with a `handshake_failure` alert |
| Handshake CPU | GOMAXPROCS concurrent handshakes doing cryptography | a handshake waiting for the peer holds no slot |
| Handshake rate per client IP (IPv6 per /64) | 50/s, burst 100 | `HandshakeRate` adds a server-wide limit; `Rate: -1` disables |
| Selected buffer limits | ClientHello 32 KiB; handshake input 64 KiB; unread plaintext 4 MiB; pending writes 16 MiB | not a total memory cap |
| Record size | full-size records | `DynamicRecordSizing` restores Go's small-records-first behaviour |

## How it works, briefly

Each connection goes through three phases. **Hello** (event loop, no goroutine): bytes are buffered until
one complete ClientHello has arrived — framing only, incrementally — or the timeout or size limit ends
the connection; plain HTTP on the TLS port gets `400` and is closed. **Handshake**: admission (rate per IP,
server-wide rate, concurrency cap), then `crypto/tls` runs on one goroutine per handshake over an
in-memory transport the event loop feeds; the cryptographic work holds one of `HandshakeCPU` slots, the
waits for the peer do not; the goroutine never touches the socket. **Data** (event loop): received
records are decrypted into a pooled buffer, the inner handler (Breeze's HTTP server, the WebSocket
engine, the TCP host) reads plaintext and writes plaintext as before, and what it wrote is encrypted
and written once when its callback returns. `AsyncWrite`, `Wake` and `Close` from any goroutine are
queued for the loop. The event loop is the only writer of the socket in every phase, which keeps
records in sequence order.

## Security properties and their evidence

* **Protocol defaults.** TLS ≥ 1.2, ECDHE AEAD suites for 1.2 by default, Go groups including
  the X25519MLKEM768 hybrid (`tls_config.go:137`, `:218-224`, `:287-290`). Tests: every TLS 1.3 suite with
  X25519, X25519MLKEM768 and P-256; the six TLS 1.2 ECDHE suites with ECDSA and RSA certificates; TLS 1.1,
  static-RSA key exchange and CBC suites refused (`TestTLSCipherSuiteAndGroupMatrix`,
  `TestTLSOpenSSLClient` with `openssl s_client`).
* **No 0-RTT, no renegotiation.** `crypto/tls` refuses `early_data` outside QUIC
  (`crypto/tls/handshake_server_tls13.go:165-172`) and answers renegotiation with `no_renegotiation`
  (`conn.go:1274-1275`).
* **Handshake admission.** No TLS handshake goroutine until the peer sends a complete ClientHello
  within `ClientHelloTimeout` (`tls_handler.go:83-96`, `:170-218`); the framer is incremental, so a
  fragmented ClientHello is scanned incrementally (`tls_hello.go:43`). Per-IP and optional server-wide
  GCRA rate limits from the bounded table of `internal/ratelimit` and a cap on handshakes in progress
  (`tls_handler.go:221-251`), a semaphore on cryptographic work released while waiting for the peer
  (`tls_handler.go:54-77`, `tls_session.go:146-168`), and a handshake deadline that ends the goroutine
  (`TestTLSHandshakeTimeoutReleasesEverything`, `TestTLSMaxConcurrentHandshakes`,
  `TestTLSHandshakeRateLimitPerIP`, `TestTLSClientHelloTimeout`).
* **Per-connection buffers** (`tls_handler.go:147,173`, `tls_session.go:418,480,572-596,660-675`).
  Limits cover selected inputs and queued output, not all allocations, the synchronous data-phase
  write path, socket buffers or the Go runtime. Set deployment-specific connection limits as well.
* **Record integrity.** A corrupted record is tested by `TestTLSCorruptRecordClosesConnection`.
  `FuzzTLSRecordFeed` checks the delivered plaintext prefix for the sampled input fragments and mutations.
  Neither result is an exhaustive proof.
* **Orderly closure.** `close_notify` is attempted when the connection closes cleanly
  (`TestTLSCloseNotifyBothWays`). gnetplus calls `OnClose` before closing the socket
  (`eventloop_unix.go:534,539-573`; `eventloop_windows.go:372-373`). This does not guarantee that the
  peer receives the alert on all failure paths.
* **Certificates.** Loaded certificates must parse, match their key and be within their validity period
  (`tls_config.go:360-381`); a reload that fails keeps the certificate in service (`:430`,
  `TestTLSCertificateHotReload`).
* **Mutual TLS.** `RequireAndVerifyClientCert` / `VerifyClientCertIfGiven` against `ClientCAs` or a
  reloadable `ClientCAFile`. Rotating a CA out of the file also ends resumption of sessions authenticated
  under it: `crypto/tls` re-verifies a resumed session's chain against the pool of the configuration in
  use (`handshake_server_tls13.go:373-381`), and Breeze serves the reloaded pool through
  `GetConfigForClient` (`tls_config.go:337`; `TestTLSClientCARotationEndsResumption`).
* **Session tickets.** Keys rotate hourly; 11 old keys decrypt (`tls_config.go:501-540`;
  `TestTLSSessionResumptionAndTicketRotation`). TLS 1.3 resumption still runs an (EC)DHE exchange, so a
  leaked ticket key does not expose TLS 1.3 traffic; a TLS 1.2 ticket carries its session's master secret,
  so a leaked key exposes TLS 1.2 sessions whose tickets it sealed. Set `SessionTicketsDisabled` or
  `MinVersion: tls.VersionTLS13` where that matters.
* **PROXY protocol.** When connection protection expects a PROXY header, the TLS layer passes it through
  unchanged to Breeze, which validates it as for plaintext; the socket peer has already been checked
  against the trusted proxies in `OnOpen` (`shutdown.go:211`) before the header's address is used for the
  handshake rate limit.
* **Fuzz campaigns** (`tls_fuzz_test.go`, separate development runs): `FuzzTLSClientHelloFraming`
  477,975 executions; `FuzzTLSServerInput` 122,172; `FuzzTLSRecordFeed` 21,443 and 143,783.
  The saved runs ended in PASS. This does not cover all possible inputs.

## Security-review checklist

| # | Item | Status | Evidence |
|---|---|---|---|
| 1 | TLS < 1.2 impossible to configure | done | `tls_config.go:223`, matrix test |
| 2 | No CBC, RC4, 3DES or static-RSA suite by default | done | `tls_config.go:137`, `TestTLSOpenSSLClient` |
| 3 | ALPN for HTTP | default tested | h2-only client refused; review custom `NextProtos` |
| 4 | 0-RTT and renegotiation off | done (crypto/tls) | source references above |
| 5 | Pre-handshake resources bounded in time and bytes | done | hello timeout/size, tests |
| 6 | Handshake work and concurrency | implemented | semaphore, per-IP and optional global rate; not the request worker pool |
| 7 | Per-connection memory | partial | selected buffer limits, not a hard total cap |
| 8 | Event loop blocking | partial | handshake off loop; gnet on Windows still writes synchronously |
| 9 | Records written in sequence order under concurrency | done | single socket writer; `TestTLSAsyncWriteOrdering`, `TestTLSAsyncWriteFromGoroutines`, `TestTLSPipeliningAndBlockingOrder` |
| 10 | close_notify on orderly close | tested, best effort | `TestTLSCloseNotifyBothWays` |
| 11 | Certificate validation at load and reload; failure keeps service | done | `TestTLSCertificateHotReload` |
| 12 | mTLS required/optional, foreign CA refused, CA rotation ends resumption | done | `TestTLSMutualAuthRequiredAndOptional`, `TestTLSClientCARotationEndsResumption` |
| 13 | Ticket keys rotated; fleet keys supported | done | rotation test |
| 14 | Plain HTTP on the TLS port answered without reflecting input | done | `TestTLSPlainHTTPOnTLSPort` |
| 15 | Fuzzed record-feeding layer | done | three fuzzers, executions above |
| 16 | Race detector | **not verified** | run with a supported toolchain before release |
| 17 | Linux (epoll backend) at runtime | **not verified** | builds are not runtime tests |
| 18 | Client-certificate revocation (CRL/OCSP) | not provided | use `TLSConfig.Config.VerifyConnection` |
| 19 | OCSP stapling | not automatic | set `Certificate.OCSPStaple` via `Certificates` or `GetCertificate` |
| 20 | HTTP/2 | not provided | ALPN offers only `http/1.1` |

## Measured

Windows/amd64, Go 1.27.4. The same machine was used across each comparison. The record-path
before/after comparison and the real-socket benchmark alternate variants (10 samples per case).
These measurements do not establish equivalence or predict production performance.

### The data path, per request (server work only, in-process)

`BenchmarkTLSRecordPath` (`tls_bench_test.go`): the event loop's work for one request on an established
connection; the client's records are produced with the timer stopped.

| | plaintext | TLS 1.3 AES-128-GCM | TLS 1.2 AES-128-GCM | TLS 1.2 ChaCha20 |
|---|---|---|---|---|
| echo 64 B | 23 ns | 1.42 µs | 1.48 µs | 2.31 µs |
| echo 1 KiB | 60 ns | 2.83 µs | 2.65 µs | 6.05 µs |
| echo 16 KiB | 806 ns | 29.4 µs | 27.5 µs | 72.3 µs |
| Breeze `GET /hello` | 806 ns | 3.13 µs | | |

Go reported 0 allocs/op for the measured TLS data paths. This is an integer average, not proof that
no allocation is ever made. A separate interleaved A/B run used direct error classification and a
queue check folded into an existing lock in B. These two changes were tested together. With 10 samples
per side the TLS `GET /hello` median went from 3.41 to 2.29 µs; the 16 KiB case did not show a
significant difference. Do not mix the absolute times of this A/B run with the separate table above.

### Handshakes (in-process, client and server together)

`BenchmarkTLSHandshake`: one handshake plus a one-byte echo, through Breeze's layer and through
`crypto/tls` on a blocking connection with identical plumbing. Breeze's layer costs +3.6 % time
(geomean; significant only for RSA full +2.6 %, RSA resumed +7.3 %, TLS 1.2 resumed +3.9 %), −9 % bytes
and +4 % allocations (about 30 per handshake).

| TLS 1.3 unless noted | full | resumed |
|---|---|---|
| ECDSA P-256 | 2.61 ms | 2.20 ms |
| RSA-2048 | 6.40 ms | 2.22 ms |
| Ed25519 | 2.41 ms | 2.14 ms |
| ECDSA P-256, TLS 1.2 | 1.74 ms | 0.59 ms |

(TLS 1.3 resumption still performs the X25519MLKEM768 exchange; TLS 1.2 resumption does not.)

### Real sockets: native TLS against edge termination and plaintext

`perf/tlsbench` (see its README): separate processes, server side pinned to 4 efficiency cores, the load
generator to the other 4. *edge* is a Go `crypto/tls` relay in front of plaintext Breeze, on the same 4
cores — not nginx or HAProxy. CPU is CPU time charged to the server processes (user + kernel, from
`GetProcessTimes`) per request, not wall time in system calls. Medians of 10 interleaved runs.

| Scenario | | plaintext | native TLS | edge (Go relay) |
|---|---|---|---|---|
| keep-alive, 64 connections, `GET /hello` | requests/s | 54.4 k | 54.5 k (no difference, p=0.85) | 23.8 k (−56 % vs native, p=0.000) |
| | p50 / p99 latency | 868 µs / 5.70 ms | 893 µs / 5.70 ms (no difference) | 2.46 ms / 7.27 ms |
| | server CPU per request (user + kernel) | 51.4 µs (11.8 + 39.8) | 52.9 µs (14.3 + 38.0); total no difference (p=0.45), user +21 % (p=0.002) | 153.3 µs (30.8 + 120.3) |
| keep-alive, 1 connection | requests/s | 7.26 k | 6.53 k (no difference, p=0.075) | 3.82 k (−42 % vs native) |
| | p50 / p99 latency | 119 µs / 360 µs | 130 µs (+9 %, p=0.044) / 422 µs | 233 µs / 688 µs |
| | server CPU per request | 97.0 µs | 109.4 µs (+13 %, p=0.019) | 233.9 µs |
| keep-alive, 16 connections, 64 KiB body | requests/s | 33.4 k | 20.7 k (−38 %, p=0.000) | 7.27 k (−65 % vs native) |
| | p50 / p99 latency | 364 µs / 2.29 ms | 598 µs / 3.44 ms | 2.02 ms / 5.77 ms |
| | server CPU per request | 108.2 µs (20.8 + 87.2) | 172.3 µs (69.7 + 105.5) | 477.1 µs (108.6 + 366.1) |
| new connection per request, ECDSA P-256 | connections/s | 4.97 k (TCP only) | 1.50 k | 1.12 k (−26 %, p=0.019) |
| | server CPU per connection | 0.35 ms | 1.36 ms | 2.54 ms (+87 %) |
| | errors in 10 runs | 0 | 0 | 21 (`EOF`) |
| new connection per request, RSA-2048 | connections/s | | 698 | 532 (−24 %, p=0.003) |
| | server CPU per connection | | 4.53 ms | 6.01 ms (+33 %) |
| new connection per request, Ed25519 | connections/s | | 1.20 k | 1.12 k (no difference, p=0.052) |
| | server CPU per connection | | 1.44 ms | 2.49 ms (+73 %) |
| new connection per request, TLS 1.3 resumption | connections/s | | 1.58 k | 0.98 k (−38 %, p=0.002) |
| | server CPU per connection | | 1.29 ms | 2.62 ms (+104 %) |
| | errors in 10 runs | | 0 | 169 (`EOF`) |

These are results for the Go relay and a local load generator only. Client load, loop scheduling and
backend-specific I/O can affect these numbers. Error counters include warm-up. Process kernel time is
not elapsed time in system calls. Nothing here measures a production edge proxy on Linux.

### Memory per connection

`tlsbench mem`, 2 000 connections per state; change per connection against the same server with none
open. Go heap and stacks are the server's own `runtime.MemStats` after a forced GC; private bytes from
the OS.

| State | | plaintext | native TLS | edge (relay + backend) |
|---|---|---|---|---|
| established, idle (one request served) | Go heap | 67.6 KB | 80.7 KB | (backend) 67.6 KB |
| | private bytes | 77.4 KB | 91.6 KB | 199.0 KB |
| | goroutines | 1 | 1 | 1 in the backend + the relay's |
| connected, no byte sent | Go heap | 66.6 KB | 67.1 KB, no goroutine | not measurable¹ |
| stalled after its ClientHello | Go heap + stacks | | 88.9 KB + 8.2 KB, 1 goroutine | not measurable¹ |

These are observed differences in memory per connection, not upper bounds. The concurrency limit
caps the number of simultaneous handshakes, not total memory. Client state, certificate chains,
queued application output, gnet buffers and runtime overhead can change the result.

¹ The relay process cannot be made to return memory to the OS between states, so only its first state is
meaningful.

## Go / no-go

**GO for opt-in evaluation only. NO-GO for a general production rollout.**

Go HTTP, OpenSSL, WSS and raw TCP tests exercise the implemented paths. On Windows the native server
outperformed the tested Go relay in the 64-connection keep-alive case. The comparison is not with nginx,
HAProxy, Envoy or a cloud load balancer and must not be generalized to them.

Before deployment, run the race detector with a supported toolchain, repeat the TLS tests on Linux/epoll,
compare against the deployed terminator, exercise slow peers and measure total memory under load. Review
mTLS policy, ticket key handling, authentication timing, buffer limits and any custom TLS overrides.

## Limitations

* Not verified on Linux at runtime (epoll backend), and not under the race detector — see the checklist.
* Headless Microsoft Edge was exercised over HTTPS and WSS for TLS 1.2 and 1.3 with an explicit
  certificate exception for the local test. This checks interoperability, not public PKI trust.
  Firefox and Safari were not run.
* No HTTP/2, no OCSP stapling automation, no CRL/OCSP checking of client certificates.
* One `CertFile`/`KeyFile` pair; several certificates (SNI) through `Certificates` or `GetCertificate`.
