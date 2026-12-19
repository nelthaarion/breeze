# ADR 0001 — Native TLS on the gnet event loop

Status: implemented for opt-in evaluation (`Breeze.SetTLS`, `TCPConfig.TLS`).

## Context

Breeze serves HTTP, WebSocket and framed TCP using gnetplus event loops. Callbacks should
avoid blocking. Native TLS is added on the server side; the existing client paths are separate
(`websocket_client.go:572`, `client/client.go:530`). The standard `crypto/tls` API expects
a blocking `net.Conn`.

Verified in the Go 1.27.4 `crypto/tls` source that the build uses:

1. `Conn.readRecordOrCCS` (conn.go:625-637, 677-682): when the underlying `Read` returns a `net.Error`
   whose `Temporary()` is true, the error is returned **without** being recorded in `c.in.err`, and the
   bytes already read stay in `c.rawInput` (`readFromUntil`, conn.go:805-838, writes `buf[:n]` before
   looking at the error). A later `Read` resumes. → after the handshake, records can be decrypted from the
   event loop with a non-blocking transport.
2. `handshakeContext` (conn.go:1548-1565) stores any handshake error permanently in `c.handshakeErr`, and
   the handshake is straight-line code with its state on the stack. → the handshake **cannot** be suspended
   at a "would block" and resumed. It needs a goroutine whose reads really block.
3. `HandshakeContext` with a context that can be cancelled starts an `AfterFunc` per handshake
   (conn.go:1535-1546); `Handshake()` (background context) does not. → bound the handshake with our own
   deadline in the transport instead.
4. `Conn.Write`/`CloseWrite` (conn.go:1201-1255, 1462-1483) hold `c.out` while calling the transport's
   `Write`, i.e. records reach the transport in sequence order; `closeNotify` calls `SetWriteDeadline` on
   the transport.

## Decision

A TLS layer is an `EventHandler` that wraps the server's own handler and presents it, per connection, a
`gnetplus.Conn` whose bytes are plaintext. HTTP, WebSocket (WSS) and the raw TCP host get TLS without a line
of their code changing.

Per connection, a `tlsSession`:

* **Hello phase (event loop, no goroutine).** Bytes are buffered until one complete ClientHello handshake
  message has arrived — framing only, `tls_hello.go`, incremental so that a ClientHello trickled in tiny
  records costs O(bytes) rather than O(bytes²) — bounded by `MaxClientHelloBytes` and
  `ClientHelloTimeout` (swept from `OnTick`). This avoids a TLS handshake goroutine for silent peers.
  Recognised plain HTTP receives a 400. Admission uses per-IP and optional global handshake limits
  (the bounded GCRA table of `internal/ratelimit`) and a cap on handshakes in progress; refusals get a TLS
  `handshake_failure` alert.
* **Handshake phase (one goroutine per in-progress handshake).** `tls.Server(...).Handshake()` runs off the
  loop on an in-memory transport whose `Read` blocks until `OnTraffic` feeds it (or the handshake deadline
  passes, or the connection closes). CPU-heavy work is bounded by a semaphore (`HandshakeCPU`, default
  GOMAXPROCS) that is **released while the goroutine waits for the network**, so a client that stalls after
  its ClientHello holds memory, not a CPU slot. The goroutine never touches the socket: `crypto/tls`
  writes each flight into the transport's ordered ciphertext buffer and the transport `Wake`s the loop,
  which writes it; on completion the goroutine `Wake`s the connection once more. The event loop is thus
  the only writer of the socket in every phase, which is what keeps records in sequence order.
* **Data phase (event loop).** `OnTraffic` lends gnet's read buffer to the transport and calls
  `tls.Conn.Read` until the transport reports "would block" (a temporary `net.Error`, fact 1). Plaintext is
  decrypted into a pooled buffer and presented through `Next/Peek/Discard`; the inner handler's `Write`s are
  encrypted into one ordered ciphertext buffer that is flushed with a single `Conn.Write` when its callback
  returns. `AsyncWrite` from any goroutine queues the plaintext and `Wake`s the loop, which encrypts and
  writes it. This keeps data-phase socket writes ordered on the event loop.
* **close_notify** is attempted on orderly closure. Delivery is not guaranteed after a transport error.
* **TCP lifecycle:** the inner `OnOpen` runs *before* authentication. Do not authorize a peer there;
  wait for verified connection state in the data phase.

Configuration is `tls.Config`-compatible and secure by default: TLS 1.2–1.3; for TLS 1.2 only ECDHE with
AES-GCM or ChaCha20-Poly1305 — an explicit list, because Go's own default still enables the ECDHE CBC-SHA
suites (`crypto/tls/cipher_suites.go:290-292`, not in `disabledCipherSuites`); Go's default groups
(including the X25519MLKEM768 hybrid); ALPN `http/1.1` for HTTP; certificates
hot-reloaded from files with validation (or any `GetCertificate`), mTLS with a hot-reloadable CA pool
(optional or required), session-ticket keys rotated on a schedule (or supplied for a fleet).

## Alternatives considered

* **`crypto/tls` on a goroutine per connection for its whole life.** Simple and correct, but it is the
  goroutine-per-connection model gnet exists to avoid (a stack and two buffers per idle connection, a
  goroutine handoff per record). Rejected.
* **QUIC API of crypto/tls (`tls.QUICServer`), the only sans-I/O handshake in the standard library.** TLS 1.3
  only, requires the `quic_transport_parameters` extension that TCP clients never send, and would leave the
  record layer (AEAD, nonces, key updates) to us. Rejected: implementing record protection ourselves is
  rolling our own crypto.
* **A third-party TLS stack / cgo (OpenSSL, BoringSSL).** Violates "Go only", adds a native dependency.
* **Keep terminating at the edge only.** Still supported and still the right choice behind a load
  balancer that terminates anyway; measured against native TLS in `docs/tls.md`.

## Consequences

* Data-phase crypto runs on the event loop (as in nginx); handshake crypto runs on bounded goroutines.
* Per connection after the handshake: the `tls.Conn` and the record buffers `crypto/tls` keeps inside it;
  Breeze's own decryption and ciphertext buffers are pooled and returned at the end of every event.
  Measured figures are in `docs/tls.md`.
* Handshake concurrency is bounded using goroutines and a CPU semaphore, **not** the Breeze request
  worker pool. A handshake can wait for a remote peer without occupying a CPU slot.
* The Windows gnet backend writes synchronously (connection_windows.go, Windows write path).
  Moving handshake work off the loop does not make all socket writes non-blocking. Buffer limits are
  scoped to selected queues; they are not a bound on all memory attributable to a connection.
* `crypto/tls` behaviour this design relies on (fact 1) is not a documented API guarantee. A test
  (`TestTLSTemporaryErrorContract`) pins it, so a Go upgrade that changes it fails loudly instead of
  corrupting connections.
* The record-feeding layer is fuzzed three ways (`tls_fuzz_test.go`): the first-flight framer against a
  naive reference for every way of cutting the input into reads; arbitrary client bytes through the whole
  state machine; and a real client whose byte stream is cut into fuzzer-chosen reads with one byte
  flipped, checking that the inner handler only ever sees a prefix of what was sent.
