# `cmd/tls-example`

## What this demonstrates

Breeze terminating TLS itself, on its own event loops, in one `main` package:

- `app.SetTLS(breeze.TLSConfig{...})` before `Run`. The configuration is validated
  there, so a missing, unparsable or expired certificate stops the process at startup
  instead of failing the first handshake.
- **HTTPS and WSS from the same routes.** No handler contains TLS code: `/ws` is an
  ordinary `app.WebSocket` echo route and is served as `wss://` because `SetTLS` is in
  effect.
- `c.TLS()` in a handler: `GET /tls` reports the negotiated version, cipher suite, ALPN
  protocol, SNI name and, with mutual TLS, the verified client certificate's subject.
- **Mutual TLS** (`-client-auth required|optional`, `-client-ca`).
- **Certificate hot reload**: files are polled (`-reload-interval`), `SIGHUP` re-reads them
  now, and a pair that does not load is refused while the one in service keeps serving.
- `app.TLSStats()` as `GET /stats`; the same counters feed the `tls` diagnostic probe.

Not covered here: TLS for the raw TCP host (`TCPConfig.TLS`), session ticket keys shared
by a fleet, and certificates chosen per SNI name. They are in [`docs/tls.md`](../../docs/tls.md).

## How to run it

```bash
go run ./cmd/tls-example -gen-dir ./certs
```

With no `-cert` and `-key` it generates a self-signed certificate for `localhost`,
`127.0.0.1` and `::1`, writes it to `./certs` and prints the path. Without `-gen-dir` the
files go to a temporary directory that is removed on exit. This is for trying the example
only; for a real certificate pass your own:

```bash
go run ./cmd/tls-example -cert fullchain.pem -key privkey.pem
```

It listens on `127.0.0.1:8443`; change that with `-addr`. `Ctrl-C` shuts it down.
`/certs/` is in `.gitignore` because it holds private keys.

## Try it

The client has to be told to trust the generated certificate:

```bash
curl --cacert ./certs/cert.pem https://127.0.0.1:8443/tls
```

```json
{"version":"TLS 1.3","cipher_suite":"TLS_AES_128_GCM_SHA256","alpn":"http/1.1","server_name":"","resumed":false,"client_cert_subject":""}
```

Things to try:

```bash
# TLS 1.2 instead of 1.3
curl --tlsv1.2 --tls-max 1.2 --cacert ./certs/cert.pem https://127.0.0.1:8443/tls

# the name the client asked for shows up as server_name
curl --cacert ./certs/cert.pem https://localhost:8443/tls

# without --cacert the client refuses the certificate (curl: (60))
curl https://127.0.0.1:8443/tls

# plaintext HTTP to the TLS port is answered with 400 and closed
curl -i http://127.0.0.1:8443/

# counters: handshakes, failures, TLS versions, resumed, plain_http, reloads
curl --cacert ./certs/cert.pem https://127.0.0.1:8443/stats
```

WebSocket: `wss://127.0.0.1:8443/ws` echoes what it is sent. Any client that trusts
`cert.pem` works; with Breeze's own client:

```go
conn, err := breeze.DialWS("wss://127.0.0.1:8443/ws", breeze.WSClientConfig{
    TLSConfig: &tls.Config{RootCAs: pool}, // a pool holding cert.pem
})
```

`-min-tls 1.3` refuses TLS 1.2 clients.

## Mutual TLS

Write the certificates once so they stay the same between restarts. Besides the server pair
this writes a client pair, `client.pem` and `client-key.pem`:

```bash
go run ./cmd/tls-example -gen-only -gen-dir ./certs
go run ./cmd/tls-example -cert ./certs/cert.pem -key ./certs/key.pem \
    -client-auth required -client-ca ./certs/client.pem
```

```bash
# no client certificate: refused
curl --cacert ./certs/cert.pem https://127.0.0.1:8443/tls

# the trusted one: served, and client_cert_subject names it
curl --cacert ./certs/cert.pem --cert ./certs/client.pem --key ./certs/client-key.pem \
    https://127.0.0.1:8443/tls
```

With `-client-auth optional` a client without a certificate is served (and
`client_cert_subject` is empty); one that presents a certificate the server does not
trust is still refused. A handler must therefore check that a peer certificate was
verified and is present before it reads one, as `connectionHandler` does.

## Certificate hot reload

```bash
go run ./cmd/tls-example -gen-only -gen-dir ./certs
go run ./cmd/tls-example -cert ./certs/cert.pem -key ./certs/key.pem -reload-interval 5s
```

In another terminal, keep a copy of the certificate being served, then replace the files:

```bash
cp ./certs/cert.pem ./certs/cert-before.pem
curl --cacert ./certs/cert-before.pem https://127.0.0.1:8443/stats   # note certificate_not_after

go run ./cmd/tls-example -gen-only -gen-dir ./certs                  # new pair, same file names
```

Within about the reload interval plus a second, `/stats` over the *new* `cert.pem` answers
and shows a later `certificate_not_after` and `certificate_reloads` one higher. The first
load at startup counts as one reload (two with a client CA file, which is loaded separately).
On Unix systems `kill -HUP <pid>` re-reads the files at once instead of waiting.

To see a refusal, overwrite `cert.pem` with something that is not a certificate. The old
certificate stays in service, `last_reload_error` in `/stats` says why, and writing a good
pair again clears it. The files are checked by size and modification time; a pair caught
half-replaced does not match, is refused, and is tried again on the next check.

## Notes

- The generated certificates are self-signed leaves that act as their own trust anchors.
  That keeps the example to one command and is not how a deployment issues certificates.
- Breeze's own go/no-go for native TLS, its defaults and what has and has not been verified
  are in [`docs/tls.md`](../../docs/tls.md); the design is in
  [`docs/adr/0001-native-tls.md`](../../docs/adr/0001-native-tls.md). Read the go/no-go
  before using native TLS outside an evaluation.
- `go test ./cmd/tls-example` starts the server on a free loopback port and checks each
  behaviour above with a real TLS client, including the refusal cases.
