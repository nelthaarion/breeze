# Breeze — Changelog

All changes made to the Breeze framework.

---

## [Unreleased]

### Server without a worker pool (#73)

#### Fixed

- **`breeze.New(router, nil)` could not start.** `Run` read the pool's worker count on its way to
  gnet to size the event loops, through a nil pointer when there was no pool, so the server died
  before it bound its port, although `dispatch`, the WebSocket queue and the pool probe all treat
  a missing pool as supported. A server without a pool now leaves the loop count to gnet (one
  loop, or one per core with `multiCore`) unless `SetEngineConfig` names one, and
  `(*WorkerPool).Metrics` answers the zero snapshot for a nil pool. `New`'s documentation says
  what a nil pool means; it had been attached to an unexported constant and was not shown.

### Middleware audit: logger, recovery, security, CORS, compression, locale, JWT, OAuth2

CI findings first, then the middleware review.

#### CI

- **gitleaks** flagged the RFC 6455 sample `Sec-WebSocket-Key` (`dGhlIHNhbXBsZSBub25jZQ==`) in the
  WebSocket tests as a `generic-api-key`. It is the nonce printed in the RFC, so it is public by
  definition. `.gitleaks.toml` keeps the default ruleset and allowlists that one value.
- **CodeQL `go/weak-sensitive-data-hashing`**: credential comparisons hashed the secret with bare
  SHA-256 to compare fixed-size digests (`fleet/aggregator` `secureEqual`, the fleet basic-auth check,
  `internal/authguard.Equal`). They now share one keyed double-HMAC comparison
  (`authguard.Equal`, and `authguard.Secret` for a configured credential digested once). Same
  length-hiding property, no unkeyed hash of a password, no allocation once warm.
- **CodeQL `go/allocation-size-overflow`**: `websocket.go` computed the frame size in `int` after a
  guard CodeQL does not recognise; it is now summed in 64 bits and range-checked
  (`internal/mcp` `unionKeys` capacity hints likewise).

#### Fixed

- **`oauth2` open redirect.** `isLocalRedirect` accepted `/\evil.com` and `/<TAB>/evil.com`, which
  browsers read as `//evil.com`. Any backslash or control character is now refused.
- **`oauth2` id_token** was checked for its nonce only. The audience must now include the client id
  and the token must not have expired (OIDC Core §3.1.3.7).
- **`oauth2` refresh** asked the provider once per concurrent request; a provider that rotates
  refresh tokens answers the second use with `invalid_grant` or revokes the session. One request
  refreshes, the rest share its answer, and requests carrying the replaced token within 10 s get the
  same answer.
- **Security headers**: `Permissions-Policy` was written in Feature-Policy syntax, which browsers
  ignore; `X-XSS-Protection` is now `0`; `Expect-CT` is no longer a default. The `With*` helpers
  never merged with the defaults and the generator emitted code that did not compile with more than
  one of them: `DefaultSecurityMiddlewareWith` and `SecurityOptions.Merge` exist now.
- **CORS** sent `Allow-Methods`/`-Headers`/`Max-Age` on every response (about a third of a small API
  response's header bytes); they are now on preflight answers only. A list of origins now costs the
  same as one (headers rendered at construction). Added `https://*.example.com` entries and
  `AllowOriginFunc`.
- **Compression** compressed already-compressed content types, `206` and `no-transform` responses,
  and bodies it made larger; chose brotli over a gzip the client ranked higher; sent raw DEFLATE
  under `Content-Encoding: deflate` (the zlib format is required). Added `Skip` and compression levels.
- **Locale** added no `Vary`, overwrote a handler's `Content-Language`, and allocated on every
  request that carried a `Cookie` or an `Accept-Language`.
- **JWT** sent no `WWW-Authenticate`; lost every refresh-token claim but `user_id` and `role` on
  refresh and exposed the refresh token's own claims to the handler; supported only HMAC keys. Added `AccessKey`/`Keyfunc` (RS256, ES256, EdDSA), `Issuer`, `Audience`,
  `Leeway`, `RoleClaim` (strings or arrays), lookup helpers and sentinel errors.
- **Recovery** could leave a handler's `Cache-Control: public` on its 500.
- The `logging` probe told people to call `middleware.LoggerMiddleware()`, which does not exist.

#### Added

- **Logger**: `LoggingMiddlewareWith` gained `Format` (`LogJSON`), `SkipPaths`/`Skip`, and
  `Events`/`Router` to publish `events.RequestFinished`; `io.Discard` turns line output off. A
  buffered logger flushes on `events.ApplicationStopping`. Buffered cost fell from about 195 ns to
  about 120 ns per request with no allocations. `Collector.AttachEvents` files `RequestFinished` on
  the dashboard's `http` log tab and `RequestPanicked` on its `panic` tab.
- **Recovery**: `RecoveryMiddlewareWith` (`Output`, `Events`, `Handler`).
- `events.HasAudience` / `HasAudienceBus`; `I18n.Generation`; `GenerateJWTWithKey`.
- Events published by the middlewares themselves, all opt-in through an `Events` bus field:
  `RequestFinished`, `RequestPanicked`, `AuthenticationFailed`, and the four `OAuth*`/`TokenRefreshed`.

### WebSocket audit

Reviewed the server, the dialler and the hub against RFC 6455 / RFC 7692 with a hand-written
client that sends exactly the bytes each case needs (and against `gorilla/websocket` and
`coder/websocket`). Defects first, then what was added.

#### Fixed

- **A fragmented message broke the connection.** After the last fragment of any fragmented
  message the connection still believed a message was open, so the next data frame — any data
  frame — failed it with `1002 new data frame during fragmentation`. The dialler had the reset;
  the accepting side did not.
- **The Close frame was never sent.** A peer's Close was echoed with `AsyncWrite` and the
  connection closed by returning `gnetplus.Close`, which closes as soon as `OnTraffic` returns —
  before the queued write runs. The same happened to every protocol-error close. Peers saw a bare
  TCP drop and reported `1006` for a close they had asked for. Closes now go out through the write
  queue and the socket is closed behind them.
- **`Close()` closed the socket at once.** That can reset the connection under a peer that is still
  sending and destroy the Close frame before it is read. The accepting side now follows RFC 6455
  §7: send the frame, wait for the peer's Close (`WSOptions.CloseTimeout`, 5 s), then close, and
  data received meanwhile is discarded.
- **`OnClose` reported `1006` for a close the handler started.** It now reports the code passed to
  `Close`, the peer's code if the peer closed first, and `1006` only when no Close frame was
  involved.
- **Text was never checked for UTF-8** (RFC 6455 §8.1). Invalid text now fails the connection
  with `1007`; fragmented text is checked per fragment, so a fragment that can never become valid
  fails at once. `WSOptions.AllowInvalidUTF8` / `WSClientConfig.AllowInvalidUTF8` turn it off.
- **An oversized message was a protocol error.** It is `1009`, decided from the frame header
  before the payload is read.
- **`OnConnect` could run concurrently with `OnMessage`.** It ran inline in the upgrade handler
  while a fast peer's first message was already being dispatched on another worker. It is now the
  first event of the connection's ordered queue; whatever it sends follows the `101` on the wire.
- **Frames after a violation were still delivered.** Everything after a failing frame in the same
  read was parsed and dispatched. Nothing is delivered once the connection is failing.
- **`Hub.Broadcast` submitted one pool task per client.** A full pool dropped deliveries
  silently, a blocking pool could deadlock when the handlers calling `Broadcast` held every worker,
  and each broadcast allocated per client. It now queues the shared frame directly: 1000
  connections went from 710 µs / 1003 allocations to 26 µs / 3, 10 000 from 7.8 ms to 0.4 ms.
- **`WSHub.unregister` was not idempotent**, so a connection reaching it twice drove `Count`
  negative; `cleanupWS` could also remove the registry entry of a *different* connection that had
  reused the descriptor number. Both are guarded.
- **`WSConn.RemoteAddr()` raced with the connection closing and panicked in `OnClose`.** The address is
  captured at the upgrade.
- **The dialler** now validates incoming text as UTF-8 and Close payloads (it used to echo an invalid
  Close back), answers a framing violation with a Close frame and `1002` / `1009` instead of
  dropping the socket, joins repeated response headers, and refuses an extension it did not offer.
- `Send` accepted any opcode, including a Close frame that left the connection half-closed or a
  control frame over 125 bytes; it now returns `ErrWSBadOpcode`. `Close(0, …)` sent `1002`; it sends
  an empty Close.

#### Added

- **`app.WebSocketWithOptions(path, handler, WSOptions{...})`** — `WebSocket` and
  `WebSocketWithGuard` are unchanged and delegate to it. Options: `Guard`, `OnUpgrade`,
  `CheckOrigin` / `AllowedOrigins` (cross-site WebSocket hijacking defence; `WSSameOrigin`),
  `Subprotocols`, `MaxMessageSize`, `AllowInvalidUTF8`, `EnableCompression` /
  `CompressionLevel` / `CompressionThreshold`, `PingInterval`, `IdleTimeout`, `CloseTimeout`,
  `MaxBufferedAmount`.
- **`permessage-deflate` (RFC 7692)** on the server and in `DialWS`, negotiated without context
  takeover so no connection owns a compressor. Decompression is bounded by `MaxMessageSize` while
  decoding (a few KB cannot become gigabytes) and runs on the pool, not on the event loop.
- **Subprotocol negotiation** on the server (`Sec-WebSocket-Protocol`; `WSConn.Subprotocol()`).
- **Server heartbeat:** `PingInterval` pings quiet connections; `IdleTimeout` closes silent ones.
- **Slow-consumer protection:** `MaxBufferedAmount` closes a peer that stops reading
  (`ErrWSSlowConsumer`, `WSConn.BufferedAmount()`).
- **Rooms:** `WSConn.Subscribe/Unsubscribe/Topics`, `WSHub.Publish/PublishExcept/PublishPrepared/
  Subscribers/Topics`; a closing connection leaves its topics by itself.
- **`WSPreparedMessage`** (`NewWSPreparedMessage`, `WSConn.SendPrepared`, `WSHub.BroadcastPrepared`):
  encode and compress once, send to many.
- **`WSConn`:** `SendJSON`, `Terminate`, `IsClosed`, `ID`, `SetUserData` / `UserData`,
  `BufferedAmount`; **`WSHub`:** `BroadcastFilter`, `Each`, `Connections`, `CloseAll`.
- **`WSPingHandler` / `WSPongHandler`** (and `WSHandlerFunc.Ping` / `.Pong`): see the peer's control
  frames, on the same ordered queue as messages.
- Close codes `WsCloseMandatoryExtension` … `WsCloseBadGateway` (1010–1014); exported errors
  `ErrWSConnClosed`, `ErrWSSlowConsumer`, `ErrWSBadOpcode`.
- `docs/websocket.md` — the reference.

#### Tests

`websocket_conformance_test.go`, `websocket_deflate_test.go`, `websocket_options_test.go`,
`websocket_hub_test.go`, `websocket_client_conformance_test.go` (over 250 cases, the Autobahn
categories: framing, ping/pong, reserved bits, opcodes, fragmentation, UTF-8, closing, limits,
compression), fuzz targets for the frame parser, the UTF-8 stream check and the deflate
functions, and `websocket_bench_test.go`. All hermetic: plain loopback TCP, no external service,
no platform-specific code. They pass under `-race`.

### diag and observability audit

- **Fixed a memory leak in the observability collector.** A map from every parent signal id
  to a count of its children was written on every signal that had a parent and read by
  nothing; it was never pruned. Asynchronous event listeners publish a parent per event, so it
  grew with traffic. Removed.
- **`Publish` no longer allocates.** The metric and index keys were built as strings, twice per
  signal, and a copy of the spans and attributes was made for subscribers even when there were
  none. `Publish` went from 2 allocations / 211 ns to 0 / 188 ns, and a signal with spans from
  3 allocations / 375 ns to 0 / 215 ns.
- **Fixed `Collector.Stats` reading zero with `Metrics: false`.** The totals were counted under
  the per-name metrics, so a collector without them reported zero for everything while its buffer
  filled, and its own diagnostic probe said the counts were "still accurate". They are now atomic
  counters kept for every signal.
- **Fixed `Collector.Rate` under-reporting.** It compared a signal's start time and stopped at the
  first one older than the window, so one long-running workflow that had just finished hid every
  faster signal published before it. It now counts by finish time and scans the whole buffer.
- **`Collector.MetricFor` is deterministic.** With two subsystems publishing one name it returned
  whichever the map reached first. It now returns the busiest (ties: the lowest source). `Graph`
  also orders equal names by source.
- **A self-referential payload no longer crashes the process.** Rendering `p := new(any); *p = p`
  recursed until the stack was exhausted, which Go does not let a program recover from. Chains of
  pointers and interfaces are now bounded. `time.Time` and `time.Duration` payload fields render
  as RFC 3339 and `1.5s` instead of `Time{}` and a count of nanoseconds.
- **`Subscribe` racing `Close` could leave a channel open forever.** The closed check is now made
  under the lock `Close` drains the subscribers under.
- **`Publish` fills in `DurationMS` and `Time`** when a producer leaves them out. The video handler
  published `Duration` alone, so every video request showed `0 ms` in the dashboard and the MCP tools.
- **New: `Metric.LastError` / `LastFailed`, `Collector.Failing`, `Collector.Oldest`.** The counters
  say a name fails; these keep the reason after the buffer evicts the signal, list every failing name
  (not only the busiest fifty), and say how far back the buffer reaches.
- **The dashboard's Events API lists every failing name,** adds each metric's `source`,
  `last_error` (masked) and `last_failed`, and describes the buffer window (`buffered`, `capacity`,
  `oldest`). `breeze_get_signals` passes them on and adds `failing_total` and notes saying when the
  failing list was cut or the buffer is full.
- **The dashboard's diagnostic probe no longer runs the health checks.** It counted them by running
  every one — a database ping, an upstream request — on each read of `/diagnostics`. It also stops
  copying the request and timeline buffers to count them.
- **Fixed a data race in the fleet probe** (it read the heartbeat goroutine's `time.Time`), and the
  fleet, client and migrate probes **no longer report credentials**: the aggregator address, outbound
  request errors and driver errors are redacted (`diag.Redact`, `diag.RedactURL`). The client's last
  failure is no longer cut in the middle of a multi-byte character.
- **The embedded MCP endpoint's probe tells the truth.** A closed endpoint is `off`, not "reachable";
  a bound endpoint nobody is serving is `degraded`; `127.0.0.2` and `[::1]` are recognised as loopback.
- **`breeze_diagnose_service`:** the `subsystem` argument is escaped (a name containing `&` changed the
  request), an unknown `status` is an error rather than "0 of N shown", and the headline counts
  `unknown` subsystems and names the ones that need attention even under a status filter.
- **New in `diag`:** `SetProbeTimeout`, `SnapshotContext` and `GetContext` (a probe that blocks no longer
  hangs the read; default unchanged), `Summarize`/`Overview`/`Headline` (one builder for the dashboard
  and MCP documents), `Redact`/`RedactURL`, `HumanDuration`, `Count`, `CountersFirst`. A report whose
  `Detail` holds a value no JSON document can carry (NaN, a channel) is repaired instead of failing the
  whole document, and `Report.WithDetail`/`WithNotes` no longer write into the caller's map or slice.

### Fleet provisioning: Linux container-to-aggregator routing

- **Fixed Fleet heartbeats and spans silently missing from provisioned fleets on Linux.** The
  aggregator's host-published port is intentionally bound to `127.0.0.1`, so a peer container
  cannot reach that listener through `host.docker.internal`/`host-gateway`. The hosting service
  now writes to its own loopback on the aggregator's container port; peer services use the
  hosting container's private bridge IPv4 address on that same container port. The public
  `aggregator_url` remains the host-side loopback-published address, and no additional host
  interface is exposed.

### Fleet provisioning: proxy-built images

- **Fixed release-mode Fleet hosts missing the aggregator executable.** The Dockerfile
  generated when no local Breeze source tree is available now installs and copies
  `fleet-aggregator` at the same pinned module version as `breeze-mcp`; the entrypoint
  can therefore start the optional aggregator in both source-built and proxy-built images.

### Events and workflow audit: lifecycle events nothing emitted, a condition that could kill the process, double runs on Resume, an unbounded default store

A second pass over `events/`, `workflow/`, the events bridge in `observability/` and the dashboard's Events page, for
defects, missing implementations, security and performance problems. Every item has a test that fails without the fix
(`events/hardening_test.go`, `workflow/hardening_test.go`, `observability/hardening_test.go`,
`dashboard/events_hardening_test.go`, `lifecycle_events_test.go`).

**Missing implementation: the application lifecycle events were never emitted.** `ApplicationStarting`,
`ApplicationStarted`, `ApplicationStopping` and `ApplicationStopped` were declared and the events README said "Breeze
emits built-in events", but nothing in the framework published them, so a listener waited for ever. `Run`/`Stop` now emit
them on `events.Default`, once per process and off the request path: `Starting` synchronously before the engine options
are read, `Started` asynchronously from the boot hook (a slow listener cannot delay the first connection), `Stopping` and
`Stopped` waited for by `Stop` but never past its context. The README and `framework.go` now say exactly which events
something emits; the per-request and WebSocket events stay unemitted by the core on purpose (they would add work to every
request) and are documented as such.

**Workflow: a step's condition could end the process.** A `WithCondition` function ran outside the recovery the step
itself has, on a goroutine of its own, so a panic in it — typically a type assertion on a payload a resumed execution
does not have — took the whole process down where the same panic in the step fails one step. It now fails the step
(`ErrStepPanicked`, no retry, reported to `OnPanic`). A panic inside `OnPanic` is contained as well.

**Workflow: parallel steps read each other's identity.** `ctx.Step()` and `ctx.Attempt()` were pointers shared by every
copy of the execution's context and rewritten by each step as it started. A step running beside another could be told it
was that one, on that one's attempt. Each step invocation now has its own.

**Workflow: Resume.** It rewrote the record without the idempotency key (so a duplicate of the original request after a
restart ran again) and stamped it with the current definition's version (erasing what `Version` is recorded for). It
started a second copy of any execution that was already running, because the store lists everything unfinished; an
execution that finished between Resume's snapshot and its goroutine starting was reopened as pending; and when the step
history could not be read it assumed no step had run and ran them all again. Resume now keeps the key and the version,
skips what this engine is running, re-checks the record is still unfinished, and leaves the execution alone when the
history cannot be read.

**Workflow: a timed-out execution whose rollback failed was recorded as `compensating` for ever.** The transition table had
no `compensating -> timed_out` edge, the final update was refused, and the record stayed non-terminal, so Resume ran the
whole workflow again. The edge is added.

**Workflow: idempotency.** The in-process gate was taken after the store lookup, which left a window in which two starts of
one key both ran; the loser of two simultaneous starts got a result with no execution id; and across processes sharing a
store nothing could stop both. The gate is now taken first, the loser gets the winner's `ExecutionID`, and
`MemoryStore.CreateWorkflow` refuses a second execution for a held key (stores should do the same; the engine returns the
winner when they do). A failing key lookup still lets the workflow run, as before — a duplicate is recoverable, a dropped
execution is not — but is now counted.

**Workflow: the default store leaked — and the bound is now yours to choose.** `MemoryStore` kept every execution it was
ever given, steps, payload and idempotency keys included, for the life of the process, and the engine built one for itself
when nobody passed a store. A bound picked for the application is a decision nobody made, so there is no default:
`NewMemoryStore(maxFinished int)` takes the number of finished executions to keep as a required argument (`0` or less =
unlimited, which is the old behaviour), forgets the oldest beyond it with their steps and idempotency keys, and never
drops one that has not finished; and **`Config.Store` is now required** — `NewEngine` panics, with the fix in the message,
when it is nil. `ListSteps` and `PendingWorkflows` return a stable order instead of map order. This is a breaking change
on purpose: every `NewMemoryStore()` and every `NewEngine(Config{})` needs updating (the tests, the example and the
generated code in this repository are).

**Workflow: event triggers were unbounded — `On`/`OnType` now require the bound.** Every trigger started an execution on a
goroutine of its own with nothing limiting how many, so a burst of events outpacing the workflow grew the process until it
died. `workflow.On(def, sample, maxInFlight)` and `workflow.OnType[T](def, maxInFlight)` take the most executions that
trigger may have in flight as a required argument (`0` or less = unlimited); the excess is dropped on the emitter's
goroutine before anything is allocated for it, and counted as `triggers_dropped` in the diagnostic probe, which reports
degraded. The bound is per workflow because how many is too many depends on the workflow. Breaking: existing `On`/`OnType`
calls need the extra argument.

**Workflow: store errors were discarded.** A failing `UpdateWorkflow` or `SaveStep` left an engine that looked healthy and
recorded nothing. They are now counted (`store_errors`, degraded in the probe) and passed to the new
`Config.OnStoreError`; the execution still carries on. State changes are persisted with a context that survives the
execution's own cancellation.

**Workflow: smaller fixes.** A worker slot is acquired with the execution's context, so a cancelled or timed-out
execution no longer waits behind other executions for one. A trigger firing as `Shutdown` began could `Add` to the
engine's `WaitGroup` while `Shutdown` was in `Wait`, and `Register` racing `Shutdown` could leave a trigger subscribed;
both are closed. `Definition.Steps()` masks and copies step metadata, as `WithMeta` promised. A negative workflow timeout
is rejected by `Validate` (it expired every execution before its first step). `WorkflowTimedOut` reports the deadline that
fired: the step's own timeout for a step deadline, and an empty `Step` when the whole execution timed out, as documented.
Execution ids carry a random suffix, so two instances sharing a database cannot mint the same one.

**Workflow: the payload and the metadata are now persisted, as the documentation always claimed.** The README and `Resume`'s
godoc said both survive a resume; neither ever did, so a resumed execution ran with no payload — a step's condition that read
it silently skipped the step it guarded — and empty metadata. They are now written with the execution (the payload when it
starts; the metadata when a step that changed it completes, *before* that step is recorded as completed, so a record can
never say "done" without what the step computed) and handed back by `Resume`: `Payload[T]` decodes the stored payload into
whatever type the step asks for, and metadata values come back in the codec's generic form (a number is a `float64` under
JSON). A workflow whose steps never call `Set` pays no extra store write. Because everything persisted is written in the
clear, `Config.PayloadCodec` (default `JSONCodec`) is the hook to encrypt or redact; a codec that returns no bytes persists
nothing. A value the codec cannot encode is reported through `OnStoreError` and left out; a panicking codec is contained.
The README also claimed `Shutdown` never waits out a retry delay — it waits for running executions, up to `ShutdownTimeout` —
and that is corrected.

**Events.** `push` bumped `Total` after releasing the lock that guards `Size`, so a reader in between saw `Size > Total`
and the diagnostic probe's `Total - Size` wrapped to ~2^64; `RecorderStats` now has `Evicted`, which is also not inflated
by `ClearRecorderHistory`. The observer and its "wants payloads" flag were two atomics, read at different moments of a dispatch (the
observer when it starts, the flag when it ends), so when one observer replaced another mid-dispatch the old one could be handed
the event value it never asked for, or lose the one it had; they are now a single value, read once per dispatch. A panicking observer was reported without a stack. `Unsubscribe`
left the removed listener (and its closure) reachable in the backing array. `Name[T](b, "")` made the event display as an
empty string and registered "" as a name; it now restores the Go type name. `PublishAsyncBus` copied the payload and the
metadata before finding out nobody was subscribed — the in-memory transport paid that on every export when no aggregator
was running. New: `Bus.DetachObserver(o)` detaches `o` only if it is still the attached observer.

**Events: `Config.MaxAsync`.** Nothing bounded async work: `AsyncGoroutine` starts a goroutine per invocation and
`OverflowSpawn` one for every task the pool queue cannot hold, so emitters that outrun slow listeners — an event per
request — grow the process until it is killed. `Config.MaxAsync` (`0` = unlimited, the default) is the hard ceiling on
invocations in flight, queued or running, in either mode; at the ceiling `AsyncOverflow` decides — `OverflowBlock` makes
the emitter wait for a slot (and `Close` wakes it), anything else drops and counts the invocation (`Bus.AsyncStats()`,
and the diagnostic probe turns degraded). A dropped once-listener is not consumed.

**Observability and dashboard.** A listener returning a wrapped `events.Stop` was shown as failed (`==` instead of
`errors.Is`). The detach function from `AttachEvents` removed whatever observer was attached at that moment, including
another component's; it now uses `DetachObserver`, and a nil bus is a no-op. `IsSensitive` now treats names ending in
`key` as sensitive (`EncryptionKey`, `signing_key`, `X-Api-Key`) — the dashboard documented "key" but only matched the
`api_key`/`access_key` spellings — and adds `passphrase`, `pwd`, `ssn`, `cvv`, `cvc`, `iban`. Payload truncation no longer
cuts a character in half. On the Events page: a compensated execution was never marked finished and stayed on the live
view as running (it emits no `WorkflowFailed`); attaching events twice stacked a second collector and forwarder on the
first; the first attach's detach switched the second off; calling the detach function from two places could close a
channel twice; the query listener and the signal forwarder built their projections even with no browser connected; and
error text — a DSN, a token in a URL — reached the page unmasked (`token=...` and URL passwords are now redacted with the
same filters the Logs and Architecture pages use).

**Generators.** The CLI notes and the generated listener comment contained a double-encoded em dash (`â€”`); fixed in the
event, listener and workflow generators.

The generated workflow block follows the same rule: `breeze add workflow` writes the store's bound as a named, commented
constant (`workflowKeepFinished`, set with the new `--max-finished` flag, default 1000) instead of relying on a default.

### MCP security review: a planning token could generate, an embedded endpoint had no workspace, and the control token leaked three ways

A review of every MCP surface — the control-plane server (`internal/mcp`, `cmd/breeze-mcp`), the embedded endpoint
(`mcp.StartInProcess`) and Auto-MCP (`EnableMCP`) — found the following. Each has a test that fails without the fix; the
two privilege findings were confirmed by running the new tests against the old code.

**Scope could be bypassed through a change set.** `breeze_stage_call` runs a generator tool by name from inside another
tool, so the call never passed through `tools/call` and its scope check. The tool is classified as `planning`; a token
granted `planning` but not `generation` could stage `breeze_generate`, `breeze_add` or `breeze_new` and commit them,
writing project files with a credential minted so that it could not. The capability map claimed the staged calls "were
themselves subject to this same check when they ran"; they were not. `stage_call` now asks the same scope the same
question (the refusal is shared with dispatch, so the answer and the log record are identical), and a test pins that
every stageable tool is classified `generation`.

**An embedded `ModeGenerator` endpoint served the filesystem tools with no workspace.** Every standalone entrypoint
installs a confinement policy; an embed has no entrypoint and the installer is unreachable from outside the module, so
`breeze_verify_project`, `breeze_new` and the rest accepted any path on the host, behind a network listener. An embed is
now confined to `InProcessConfig.Workspace` (new, also on `mcp.InProcessConfig`) or to the working directory. A policy
the process already chose is not overridden.

**The control token leaked.** `breeze-mcp -h`, and the usage printed after any mistyped flag, printed
`$BREEZE_MCP_TOKEN`: the flag defaulted to the environment's value and `flag` prints non-empty defaults. Every child
process (`go test`, `go run`, the docker CLI) inherited the token, so a project's tests — arbitrary code — could read the
credential with `os.Getenv`. And the stderr log wrote caller-controlled strings verbatim (an unknown tool's name, every
argument name), so a token holder could forge whole log lines or send terminal escapes; those fields are now quoted when
they hold anything but ordinary name characters, and bounded.

**Writes could follow a link out of the project.** The commit path refused a link at the destination but checked
nothing above it: `os.Lstat` follows every directory but the last, so a repository shipping `internal -> /elsewhere` had
commits written through it. `.breeze/` history and `llms.txt` followed links too, and generators, which write with
ordinary file calls, followed any link in the tree. Writes made by this package now require their directory to resolve
inside the project, and a generator is refused up front when the tree holds a link leading outside the workspace.
`begin_change_set` no longer copies an unbounded tree (100,000 files / 512 MiB).

**Commands could hang the server or exhaust it.** A timeout killed `go` but not the test binary it had started, which held
the output pipe, so `Wait` blocked until the hung test ended and the timeout bounded nothing. Output was captured
without limit, and nothing bounded how many commands ran at once. A timeout now kills the process group and the wait is
bounded; output keeps its first 2 MiB and last 6 MiB; at most `max(4, NumCPU)` commands run at once.

**Token handling on the network transports.** Both HTTP transports (they share `internal/authguard` now) compare SHA-256
digests of the tokens, which removes the length leak of comparing raw strings. On a listener reachable beyond loopback
a token must be at least 16 characters without whitespace (a typed `secret` was accepted before), and ten wrong tokens
from one publicly routable address lock it out for a minute — correct token included, IPv6 counted per /64, and
loopback, private and CGNAT peers never counted so a proxy or container bridge cannot be used to lock everyone out.
Sessions had a documented 24-hour limit that no code applied; it applies now. The listener gained an idle timeout, a
header cap and a body-read deadline (deliberately no server-wide read or write timeout, which would cut long
verifications short), and `/mcp/features` now logs its refusals and shares the lockout.

Behaviour changes to be aware of: a token shorter than 16 characters is refused on a non-loopback bind (loopback is
unchanged); `breeze_commit_change_set`, history and `llms.txt` refuse paths that traverse a link out of the project;
an embedded `ModeGenerator` endpoint refuses paths outside its workspace; a child process no longer sees
`BREEZE_MCP_TOKEN`. Not changed, and worth knowing: the transports are plain HTTP (terminate TLS in front of a remote
endpoint), and a provisioned container's control token is still passed to `docker run` as `-e`, visible to other local
users for the moment that command runs.

### Event bus audit: once-listeners are removed, async metrics stop double counting, and plugin code can no longer escape

A review of the `events` package against its own documentation turned up the following, each now covered by a test in
`events/audit_regression_test.go` that failed on 2.4.0.

`Once` listeners were never removed. The README says they "run at most once, then remove automatically", and
`channel.pruneFired` existed to do it, but nothing called it, so a spent listener stayed in the snapshot for the life of
the bus: `Count`, `Has` and the inspector kept reporting it, its closure stayed reachable, and every later dispatch
walked past it. A bus that registers a once-listener per request grew without bound. A dispatch now prunes the
once-listeners it ran or found spent, and `Subscription.Active` reports `false` for them (and after `Clear`, `Reset` and
`OffBus`, which it also ignored).

Async dispatch counted every listener twice (`Metrics.Listeners` was 6 for three listeners) and counted `Stopped` once
per `Stop`-returning listener plus once more depending on whether the emitter happened to see the cancellation first.
Listeners now count themselves as they run and a dispatch is `Stopped` once. A zero-length duration sample (routine on a
coarse clock) was indistinguishable from "no sample yet", so the next sample overwrote `MinDuration`; it no longer is.

The lazily started worker pool was read without synchronisation by `Bus.PoolStats` (which the diagnostics probe calls
from another goroutine) and by `Bus.Close`: a data race under `-race`. An emit that had passed the closed check before
`Close` ran could also start a pool afterwards that nothing would ever stop. The pool is an atomic pointer created under
a mutex that `Close` takes, so neither can happen.

Plugin code escaped the recovery the README promises. A panicking middleware was never recovered (it now follows
`PanicMode` and `Emit` returns the `*PanicError`), and a panicking listener `Where` filter was recovered under sync
dispatch but unwound straight into the caller of `EmitAsync`. An observer attached or detached mid-dispatch was given
an end for a dispatch it never saw start, or no end for one it did (`observability.EventObserver` then holds that
dispatch in its in-flight map); the dispatch now finishes with the observer it started with.

`SubscribeBus` registered its listener and attached the topic filter in a second step, so for an instant a subscription
made while traffic was flowing received messages for every topic (500 ms of concurrent publishing delivered tens of
thousands of them). The filter and name are part of the registration now. A nil handler is inert instead of panicking
on the first matching publish. Listener ordering subtracted priorities, which overflows for extreme values; renaming
one event type no longer unregisters the name another type had taken over; a nil handler is named `<nil>` in the
inspector as documented; and the dangling reference to a `Context.Emitter` that never existed is gone (`CorrelationID`
and `RequestID` are set by middleware and are not propagated).

Behavior changes to be aware of: a spent once-listener disappears from `Inspect` immediately instead of staying listed
with `Fired` set (`TestInspectReportsListeners` pinned the old behavior and now inspects before the emit); after
`Backend.Close`, `Publish` and `Subscribe` return `events.ErrBackendClosed`, so an `eventtransport.Transport` that was
closed no longer silently keeps publishing. Asynchronous dispatch still does not run middleware; that is now stated in
the docs rather than implied away.

### Message-broker integration: the Kafka backend commits after handling, closes cleanly and honours deadlines

`events.Backend.Close` is documented as stopping the backend's subscriptions; the in-memory backend's was a no-op. It
now cancels them. `Backend` also gains the optional `events.ContextPublisher` (and `events.PublishVia` to use it), because
`Publish` has no context and an exporter's deadline stopped at the interface; `eventtransport` publishes through it.

The nested Kafka module had no tests and several defects, found by reading it against kafka-go's source and now
covered by tests that run against fakes of its reader and writer. It consumed with `ReadMessage`, which commits the
offset *before* returning, so a message was acknowledged before its handler ran and the handler's error was discarded: a
crash, a failed commit or a handler error lost the message. Messages are now committed after the handler returns, and
handler failures, undecodable messages, commit failures and fetch errors reach a new `Config.OnError`. kafka-go flushes
a partial batch only when `BatchTimeout` expires and defaults it to one second, so every synchronous `Publish` took about
a second; it defaults to 10 ms here and is configurable, as are `BatchSize`, `CommitInterval` and `StartOffset`. `Close`
held the backend lock while closing readers over the network, did not wait for running handlers, closed each reader up
to three times and never removed a cancelled subscription from its list. It now stops subscriptions outside the lock,
waits up to `ShutdownTimeout` for in-flight handlers (which see their context cancelled), and forgets a subscription as
soon as it is cancelled. `Reader.Close` cannot return until the fetch in flight does, and kafka-go holds a fetch open
for `MaxWait`, ten seconds by default, so closing a backend with a live reader took up to ten seconds; `MaxWait` is
500 ms here and configurable. Measured with the real kafka-go client against an in-memory broker that speaks the Kafka
protocol: a lone `Publish` went from 1.000 s to 10 ms, and `Close` with one live reader from 8.8 s to 0.18 s. A fetch error no longer spins the consuming goroutine. TLS and SASL are reachable through
`Config.Dialer` and `Config.Transport`. The private bus the backend builds for itself no longer replaces the process's
event-bus diagnostic (new `events.Config.DisableDiagnostics`). The nested module's `require` of the base module has to
move to the release that contains this change.

### The idle and read-header timeouts now actually run

`Run` passed `WithTicker(true)` to gnet ahead of a `WithOptions`, which replaces the whole option set instead of adding
to it, so the ticker was thrown away: `OnTick` was never scheduled, the coarse clock stood still, and neither
`SetIdleTimeout` (default 120 s) nor `SetReadHeaderTimeout` (default 30 s) ever closed a connection. A client that sent
half a request line and went quiet held its socket for the life of the process, which is the slowloris the header
timeout exists for. `TestSlowHeadersAreCutOff` and `TestIdleConnectionsAreClosed` failed because of it, at `GOMAXPROCS`
1, 2 and 4 alike. Both timeouts are enforced now: a connection that sends nothing for 120 seconds is closed, so a
client that parks an idle keep-alive connection for longer has to reconnect, and `SetIdleTimeout(0)` turns the limit
off. `WithReusePort(true)`, listed before the same `WithOptions`, never took effect either and stays off. With the
sweeper running, the root package passes under the race detector.

### The gnet engine settings are configuration, and `SetPollYield` reaches gnet

What `Run` handed gnet was a list of literals, repeated in `rpc.Server`: one event loop per pool worker, 64 KiB read and
write buffers, round-robin assignment, `TCP_NODELAY`, a five second keep-alive, a one second tick, and which socket
options to set. They are one `gnetcfg.Config` now, set with `Breeze.SetEngineConfig` or `rpc.Server.SetEngineConfig` and
read back, normalized, with `EngineConfig`. Its fields are `EventLoops`, `LoadBalancing`, `ReadBufferCap`,
`WriteBufferCap`, `TCPKeepAlive`, `TickInterval`, `DisableTCPNoDelay`, `DisableReuseAddr`, `ReusePort` and
`AlwaysPollYield`, and the zero value is the configuration both servers always ran with, so a program that never calls
it changes nothing. A value out of range is replaced by the nearest valid one instead of failing the start.
`Config.Resolve` builds a single `gnetplus.Options`, which a server passes through one `WithOptions`, so an option can no
longer be lost to the order of a list, which is how the ticker was lost; the ticker is not a field, because a server
without it stops enforcing its timeouts. `SO_REUSEADDR` and `SO_REUSEPORT` are never set on Windows, where gnetplus turns
either into `SO_REUSEADDR` and another process could take the port over, and `ReusePort` is honored only where gnet
supports it for several loops (Linux, FreeBSD, DragonFly). Two behaviors change with it. `Run` fixed the poll-yield
decision at false, so `SetPollYield(PollYieldAuto)` and `PollYieldNever` were accepted and did nothing; `Run` now takes
the decision from them, and the default is unchanged. And the JSON-RPC listener now sets `SO_REUSEADDR` (not on
Windows), so it can be restarted inside the TIME_WAIT minute as the HTTP one can; `DisableReuseAddr` restores the old
behavior. The tests read the options `Run` hands gnet, through a stub, and assert there is exactly one.

### Tests that only held on one platform

`TestProbeReportsAListenerThatNeverStarted` took its port on loopback and expected the wildcard bind to fail. It does on
Linux; on Windows a socket on `127.0.0.1:P` and one on `[::]:P` do not conflict, the bind succeeded, `Run` blocked for as
long as its listener lived, and the package ran into its ten minute timeout. The port is now taken on the wildcard the
server binds, and the test waits a bounded time for the failure. `TestLoggingMiddlewarePrintsTheTimeTheChainTook` asked
a handler that does nothing for a non-zero duration; the clock Go reads on Windows ticks every 0.5 to 15.6 ms, so the
true reading is 0. The handler now waits for the clock to move. The Docker live tests provisioned under fixed names, so a
container left by an earlier run made the next `docker run --name breeze-live-gateway` fail with a name conflict; every
run now uses names of its own.

### `breeze_get_timeline`: where the time went inside a request

An agent chasing a slow route could read how long a request took (`breeze_get_routes`) and nothing about where
inside it. The dashboard already held a timeline per request, with no tool to read it. `breeze_get_timeline` lists
the timelines held, newest first, each with its total and the step that took the longest by itself, and with an `id`
(a request record's `timeline_id`) returns that request's steps as a tree: each step's duration, its own time less its
children's, and its share of the request. It is served from memory on an embedded endpoint like the other live tools,
and the in-process reader now takes a path with a parameter (`/timeline/:id`), bound as the router binds it.

Two things about timelines decided what the tool may claim, and its notes say both. A timeline is recorded only for a
request that ran while a browser had the dashboard open, because the recorder is attached before the handler runs,
when nobody can know the request will be slow; so an empty list is not evidence that nothing was slow, and a request
record carries a `timeline_id` whether or not a timeline exists. And the framework records one step itself, `Request
Received`: the phases the dashboard README lists (middleware, authentication, cache, ORM, serialisation) exist only
where application code records them, so a one-step timeline says how long a request took and nothing about where. The
README now says so. The recorder also lists each nested step twice (inside its parent and in the flat list), which
would count a step's time again beside the parent that contains it; the tool rebuilds the tree. A step's metadata is
carried only where it is a number or a boolean, because it is whatever the recording code put there, and the keys of
the rest are listed as omitted.

### `breeze_get_queries`, and what `breeze_get_signals` does not hold

The dashboard keeps a query monitor (`/queries`) that no tool read, and the obvious place to read queries was
`breeze_get_signals source=database`. It holds none. A query pushed to the dashboard reaches the observability
collector as an event named `database.query` under the source `events`, with no statement, no duration, and, for a
statement that failed, `failed: false`; the record with the SQL goes to a connected browser and is stored nowhere
else. Of the ten sources the collector can name, only `events` (the bus bridge), `workflow` and `http` (video
requests) have a producer in the framework; the signals tool described database queries, scheduler jobs, WebSocket
activity, OAuth2 flows, cache operations and plugin calls, and the seven sources with no producer now say so when
one of them is empty, and the description says what is recorded.

`breeze_get_queries` reads the monitor: each statement with its duration, rows, file and line, and whether it was slow
or failed, slowest first, with how many of the window were slow and failed. The monitor holds only what the
application's data layer pushes with `Collector.PushQuery`; the framework and the code `breeze add` generates push
nothing, so an empty answer says the data layer is not wired up and not that no query ran. Arguments are held by the
monitor and neither served by its endpoint nor carried; a statement is cut at 400 bytes, at a character.

Looked at and not given a tool: `/cache` (`RecordCacheHit` has no caller outside its own test, so its numbers are
always zero, and its `keys` is hits plus misses; a tool would turn "not measured" into "0% hit rate"), `/video`
(`AttachVideo` is called by one example and by no generated code), and `/capabilities` (one boolean).

### The generated logging block feeds the dashboard's http log tab

`LoggingMiddleware` writes to stdout and nowhere else, so a generated service with a dashboard had an empty http log
tab however many requests it served, and `breeze_get_logs` returned no entries. With a dashboard in the project the
block now passes the middleware a writer that keeps the stdout line and also pushes it to the tab
(`breeze add dashboard` after logging reports that logging needs re-running, as it does for rate limiting). The
dashboard collector is looked up when a line is written, not when the middleware is built, because the logging block
runs before the dashboard's. Measured on the one shared vCPU of the sandbox, the extra cost per request line was
3.1 to 3.7 µs and eight allocations, nearly all in `maskLine`, which rebuilt a map of the masked keys, split the
line, lower-cased every token and joined it again for every line. A line that is already what that join would produce
and has no token that could be a secret now returns as it is, and anything the check is unsure of takes the old path
(a non-ASCII token with a `=` or `:` always does, since the Kelvin sign lower-cases to a `k`): 0.46 µs and one
allocation, and 40,000 generated lines come out identical to the original function's.

Separately, a generated project that already registers `LoggingMiddleware` in `main.go` and then runs `breeze add
logging` logs every request twice. That is unchanged and is in the report for a decision.

### A service can be restarted straight after it served a request

A server that closes a connection first keeps it in TIME_WAIT for about a minute, and the listener did not set
`SO_REUSEADDR`, so a service restarted inside that minute got `bind: address already in use`. The generated `main.go`
dropped the error `Run` returns, printed "Breeze listening on :3000" before the bind, and exited with status 0: from
outside, a service that never opened its port, for as long as the harness cared to wait. (It also explains an app
that "did not open its ports for 40 s" twice in a dozen starts: the starts that followed a run that served requests.)
`RunOn` now sets `SO_REUSEADDR` everywhere but Windows, where it lets another process bind a port that is already
being listened on and a port in TIME_WAIT does not refuse a listener; it does not let two servers share a port, which
is `SO_REUSEPORT`. The `api` and `views` scaffolds now `log.Fatalf` the error. The test serves a request the server
closes, stops it and binds the same port at once; without the option it fails with the bind error.

### The client's plain-TCP dial is bounded by DialTimeout

`gnetplus`'s `DialContext` is `net.Dial` followed by `EnrollContext`, and `net.Dial` has no timeout, so for plain TCP
`Config.DialTimeout` and `Config.Timeout` did nothing toward a host that drops the SYN: a call took 2 minutes 15
seconds with `Timeout` at 2 seconds, one unreachable service holding the fleet aggregator's schema fetch and its log
fan-out, and the tracer's exporter, for that long. That is why `TestLogFanoutRespectsAllowlistWithoutIngestToken` took
133 seconds once and 0.6 another time: its heartbeat names `10.1.2.3`, which a network may refuse at once or drop. The
dial is now made with a `net.Dialer{Timeout: DialTimeout}` and the connection enrolled, as the TLS path already did. A
test builds a listener whose accept queue is full, which is what a dropped SYN looks like, and fails after 8 seconds
without the fix.

### Fleet: an explicit dashboard address, and tombstones for forgotten services

A heartbeat had one address, `openapi_url`, and the aggregator derived a service's dashboard from it by assuming the
same origin under `/dashboard`: one field did two jobs, and a service that serves no OpenAPI document or moved its
dashboard could not be log-stitched. The heartbeat now carries `dashboard_url` (base path included), the registry
stores it, and the log fan-out prefers it and falls back to the derived address, so a fleet that has not been
regenerated reads as it did. It is normalised (credentials, query and fragment dropped, a non-http address refused)
and goes through the same allowlist guard, since the aggregator sends its service token to it. `breeze add fleet`
generates `DashboardURL: fleetEnv("FLEET_DASHBOARD_URL", "")`.

The registry forgets a service silent for twenty times the TTL, after which it was indistinguishable from one that
never existed. It now keeps a tombstone for a day, at most 256: `GET /fleet/api/services?forgotten=1` appends them with
the status `forgotten` and when they were last heard from (without the parameter the list is unchanged, because the
Fleet UI draws every row as a live service), and `breeze_get_services` lists them after the live ones, counts them
apart, and names the live services that advertise neither address, whose lines are missing from `breeze_get_trace_logs`.

### `breeze_makemigration` can be staged in a change set

A migration pair is two files in the working tree, so it belongs in a change set like any generated file: staged calls
write nothing until the commit, two staged migrations are numbered one after the other, and a discarded set writes
none. `breeze_migrate` is deliberately not stageable: it changes a database, not a tree that can be discarded.

### Three conventions the knowledge tools did not have

`breeze_explain_idiom` now explains how the in-process MCP endpoint reads the dashboard (every live tool it reads, the
three environment variables, and that the `mcp` package links the generator, about 5 MB more binary), how a fleet
service advertises its address (`FLEET_DASHBOARD_URL`, `FLEET_OPENAPI_URL`, `FLEET_SERVICE_TTL`, the tools that depend
on them), and what the dashboard counts versus keeps (`/dashboard/api/traffic`, the `counting` field). They are not
checked by `check_idioms`, and say so. A test holds the first to the table of tools the embedded endpoint reads, so a
live tool added without documentation fails it.

### The fleet aggregator's service TTL is configurable

`cmd/fleet-aggregator` had no environment variable for the interval after which a silent service is reported
down (15 seconds, set in code). A fleet whose services heartbeat every minute was reported down for three quarters of
every minute, and one that wanted a fast failure signal could not have one. `FLEET_SERVICE_TTL` takes a Go duration
(`30s`, `2m`). Unset keeps the default. A set value that is not a positive duration stops the process with a
message, because a liveness window that silently reverts to the default is one nobody chose; a bare number is
refused as ambiguous. The registry forgets a service that has been silent for twenty times the TTL, which is now
written in the command's documentation next to it.

### The JSON-RPC listener works on a host with no IPv6

`jsonrpc` apps generate `RPCServer.Run(port, true)`, which binds `tcp://:port`: gnet turns the empty
host into the IPv6 wildcard. On a host whose kernel has no IPv6 the socket is refused before anything is
bound (`socket: address family not supported by protocol`), the listener never exists, and the process goes on
serving HTTP, which binds `tcp4://0.0.0.0` and was fine. The only report was one log line at startup. The probe
already says so (`degraded`, with the reason); this makes the port work.

`RunOn` with an empty host still asks for the wildcard first, because that is what an empty host has always meant
and an IPv6 client of an existing deployment relies on it. When the answer is that the host has no such address
family it binds `tcp4://0.0.0.0` instead, which is the same all-interfaces on the one family the host has, and
records that it did: the probe carries `ipv4_fallback` and `listen_address` and says an IPv6 client cannot reach it.
A named host is bound as given and never retried, and so is any other failure (a port in use, a permission
error), because a fallback that hid those would be worse than the bug. The two options considered were defaulting
to `tcp4` outright, which narrows every dual-stack deployment, and this; the second is the one that cannot break
anyone.

Tests: a stub in place of `gnetplus.Run` fails the first bind the three ways the error arrives (the raw socket
error, wrapped so `errors.Is` sees it, flattened to text, which is what gnet returned here), and checks the
addresses tried, that a named host and other errors are not retried, and the probe; and one test with no stub
asks a real `Run` for an answer on IPv4. That one fails without the fallback on this machine (no IPv6) and passes
either way on a dual-stack machine, where the stub tests carry the logic.

### Generated workflow engines now publish where the dashboard reads

Found by running a generated application end to end, which is the only way it could be found:
with `workflow`, `observability` and `dashboard` in one project, `breeze_get_signals
source=workflow` answered zero while workflows ran. The engine publishes one observability signal
per run, with its steps as spans, directly into a collector and not over the bus; the generated
block gave it `ObsCollector`, the collector the observability block builds. The dashboard reads a
different one, created when it attached to the bus. Every run was published into a collector
nothing reads. The runs' bus events were recorded (under source `events`, as
`events.WorkflowStepCompleted` and the like) and the `live` executions list worked, which is why
nothing looked broken, but the per-run signal, with its duration, state and failed step, was
never visible to the Events page or to an agent.

`dashboard.Collector.Observability` has documented the requirement from the start ("those
subsystems must publish into *this* collector, not a private one, or their signals will never reach
the page"); the generator did not follow it. The generated block now asks the dashboard for its
collector and falls back to `ObsCollector` when there is none (the dashboard has one only once it
has attached to a bus, so the choice is made when the block runs, not when it is generated). The
feature now declares its dependency on `dashboard`, so adding a dashboard after a workflow prints
the re-run hint, and the registry's own invariant test checked that the declaration was real, which
is why the choice is made at run time. Verified live: the same application, rebuilt, reports the two
`checkout` runs under `source=workflow` with their steps.

### The dashboard counts every request, and keeps failures under a bound

`breeze_get_routes` reported a route that had served ten thousand fast requests as never
called, and `breeze_get_recent_errors` could not see a 404, a 400, a 422 or a 429 at all. Both
were the dashboard's capture policy doing what it was written to do. The middleware attributed
a request to a route only when it kept a full record of it, and kept one only when the request
was slow, failed with a 5xx, or arrived while someone had the dashboard open. A fast success
with nobody watching was added to one total and to nothing else. The tools disclosed this in a
note, which is the right thing to do about a blind spot and the wrong place to leave one: an
agent has to read the note, believe it, and then reason around a zero.

The policy is now: **count every request, keep the failures worth keeping.**

- **Every request is counted against its route and status class**, exactly, with no allocation:
  a route lookup, a few atomic adds into the accumulator the routes endpoint and the storage
  already used. The routes endpoint's `requests`, average and maximum latency are now true of
  every request, not of the slow and failed ones (which made the averages systematically
  pessimistic). `errors` is still the 5xx count; **`client_errors`** is the new 4xx count.
- **A failure is kept in full up to a budget per route per window**: 20 client errors and 100
  server errors per route per 10 seconds, counted separately so a 404 flood cannot hide a 500.
  Beyond the budget a failure is counted and not stored, and the count of what was not stored is
  reported. A flood of one failure can no longer churn the ring buffer, and a 5xx flood no longer
  allocates a record per request: the failing path costs what a success costs (3980 ns and 27
  allocations per request before, 894 ns and 8 after, in the same fixture). 2xx and 3xx stay
  unrecorded unless slow or watched, as before.
- **`GET /dashboard/api/traffic`** (new; also readable in-process) serves the exact counts by
  class, per route and for requests no route served, the budgets in force, and `instrumented`:
  whether `dashboard.Middleware` was ever created for this collector. A dashboard that is
  installed without its middleware counts nothing and every route then reads zero, which looks
  exactly like a service nobody called; the diagnostic probe now degrades with a note saying so.
- **The MCP tools say what a zero means.** `breeze_get_routes` and `breeze_get_recent_errors`
  carry `counting`: `exact` (zero is "never called"), `not_measured` (nothing is counting; the note
  names the missing middleware or `Config.Enabled`) or `partial` (an older dashboard with no
  traffic endpoint, which keeps the old caveats). `breeze_get_recent_errors` returns an `exact`
  block beside the sampled records: totals, the worst routes, how many failures were not kept,
  and the policy in the dashboard's own numbers, so "ten 404s" can be told from ten thousand and
  "none" can be told from a sample that kept none. `breeze_get_routes` says "not observed" rather
  than "never called" whenever it cannot stand behind the second.

**Why the dashboard resolves the route itself.** The router resolves a route for every request
and does not keep the answer where a middleware can reach it; putting a field on `Context` would
add a store to the request path of every application, including those that never install a
dashboard, and the disabled path is meant to cost nothing. So the middleware has its own lookup,
which follows the router's rule exactly (of all routes that match, the one registered first
wins: not "static beats parameter", and a table built on that rule attributes requests to the wrong
route precisely where routes overlap). A test asks the real router and the index the same question
over a corpus built to make them disagree (parameter routes shadowing later static ones and the
reverse, wildcards in both orders, duplicate shapes, trailing and doubled slashes, every method
bucket, a node wide enough for the router to build a map) and fails if they differ.

**Measured** (`go test ./dashboard -bench 'ZZ(Routed|MiddlewareDisabled|ChainOnly)'`, the old and new
test binaries run alternately twelve times and the minimum taken, because this machine is one shared
vCPU and a single run drifts by tens of percent):

| | before | after |
|---|---|---|
| middleware installed, dashboard **off** | 509 ns | 512 ns (+3: unchanged) |
| enabled, static route, 200 | +315 ns over off | +366 (+51 ns) |
| enabled, `:param` route, 200 | +319 | +483 (+164 ns) |
| enabled, two `:param`s, 200 | +321 | +509 (+188 ns) |
| enabled, wildcard route, 200 | +313 | +448 (+135 ns) |
| enabled, 404 on a route | +315 | +378 (+63 ns) |
| enabled, 500 on a route, over budget | +3471 ns, 27 allocs | +382 ns, 8 allocs |

Allocations per request on the success paths are identical before and after. The lookup alone
(`BenchmarkZZRouteIndexFind`) is 25 ns for a static route and 110 to 170 ns for a parameter route
with zero allocations, against 380 to 560 ns and two allocations for `Router.Find` on the same
requests. **Not measured:** contention. The counters are atomics on one accumulator per route, so a
single hot route served from many cores contends on its cache line; this machine has one CPU, and
`BenchmarkZZRoutedStatic200Parallel` is the serial number here. It should be run on the target
hardware before the cost is called small at a hundred thousand requests a second to one route.

**What no count can see**, and the tools now say: a request for a path that no route serves is
answered by the framework before any global middleware runs (`router.findDispatch` returns no
chain), so it is in no dashboard count, no log line and no rate limiter. A test holds that claim to
what the framework does. And a request refused by middleware ordered before the dashboard's never
reaches it.

Also fixed on the way: route statistics restored from storage came back with an empty method and
pattern (the accumulator was rebuilt from the key without its name), so the routes endpoint listed
restored counts under no route until something rebuilt them. `RouteStat` and the persisted format
gain `client_errors`, which a file written before it reads as zero. The dashboard README's claim
that every request is captured is replaced by the table above.

### An embedded MCP endpoint reads its own dashboard, and the rate limiter cannot refuse it

`breeze_diagnose_service` on an embedded endpoint already read the process's own diagnostic
registry when given no `service_url`. The tools that read the dashboard (routes, requests, logs,
performance, signals, health) still went out through the service's own listener and came back
through its router. That needed the dashboard installed with credentials the endpoint was handed,
and it put the call behind the application's rate limiter. Measured against a limit of 30 a
minute: after a 40-request burst, `/dashboard/api/logs`, `/requests` and `/health` all answered 429
and `breeze_get_logs` failed, while the direct `breeze_diagnose_service` kept working. The tool was
refused exactly when the service was rejecting traffic, which is when its logs are wanted.

- **Six tools read the collector in memory** when called on an embedded endpoint with no
  `service_url`: `breeze_get_routes`, `breeze_get_recent_errors`, `breeze_get_logs`,
  `breeze_get_performance`, `breeze_get_signals`, `breeze_get_health`. The answer says
  `"service_url": "(this process)"`; their schemas no longer require the URL and their descriptions
  say it may be omitted; with a URL they behave exactly as before and read that service over HTTP.
  No dashboard in the process is an explicit `missing` error that names `breeze add dashboard`.
- **`dashboard.Install` publishes the collector** through a new leaf package,
  `internal/livesource`, which both sides import and which imports nothing. The dashboard imports
  the root package and the root package imports `internal/mcp`, so neither can import the other,
  and the public `mcp` package importing `dashboard` would link the dashboard and its embedded
  assets into every service that only wants an endpoint. The last install wins, as with the
  diagnostic registry; `Collector.MakeCurrent` selects one when a process (a test, usually) installs
  several. The collector is exposed through a closure, so it gains no public `Read`.
- **One shaping, written once.** Each dashboard endpoint is now a function that returns its payload
  (`routesPayload`, `requestsPayload`, `logsPayload`, `performancePayload`, `architecturePayload`,
  `eventsView`, `trafficPayload`); the HTTP handler writes it as JSON and the in-process reader
  returns it, and the tool decodes the same JSON into the same mirror types on either transport.
  The diagnostics endpoint is built differently (a second implementation held to the first by a
  test) and survives on that test; this has no second implementation to drift. Event payloads are
  still left out of `breeze_get_signals` by the mirror type not declaring them, and a test puts a
  card number in a payload and checks it does not come back.
- **Where the reader is attached is not an argument.** It is an unexported field set only by an
  embedded server, for a call that named no URL. A standalone `breeze-mcp` has no dashboard of its
  own, and a test, in a process that has one, checks it does not use it.

Verified three ways per tool: a drift test comparing the direct answer with the HTTP answer on one
collector; a test through `NewInProcess`, the constructor the running endpoint calls (the last
embedded behaviour was written into a sibling nobody calls and passed its tests while a generated
application refused the call); and one through `StartInProcess` with a dashboard whose credentials
the endpoint is not told. A burst past a real limiter, with a real dashboard behind it, shows the
HTTP read refused with `rate_limited` and the direct reads answering.

### The rate limiter and the dashboard: what each says about the other

`middlewares.NewRateLimiter` has no skip path or skip key, only `KeyFunc`, so there is no opt-in flag to
add and no default exemption was added: the dashboard's HTTP API is a brute-force surface and stays
behind the limiter. What changed is that the facts are said where someone meets them.

- The generated `setupRatelimit` carries a comment, when the project has a dashboard, saying the
  dashboard's API is behind the limiter, that an embedded MCP endpoint is not affected, and that what
  the limiter rejects never reaches the dashboard's middleware (the dashboard is registered after
  it, so those requests are counted by the `ratelimit` subsystem and not per route). `breeze add
  dashboard` says the same from the other side when a limiter is already there, and `ratelimit` now
  declares its dependency on `dashboard`, which the registry's own invariant test required once the
  generated code began to differ, so adding a dashboard after a limiter prints the re-run hint.
- `rate_limited` errors from the live tools now point at calling the embedded endpoint without a
  `service_url`, which now works for every dashboard-reading tool. They already report `Retry-After`
  when the response carries one; Breeze's own limiter does not send it, and it was left that way:
  setting a header allocates, and the 429 path was written not to.

### Maintenance

- Toolchain moved to **Go 1.27.3**, which clears fourteen standard-library
  advisories found by `govulncheck`. The build was on 1.27.1, whose stdlib
  carries twelve reachable findings and two more reached through imports:

  `crypto/x509` (GO-2026-6809 — distrust compromised intermediate
  certificates, reached through `websocket_client.go`'s `AsyncWrite`), the
  `net/http` HTTP/2 cluster (GO-2026-6617, -6612, -6611, -6610, -6603 — HPACK
  encoder race, double flow-control refund, repeated initial window changes,
  malformed framing headers, trailer-driven memory exhaustion), HTTP/1
  connection desynchronisation around CONNECT (GO-2026-6613, -6605),
  `net/textproto` MIME header parsing bypassing the memory limit
  (GO-2026-6608, reached through `ParseMultipart`), `crypto/tls` ECH outer
  extension references (GO-2026-6607), and `html/template` context tracking
  and `yield` keyword handling (GO-2026-6600, -6599, reached through template
  execution). A further two — unbounded parsed `Range` headers in `net/http`
  and `os.Root.MkdirAll` following junctions out of the root on Windows — are
  imported but not called, so `govulncheck` reported them as unreachable.

  Because CI resolves its toolchain with `go-version-file: go.mod`, the `go`
  directive is the single source of truth and the only edit needed.
- `Dockerfile` `GO_VERSION` raised to match, so the pinned builder no longer
  reports stdlib vulnerabilities the pinned toolchain has already fixed. The
  comment above it explains why that mismatch is worth chasing.
- Nested `go.mod` in `fleet/transport/eventtransport/backends/kafka` moved in
  step. `./...` never reaches it — kafka-go is deliberately outside the
  framework's dependency graph — so it carries its own directive, and a stale
  one there is invisible to every existing check.
- The two fallbacks used when `runtime.Version()` is a release candidate or
  devel build now track the directive they document themselves as mirroring:
  `internal/generator`'s `fallbackGoDirective` and `internal/mcp`'s
  `fallbackBuildImage` (`golang:1.27-alpine`).

Six work items were developed concurrently and each had written its own
`## [Unreleased]` heading, so the file had six sections at the same level all
claiming to be the next release. They are now `###` subsections under this one
heading, in reverse chronological order, which is what a reader collapsing the file
to `##` needs in order to see one unreleased block and eight releases.

### A dead service was invisible to an agent: `breeze_get_services`, `breeze_get_trace_logs`

A service that is down cannot say so. It exports no spans, so a failing trace stops at its
caller and the explanation names the caller: "auth-service returned 502", when the cause is
that orders-service is gone. The aggregator knew. Its service registry marks the dead
service down within seconds of the heartbeats stopping, and logs every service in a trace
by asking each of them. No tool read either, so the one fact that turns "this service is
failing" into "its dependency is gone" was in the dashboard and not in reach of an agent.

- **`breeze_get_services`** reads the registry: status, last heartbeat, instances,
  versions, down services first. `down` is inferred from silence and the tool says so; the
  registry also forgets a service after twenty times the TTL, so absence is not health.
- **`breeze_get_trace_logs`** reads what every service in a trace logged, merged into one
  timeline, from addresses the services heartbeat. A service that could not be read is
  listed with the reason: its evidence is missing, not empty.
- **`breeze_explain_incident`** now joins the topology and the registry. When the failing
  service calls a service the registry reports down or degraded, the explanation says so
  and `suspects` names it; `next_steps` lists the calls that would answer what the
  explanation cannot. A callee the registry has never heard of is a next step, not a
  suspect: a service that never heartbeats looks the same as one that was forgotten.
  A service the registry reports down that the topology does not tie to the failing one is
  listed as a lead, `other_down_services`, and worded as one. An edge is built from the
  callee's own spans, so a service that died before it exported one has none however often it
  was called, and the first live run did exactly that. It is a lead because a fleet usually
  has something unrelated down, and blaming it on timing would be a guess.
- Tested against a real aggregator: gateway calls auth-service calls orders-service, and
  orders-service stops heartbeating.

### A generated fleet service could not be log-stitched

The aggregator reads a service's logs for a trace from the address its heartbeat carries,
and the only way a heartbeat gets one is the tracer's `OpenAPIURL`. The block `breeze add
fleet` writes never set it, so a generated service was traced and its logs were silently
missing from the merged view. The block now reads `FLEET_OPENAPI_URL`: the service's
address as the aggregator reaches it, of which only the host is used. Empty advertises
nothing, as before. The aggregator checks contracts only when a hash is sent as well and
none is, so no document has to exist at the path. The command says to set it. In the fleet
example, `auth` and `gateway` read `AUTH_OPENAPI_URL` and `GATEWAY_OPENAPI_URL` the way
`orders` already read its own.

### The aggregator's trace-log panel read only the `app` tab

`logFanout.fetch` sent no level, which the dashboard answers with `app`. The merged log
panel for a failing trace showed what each service did and never what went wrong: the
failure is filed under `error`. It now reads every tab, one request each, because the
endpoint has no "all" and an older dashboard answers an unknown level with an empty list,
which is indistinguishable from a trace that logged nothing. A tab that cannot be read
fails the service instead of being reported as complete.

### Observability signals and dependency health had tools to read neither

The dashboard records what happens inside a service, and serves it, and no tool read it. A
request that failed because a query failed, a job that never ran, a listener that threw, a
workflow stuck on a step: the only thing an agent could learn was a count in a diagnostic
("0 signals"). A dead database was visible only on a page.

- **`breeze_get_signals`** reads the observability collector: which names are failing and
  how often (from counters, so they survive eviction), then the recent signals, across
  events, database, scheduler, workflow, WebSocket, OAuth2, cache and plugins. Failures only
  by default. Event **payloads are not returned**: they are application data, and a model's
  context is not the audience of a page a person chose to open. An unknown `source` is
  refused rather than answered with the empty list the dashboard would give.
- **`breeze_get_health`** reads the application's health checks and declared connections,
  failures first. The dashboard registers one check of its own, which says the dashboard is
  running; a service that registered nothing else is told so instead of showing "1 green".
- Both are `runtime` capability and served by an embedded endpoint. Tested against a real
  dashboard, bus and collector, with listeners that really fail.

### A rate-limited service answered the live tools with a bare "returned 429"

The dashboard's API is mounted on the same router as the application's routes, so with
`breeze add ratelimit` it sits behind the same limiter. Measured on a generated application:
after a burst past the limit, `/dashboard/api/logs`, `/requests` and `/health` all answered
429, and so did every tool that reads them, while the in-process `breeze_diagnose_service`,
which reads the registry directly, carried on working. The tools are refused exactly when the
service is being asked for more than it allows, which is when an agent is most likely to be
asking. "returned 429" sent a reader to check credentials and URLs that were fine.

The error is now its own kind, `rate_limited`, and says whose limiter said no, carries the
`Retry-After` the service sent, and names what still works: `breeze_diagnose_service` with no
`service_url` on an embedded endpoint, whose `ratelimit` subsystem reports how many requests were
rejected. The limiter's behaviour is unchanged; exempting the dashboard from it is a security
decision for the application, not one for a diagnostic tool.

### Starting the MCP endpoint hid the application's JSON-RPC server from diag

The diagnostic registry keeps one entry per name and the last `rpc.Server` constructed takes
it, which is the right rule for an application's own servers. The MCP endpoint speaks
JSON-RPC too and builds an `rpc.Server` to do it, and each one it built replaced the
application's `jsonrpc` entry with a report of five MCP methods (`initialize`, `tools/list`,
`tools/call` and two more) and no listener. An application with both `breeze add jsonrpc`
and `breeze add mcp` could not see its own JSON-RPC server: not its methods, not its call
counts, not whether it was listening. The new `mcp` feature made that combination ordinary.

`rpc.NewServer` takes options, source-compatibly because the parameter is variadic, and
`rpc.WithoutDiagnostics()` keeps a server out of the diagnostic. The MCP endpoint's server is
built with it: an adapter is not the application's JSON-RPC server and has a diagnostic of its
own, `mcp`. Found by running a generated application with every module and reading its
`jsonrpc` diagnostic: the methods were not the ones the application had registered.

### The JSON-RPC probe said `ok` for a listener that never started

A `rpc.Server` owns its own listener, and the usual way to start it is on a goroutine whose
only report is one log line. `gnet.Run` blocks while the listener lives, so it returns only
when the listener is gone, and the commonest cause is the port being taken. The process that
results looks healthy, serves every HTTP route, and answers nothing on the JSON-RPC port.
The probe reported `ok` for it: `listen_port` is the port that was asked for, not proof that
anything is bound to it, and the server did not know its own listener had ended.

`RunOn` now records how the listener ended, and the probe reports `degraded` with the
reason (`detail.stop_reason`, `detail.stopped_at`, `detail.listening: false`), ahead of every
other finding because nothing else matters if no client can connect. A server that was never
asked to listen, served over stdio or embedded, has no listener to be missing and is not
faulted. Found by generating an application with every module on a host without IPv6, where
the wildcard bind fails with `address family not supported by protocol` and the probe said
nothing.

### An embedded endpoint diagnoses its own process directly

`breeze_diagnose_service` on an embedded endpoint with no `service_url` reads the diagnostic
registry of the process it is in. It used to go out through the dashboard's HTTP endpoint
to read what was already in memory, which needed the dashboard installed and its credentials.
A service without the dashboard can now be diagnosed by its own control plane. Given a
`service_url` it reads that service over HTTP as before; a standalone `breeze-mcp` is
unchanged. A test holds the direct read and the dashboard's endpoint to identical answers.

### `breeze_migrate` and `breeze_makemigration`: the last two CLI commands, as tools

`breeze migrate` and `breeze makemigration` were the only commands in the CLI with no
MCP tool. An agent could scaffold a project, generate a model, wire in twenty-three
features and verify the result, and then had to leave MCP to change the schema it had
just described. The server now registers 42 tools.

- **`breeze_makemigration`** creates the numbered `NNNN_name.up.sql` / `.down.sql` pair.
  It is a generator call like `breeze_generate`, classified `generation`, and
  `migrations_dir` is held to the generator's own rule: relative, inside the project.
- **`breeze_migrate`** runs `status`, `up` or `down [steps]` through the project's own
  `cmd/migrate` runner. It is classified `provisioning`, not `generation` or
  `verification`: it changes a live database by running project code, nothing else
  does, and the capability rule is that the more privileged category wins. A token
  minted to run tests or write files cannot roll a schema back.
- **It does not call `generator.Migrate`.** That function ends in `os.Exit` with the
  runner's status, which is right for a CLI and wrong inside a server: the first failed
  migration would have ended the MCP process. The tool runs the same `go run
  ./cmd/migrate` itself and returns the failure as a result. The status it reports is
  `go run`'s; the runner's own is the `exit status N` line `go run` prints, which stays
  in the output.
- **No connection string is accepted as an argument**, and the runner's output is
  scrubbed of `BREEZE_DATABASE_URL` before it is returned, because a driver error is
  exactly the message that echoes it. Whoever starts the server decides which database
  an agent can reach; the agent chooses only what to do to it. There is no default
  action either: the CLI's bare `breeze migrate` means `up`, and an omitted argument
  should not apply migrations.
- Both are workspace-scoped, so they are never registered in `app-runtime` mode or
  served by an in-process endpoint. The in-process endpoint stays read-only.
- `generator.ValidatePathFlag` is exported so a path forwarded to the runner is held
  to the same check as the generators' own path flags instead of a second copy of it.

### `breeze_verify_project` reported every dashboard + fleet project as misordered

`fleet-before-dashboard` compared the *text* position of the two `router.Use` calls in
a file. `breeze add` appends each feature's `setupX` function below the last in the
order it was added, and Fleet depends on the dashboard, so `setupFleet` is always
written below `setupDashboard`. The dispatcher in the same file calls them in priority
order, Fleet first, so the runtime order was right and the report was wrong:
`ok: false`, one error, on a project nothing was wrong with.

The check now decides from what the file says. Two calls in one function run in the
order they are written; two calls in different functions run in the order a function in
the same file calls them; when the file does not say, nothing is reported. That also
closed a false negative the old check had the other way round (dashboard's function
written second but called first). Regression tests include one that runs the real
`breeze add dashboard` and `breeze add fleet` and checks the output.

### A generated service with the dashboard and Fleet exited on its first traced request

`breeze add dashboard` then `breeze add fleet` produced a service that crashed with a
nil-pointer panic as soon as the tracer logged anything, and a failed span export
to an aggregator that is not up yet is enough. `setupFleet` is dispatched before
`setupDashboard`, because Fleet's middleware has to be registered first, so the
dashboard's collector did not exist when the tracer was built, and the block wrote
`Logger: DashboardCollector.PushLog`. A method value takes its receiver when it is
evaluated: it was bound to nil for the life of the process, and the first logged line
dereferenced it in a background goroutine. The end-to-end scaffold test compiled the
result and was satisfied.

The block now forwards through a `fleetLog` function that looks `DashboardCollector`
up when a line is logged. A line logged before the dashboard is installed has nowhere
to go and is dropped. Existing projects pick the fix up with `breeze add fleet --force`.

`TestNoSetupFunctionUsesAHandleAssignedByOneDispatchedAfterIt` reads the whole
generated file, takes the dispatch order from `RegisterGeneratedFeatures`, and fails
when a setup function uses, at setup time, a package-level handle that only a
later-dispatched function assigns. It is structural rather than a search for the one
line, and across every feature and generator it finds nothing else.

### The dashboard dropped every log line that was not at one of its five tab names

`Collector.RecordLog` matched `app`, `http`, `error`, `panic` and `warning` exactly and
discarded anything else without a sound. The rest of the framework does not speak only
those five: Fleet's tracer logs at `warn`, and the fleet example logs at `info`, so the
tracer's own account of why spans were not being exported, and the example's
application lines, never reached the dashboard they were wired into. Only `error`
lines survived, which is why the merged log panel showed the failure and none of the
work that led to it.

`info` and `debug` are now filed under `app` and `warn` under `warning`, entries carry
the name of the tab they are on (what `LogEntry.Level` documents), and a level nobody
anticipated goes to `app` rather than nowhere. Reading follows the same names and still
answers an unknown level with nothing, because a typo answered with the app tab would
look like an answer.

### `breeze_get_logs`: a trace id now reads every level, and `all` exists

Behaviour change. The tool's description says filtering by `trace_id` is the way to see
every line one request produced, but the level defaulted to `app` even then, and the
failure of a request is on the `error` tab: an agent that asked for the lines of a
failing trace was told there were none. With a `trace_id` and no `level` every tab is
read and the lines are merged in the order they were logged. `level=all` asks for the
same without a trace id; an explicit level still reads one tab. `warn`, `info` and
`debug` map to their tabs, and an unknown level is refused instead of being sent on,
because the service answers one with an empty list, which reads as "nothing was logged".
Merging compares times as times: RFC 3339 trims trailing zeros, so `.98` sorts after
`.981` as text.

### `breeze add mcp`: the in-process MCP endpoint, as the twenty-fourth feature

Until now the only way to turn the in-process endpoint on was to read
`cmd/fleet-example/gateway` and copy its `startControlPlane` into `main`. That is a fair
thing to ask of someone embedding it and an unreasonable one of an agent that has just
built a service through this generator and has no other way to make it observable. The
feature writes `setupMcp`, dispatched after every other feature so each subsystem it
reports on has already registered, and `breeze_add` can add it like any other.

What the block wires is narrow on purpose, and each narrowing is a decision the
framework had already made:

- **Always `ModeAppRuntime`**, so the tools that generate code, run migrations or drive
  Docker are not registered at all in the generated service, and there is no flag to
  change that. To let an agent act on a service, expose the action as a route and mark
  it for Auto-MCP; the endpoint stays a window.
- **Configured from the environment**, so one build is correct everywhere:
  `BREEZE_MCP_PORT` (default 2000 from `--port`; `0` switches it off),
  `BREEZE_MCP_HOST`, `BREEZE_MCP_TOKEN`, `BREEZE_MCP_SCOPE`.
- **A scope that does not parse stops the process** instead of being treated as
  unscoped: a typo must not widen the token it was meant to narrow.
- **The token is printed only when it was generated.** One that came from the
  environment is already known to whoever set it.
- The binary grows, because the `mcp` package links the generator and the verification
  tools whether or not an agent ever calls them. Measured on a service with eight other
  features (events, observability, dashboard, fleet, workflow, ratelimit, compression,
  websocket): 22.9 MB without it, 28.2 MB with it, about 5 MB. The command says so.

### The HTTP client has a diagnostic probe

`client` was the one subsystem of the framework's own a service uses to reach its fleet
that could not be asked how it was doing. Fleet's exporter posts spans through it and a
gateway calls its upstreams through it, so when a dependency is down it has seen that
first-hand, and the only record was a log line the caller happened to write. The
`client` probe reports responses, failures, timeouts, dial failures, connection reuse,
5xx responses and the most recent failure's message.

- Counted like every other probe: with counting off, the default, each counter is one
  atomic load, and the report says the counts were not measured instead of presenting
  zeroes that read as an idle client. Aggregated across every client in the process, so a
  service that builds one per request cannot leak through a registry.
- **Degraded only when nothing has ever succeeded.** Cumulative counts cannot say a
  flaky dependency is unhealthy, so the status does not claim it. A 5xx is reported as
  the far end failing, which is a different problem from it being unreachable.
- Only requests that reached the network are counted. A request rejected before it was
  sent is a bug in the caller, and its error quotes the URL, which can carry credentials a
  diagnostics endpoint must never serve; that case is tested.
- `Client.Do` now has named results so one deferred call sees the outcome of each of its
  returns. No signature change.

### `breeze_get_recent_errors` says what the dashboard keeps

The dashboard counts every request but records one in full only while someone has the
dashboard open, when it was slower than `slow_request_ms`, or when it failed with a 5xx.
A 404 or a validation failure served with nobody watching is counted and not kept. The
tool told an empty result to check that the middleware was installed and that traffic had
arrived, which sent the reader after a fault that was not there, and a result with server
errors and no client errors read as "the clients are behaving". Both notes now state the
policy. The dashboard's behaviour is unchanged: the fast path is the point.

### Graceful shutdown: `Breeze.Stop`

#### Added

- **`Breeze.Stop(ctx context.Context) error`** — a running server can now be
  stopped. `Run` wrapped `gnetplus.Run`, which blocks for the life of the process and
  discarded the one handle that can end it, so there was no way to shut a Breeze
  server down at all. That blocked moving a consumer's socket tests onto Breeze's
  WebSocket support: all of them tear down between runs through the `gnetplus.Engine`
  handle, and Breeze had no equivalent.

  The shape is `net/http.Server.Shutdown`'s, deliberately — a context for the
  deadline, graceful first and forced after:

  1. New connections are refused from the first instruction, before anything is
     torn down.
  2. Every active WebSocket connection is sent a Close frame with **1001 (going
     away)** and its handler's `OnClose` is queued on that connection's ordered
     dispatch queue.
  3. Work already dispatched to the worker pool — blocking routes, WebSocket
     handler callbacks — is given until `ctx` is done to finish.
  4. The engine is torn down, which closes the listener and force-closes whatever
     is still connected, and `Stop` waits for `Run` to return.

  Returns `nil` on a clean stop, `ctx.Err()` when step 3 ran out of time (the
  teardown still happens — that is the forced half), `ErrNotRunning` when there
  was no engine to stop, and `ErrShutdownIncomplete` when gnet's own teardown did
  not finish. Idempotent: later calls report the first call's result without
  repeating any of it, and a call that overlaps the first waits for it rather than
  starting a second teardown.

- **`Breeze.OnBoot`** now keeps the `gnetplus.Engine` gnet hands it. That handle is
  the whole mechanism; `gnetplus.Run` never returned it and Breeze never asked for it.
  Per-engine rather than gnet's package-level `Stop(addr)`, which stops "the last
  engine registered for this address" and is deprecated upstream for exactly that
  reason — two Breeze instances in one process now stop independently.

- **`Breeze.OnOpen`** closes connections that arrive during a shutdown. gnet
  cannot close a listener without tearing the engine down in the same step, so
  without this "stops accepting" would only become true at the very end, after the
  graceful wait it is supposed to precede. The upgrade handler refuses with **503**
  for the same reason: an upgrade can arrive on a keep-alive connection accepted
  before the shutdown began, and registering it after `Stop` swept the registry
  would leave that handler hearing about the close only from the force-close, as
  1006, after `Stop` had already returned.

- **`ErrNotRunning`, `ErrServerStopped`, `ErrShutdownIncomplete`.**

#### Changed

- **`Run` returns after `Stop`, rather than blocking forever.** The usage the
  feature exists for —

  ```go
  go func() { _ = app.Run(port, true) }()
  // ...
  _ = app.Stop(ctx)
  ```

  — needs `Run`'s goroutine to actually exit, not merely `Stop` to return. `Stop`
  waits on `Run`'s own exit rather than on `Engine.Stop`'s return, because that
  call polls a flag on a half-second ticker: waiting for it would put 500 ms into
  every shutdown, and it answers a weaker question than the one callers care about.

- **`Run` refuses to start a stopped instance** (`ErrServerStopped`). A `*Breeze`
  gets one lifetime: after `Stop` the WebSocket registry, hub and dispatch queues
  are torn down, and rebinding the port would serve traffic with half its state
  already collected.

- **A drain the worker pool refuses now runs on a goroutine** instead of being
  dropped. `wsDispatchQueue` sets `running` before dispatching its drain, so a
  dropped drain left the connection with no consumer for the rest of its life —
  every later message, and the close event, queued behind a worker that never
  started. A pool that has been shut down refuses silently and an `OverflowReject`
  pool refuses when full, so neither needs an application bug to reach. Ordering is
  unaffected: what guarantees it is that exactly one drain exists, not where it
  runs, which is why the no-pool path has always been a goroutine.

- **A request the pool refuses no longer leaks its pooled `Context`.** `dispatch`
  uses `SubmitErr` and puts the `Context` and the shutdown counter back when the
  task will not run.

#### Tests

- `shutdown_test.go` runs a real server on a real port for each case, because the
  property is not "Stop returned" but "the server is gone": the port is free,
  `Run`'s goroutine has exited, and every handler was told.
- The three cases the issue asked for: `TestStopWithNoConnectionsClosesTheListener`,
  `TestStopWaitsForInFlightRequests` (a blocking handler, verified still running
  when `Stop` is called and finished when it returns, with the client's 200
  received), and `TestStopClosesActiveWebSocketsAndFiresOnClose` (four connections;
  `OnClose` fired for each with **1001** before `Stop` returned, and each peer saw
  1001 on the wire rather than the 1006 a bare socket close produces).
- `TestStopDeliversQueuedMessagesBeforeOnClose` is the ordering guarantee under a
  shutdown, repeated, and asserts a message was actually delivered so it cannot
  pass by delivering none. Verified against the failure it exists for: removing
  the drain wait fails it and `TestStopWaitsForInFlightRequests` on the first
  iteration.
- `TestStopReturnsContextErrorWhenTheDeadlinePasses` covers graceful-then-force,
  `TestStopIsIdempotent` and `TestConcurrentStopPerformsOneShutdown` the repeat and
  racing callers, `TestStopDuringStartup` a `Stop` that beats gnet's boot,
  `TestStopAffectsOnlyItsOwnInstance` two servers where only one is stopped,
  `TestStopRefusesNewConnectionsImmediately` and
  `TestStopRefusesUpgradesOnExistingConnections` the two ways a connection could
  still slip in mid-shutdown, and `TestStopNotifiesWebSocketHandlersWithAClosedPool`
  the caller who shuts the pool down first — verified against the failure it exists
  for: with the drain dispatched by `Submit` instead, it times out after 10 s.

#### Notes

- `Stop` does not shut down `Breeze.Pool`. The pool is supplied by the caller and
  may be shared with subsystems that outlive the HTTP server, so follow `Stop`
  with `Pool.Shutdown(ctx)` when the pool is the server's alone.
- Inline requests are not counted as in-flight, and do not need to be: an inline
  handler runs on the event-loop goroutine inside `OnTraffic`, and the shutdown
  signal is delivered to that same goroutine as a queued task, so it cannot be
  processed until the handler has returned. Counting them would have put two
  atomic read-modify-writes on the one request path in Breeze that has none.

### Inbound WebSocket messages were delivered out of order

#### Fixed

- **A connection's messages could reach its handler in the wrong order.**
  `dispatchMessage` submitted each inbound message to the worker pool as its own
  task, so two messages from one connection could be picked up by two workers and
  run in either order. Ten sequentially numbered messages sent back-to-back came
  back as `[0 4 1 2 3 5 8 6 7 9]` on one run and correctly ordered on the next,
  which is why it survived: any single run had a fair chance of looking fine.

  A handler parsing a stream cannot recover from this. It is also the one place
  Breeze's two WebSocket directions disagreed — `websocket_client.go`'s read pump
  has always delivered in order, and the gnet transport's per-connection loop does
  too.

  Delivery now goes through a per-connection single-consumer queue
  (`wsDispatchQueue`). A `running` flag means exactly one drain task exists per
  connection at a time, and it pops from the front, so order is a property of the
  structure rather than of scheduling.

  **A per-connection mutex would not have fixed this.** It makes deliveries
  non-overlapping and says nothing about which of two already-queued messages
  acquires the lock first. That is the same coincidence that caused the bug.

  A drain occupies a pool worker only while it has something to deliver, so this
  is a queue plus a flag rather than a goroutine per connection: ten thousand idle
  WebSocket connections keep no goroutines.

- **`OnClose` could overtake messages still queued ahead of it.** It was its own
  pool task. An application that releases per-connection state in `OnClose` would
  then be handed a message with that state already gone. Close now travels the
  same queue, so it lands after everything delivered before it.

#### Security

- **The queue is bounded** at 256 events per connection, and a connection that
  overruns it is closed with 1009 rather than having messages dropped. It is a
  buffer a peer fills and a handler drains, so unbounded it is a memory
  exhaustion vector; dropping instead of closing would silently hand a handler a
  stream with holes in it.

- **A panicking handler no longer strands its connection.** One drain now
  delivers many messages, so a panic escaping it would leave `running` true with
  nothing consuming — every later message on that connection queued behind a
  consumer that no longer exists, and a connection that goes silent rather than
  losing one message. `wsDispatchQueue.call` recovers per event, which the old
  pool-task-per-message design got from `WorkerPool.runTask` for free.

#### Tests

- `TestInboundMessagesArriveInOrder` sends 32 tagged messages back-to-back and
  repeats the exchange 30 times, because a single run does not distinguish fixed
  from lucky. Verified against the bug: reinstating the old dispatch fails it on
  iteration 1. `TestInboundOrderHoldsWithASlowHandler` repeats it with a 1 ms
  handler, which is where the reordering was easiest to produce.
- `TestOnCloseArrivesAfterEveryMessage` and
  `TestOrderedDispatchDoesNotStrandAConnectionOnPanic` cover the two failure modes
  above. All four pass under `-race -count=5`.

### Outbound WebSocket: `breeze.DialWS`

#### Added

- **`breeze.DialWS(url, WSClientConfig)`** — a Breeze process can now dial a
  WebSocket server. The inbound half was complete; there was no way to open a
  connection, which blocked moving a P2P networking layer onto Breeze since
  every node in one both accepts and dials.

  Full RFC 6455 client: the `Sec-WebSocket-Key`/`Accept` exchange with
  verification, mandatory frame masking, binary and text frames, ping/pong,
  fragmented-frame reassembly, and the close handshake. `wss://` through
  `crypto/tls`, matching `client/client.go` — gnet has no TLS of its own.

- **`WSConn.OnMessage`, `OnClose`, `Ping`, `Pong`, `Recv`, `Subprotocol`,
  `IsClient`** for a dialled connection. Callbacks are registered after the dial
  rather than passed in the config, so a handler can name the connection it
  belongs to — the right way round for a peer table keyed on the connection.

#### Changed

- **`DialWS` returns the same `*WSConn` the inbound side hands a `WSHandler`.**
  That was the point of building it rather than a separate client type: a
  dispatch loop holding accepted and dialled peers in one table would otherwise
  need two of every code path, with nothing stopping it getting one wrong.

  `WSConn.conn` changed from `gnetplus.Conn` to `wsRawConn`, a three-method interface
  (`AsyncWrite`, `Close`, `RemoteAddr`) that `gnetplus.Conn` already satisfies. No
  inbound behaviour changed. Three methods rather than gnet's forty because
  everything else on that interface is inbound-only, and requiring it would mean
  the outbound adapter faking a read path it does not use.

- Frame encoding split by role. RFC 6455 §5.3 requires a client to mask every
  frame it sends and §5.1 forbids a server from masking any, so
  `buildWSFrameMasked` joins `buildWSFrame` and `WSConn.client` selects. Masking
  keys come from `crypto/rand`: the key exists to stop a hostile intermediary
  steering a proxied stream, which a predictable sequence would not do.

#### Not included, deliberately

- **Reconnection and backoff.** A redial policy needs peer scoring, whether the
  address is still in the validator set, and how long to wait. A connection
  primitive can answer none of those. `OnClose` reports 1006 for a drop with no
  close frame and the peer's code otherwise, which is the signal a redial loop
  needs to tell an orderly shutdown from a network failure.

- **gnet for the outbound path.** `client/client.go` dials on gnet for one I/O
  model in both directions; this does not, and the reason is stated in
  `websocket_client.go`. gnet's client mode delivers reads to an engine-owned
  handler, and Breeze's engine handler dispatches by file descriptor through
  HTTP/WebSocket state — so an outbound connection would have to be registered
  into a *running server*, and `DialWS` could not be called by a process that
  does not serve. A P2P node dials before, and often without, listening.

  The cost, stated because a consumer sizing per-connection resource use needs
  it: one goroutine blocked in a read plus one 4 KiB `bufio.Reader` per dialled
  connection. At tens to low hundreds of peers that is a few hundred KiB. At tens
  of thousands it would be the wrong design, and the fix is gnet's `Enroll`;
  `DialWS` returns a `*WSConn` either way, so the signature survives that change.

#### Security

- **A dialled connection does not join the server's `WSHub`.** The hub is the
  registry of connections this server accepted, and `Broadcast` walks it — an
  outbound connection in there would be sent server-side traffic and counted
  among this server's own clients.

- **Reserved handshake headers cannot be overridden.** `Host`, `Upgrade`,
  `Connection`, `Sec-WebSocket-Key`, `-Version` and `-Protocol` are dropped from
  `Config.Header`; a caller-supplied `Sec-WebSocket-Key` would defeat the accept
  check that exists to catch a peer which is not a WebSocket endpoint. CR and LF
  are stripped from every header name and value, because a newline there is
  request splitting.

- **The handshake response is bounded** at 100 headers. A peer that never sends
  the terminating blank line would otherwise grow the header map until the
  deadline.

- **A frame's declared length is checked before allocating**, and a fragmented
  message's reassembled total is checked as well — the per-frame limit alone is
  the number an attacker does not control, since many small fragments reach the
  same total.

- **A peer selecting an unoffered subprotocol is refused**, rather than the
  connection continuing to speak a protocol this side never agreed to.

- **One deadline covers the handshake and is then cleared.** A P2P connection is
  idle for most of its life, so a lingering read deadline would close healthy
  peers; liveness is `Ping`'s job instead.

### `breeze-mcp` run by hand: a guide, and how to get the token

#### Fixed

- **`breeze-mcp --mode generator` printed nothing and blocked forever.** Correct for
  the transport — stdio waits for a client — and useless to a person: zero bytes on
  both streams is indistinguishable from a hang, a deadlock, or a binary that failed
  silently. The commonest first contact with the command was a command that looked
  broken.

  A terminal now gets a short block on stderr: that it is not interactive, that the
  silence is the server working, the mode and tool count it will serve, its scope and
  workspace, the editor config to point at it, and the one-line pipe that proves it
  answers.

- **A network server printed its token and left you to work out the rest.** The
  banner has always shown a generated token once, which is the security-correct
  behaviour and not the same thing as telling somebody what to do with it. A terminal
  now gets `export BREEZE_MCP_TOKEN=…`, the `Authorization: Bearer` header, the
  client config, and the `curl …/mcp/features` call that verifies a token without
  needing an MCP session.

#### Security

- **The guide is terminal-only, and that is the whole design.** An editor launches
  this as a subprocess with pipes; stdout is then the protocol stream, so one
  human-readable line there is one malformed MCP message to the peer — the guide
  would corrupt the session it was explaining. `interactiveStdin` gates both blocks
  on stdin being a character device, so a piped stdin behaves exactly as before:
  nothing on stderr, JSON-RPC only on stdout.

  A flag was the alternative and is worse: it would have to be discovered before it
  could help, and the person who needs this is the person who does not yet know the
  flags.

- **The stdio guide names no token.** stdio authenticates nothing — the process
  boundary is the trust boundary — so mentioning one would send an operator looking
  for a value that does not exist. It does not print `$BREEZE_MCP_TOKEN` either, even
  when set, since that value belongs to the other transport.

- **The network guide never reprints the token.** The banner shows a generated one
  exactly once and `TestBannerPrintsAGeneratedTokenExactlyOnce` holds that count; a
  second copy in a usage example would widen the window for a truncated log to keep
  it, for nothing. Every example reads the environment variable instead — also the
  form that keeps a token out of `ps` and `docker inspect`. A *supplied* token is not
  echoed at all, matching what the banner already does.

- **Unconfined is reported as a warning, not a row.** With `--allow-any-path`,
  `breeze_verify_project` will run `go test` in any directory it is handed. In a
  terminal that is the fact most worth seeing, so it is not printed as an ordinary
  line beside `mode` and `tools`.

- `interactiveStdin` returns false for anything it cannot positively identify as a
  terminal, including an `*os.File` that is a pipe. The two directions are
  asymmetric: a false negative costs a missing guide, a false positive writes text
  into somebody's protocol tooling.

### Auto-MCP example, and a bind that never bound

#### Fixed

- **`app.EnableMCP("127.0.0.1:2001")` never listened, and said nothing about it.**
  The address was handed to `gnetplus.Run`, which parses it as a URL and rejects one
  without a scheme — so every documented form of the call failed. It failed
  *inside the goroutine*, after `EnableMCP` had already returned `nil`, so the only
  evidence was one `log.Printf` line: no error to the caller, no failed startup,
  and an MCP endpoint that simply was not there. Every tagged route was silently
  unreachable.

  Found by writing `cmd/automcp-example`: the example used the address form the
  documentation shows, and nothing answered on the port.

  The fix is `mcpListenAddr`, which splits the two forms apart, because the two
  consumers want different ones and each rejects the other:

  - `gnetplus.Run` needs the scheme (`tcp://127.0.0.1:2001`).
  - `net.SplitHostPort` — which is how `mcp.StartInProcess` detects a port
    collision with Auto-MCP — rejects the scheme-qualified form for having too many
    colons. Recording that form would have made the collision check answer "no
    conflict" for every address that works, and two MCP servers would have shared a
    port with each answering some of the other's requests.

  So the plain `host:port` is recorded and reported, and the scheme is added only
  for the bind. An address that already carries a scheme passes through untouched: a
  caller naming a Unix socket means it, and a socket cannot collide with a TCP port.
  A malformed address is now returned as an error rather than logged, which is what
  `EnableMCP` already promises for configuration mistakes.

  `TestEnableMCPRecordsAnAddressTheConflictCheckCanRead` asserts the recorded form
  parses, so the two halves cannot drift apart again.

#### Added

- **`cmd/automcp-example`** — one order service, three routes, chosen so they can be
  compared: `POST /orders` tagged and open, `GET /orders/:id` tagged and behind JWT,
  `GET /internal/metrics` documented and deliberately untagged.

  The handler does real work — a generated id, a catalogue price the caller never
  sends, and `total_cents = unit_cents × quantity` — because a schema that matches
  the route proves nothing if the handler behind it is a stub.

  Four tests, each its own function so a failure names which guarantee broke:
  schema parity against the generated OpenAPI document (both directions, including
  field descriptions), a call whose result reflects logic that could not be echoed,
  an untagged route that is neither listed nor reachable by guessing, and auth
  enforcement asserted as a *comparison* against the router's own dispatch path
  rather than as a hardcoded 401.

  The last one is the interesting assertion: matching status *and body* is only
  possible if the same middleware ran. A separate MCP refusal path that happened to
  use the same status code would pass a naive test.

### `--log`: a running MCP server that says what it is doing

#### Added

- **`breeze-mcp --log`** writes one stderr line per tool call, refused call,
  unknown tool, panic, handshake and rejected request. Before this, a running
  server printed its banner and then nothing — so "did the agent call anything",
  "is a tool failing" and "is something probing the control port" had no answer
  short of a packet capture, on a port whose tools write files and start containers.

- **The refusal line is the one that did not exist anywhere.** A wrong token never
  reaches a tool, so no amount of dispatch-level logging could see it: a
  token-guessing run against the control port left no trace at all. The line carries
  the peer address, because a refusal nobody can attribute is a refusal nobody can
  act on.

- **`unknown` and `refused` are distinct kinds.** On the wire they are deliberately
  close — a refusal should not enumerate what a caller may not have. In a log the
  opposite is wanted: "the agent says the tool is missing" resolves either to a wrong
  `--mode` or a wrong `--scope`, and those have different fixes.

#### Security

- **Argument names are logged; values are not, at any verbosity.** `token` and
  `password` on the fleet and live tools, `service_token` on provisioning, `token`
  on simulate — credentials arrive as ordinary tool arguments, and stderr is what a
  container runtime captures and a supervisor ships elsewhere.

  Enforced structurally rather than by a redaction list: `mcp.Event` has no field
  that could hold a value. Every field is a constant declared in `internal/mcp`, a
  number, a tool name, or a list of argument names. A `Log(fmt.Sprintf(...))`
  interface would have made every future call site a place where a value could be
  interpolated by accident; this makes that a compile error.

  A redaction list was the alternative and is worse: it is wrong the moment somebody
  adds a field, and the failure is a secret in a log discovered later by whoever
  reads the log.

- **A rejected `Origin` is not logged**, though it is still echoed to the caller so
  an operator can see which string to allowlist. Logging it would let whoever is
  being refused choose what gets written into somebody else's log file.

- **A panic value is not logged.** It reaches the caller who asked for the tool; it
  is composed at the panic site and can hold a path, a captured output, or an
  argument. The line names the tool, which is what a log is for.

- **Off by default.** On stdio, stdout is the protocol stream — one human-readable
  line there is one malformed MCP message to the peer — and stderr belongs to
  whichever editor launched the process. Both are somebody else's channel.
  `TestAStdioServerWithoutLoggingWritesOnlyProtocol` asserts every byte of stdout is
  a JSON-RPC message.

- The formatter holds a mutex. The network transport serves each request on its own
  `net/http` goroutine, `io.Writer` promises nothing about concurrent use, and two
  interleaved `Fprintf` calls produce one corrupted line — which for a log being
  scraped is worse than no line, because it looks like data.

### Allocation Pass: Render and Event Dispatch

#### Performance

Every number below is from `benchstat` over 6–8 runs on the same machine, with the
benchmark that produced it named. The two benchmark files these needed — the root
package's and `dashboard/`'s — were new; the render path and the dashboard
middleware had no benchmarks at all, so the first task was making the cost
measurable rather than arguable. (Both are now `bench_test.go`; see *Repository
structure and code cleanliness* below.)

- **A full page render allocates 60 times instead of 118, and takes 10.5µs instead
  of 331µs.** (`BenchmarkZZRenderViewFull`: −49% allocs, −68% bytes, −96.8% time.
  Partial/SPA renders: −49% allocs, −77% bytes, −98.4% time.) Four separate
  things were being paid per request:

  - `breezeRuntime()` concatenated a `<script>` wrapper around the 20KB minified
    SPA bundle on **every full page load** — a 20KB allocation and copy to produce
    a string that differs only in which of two embedded constants it wraps. Both
    variants are now built at most once by `sync.OnceValue`.
    (`BenchmarkZZRuntimeString`: 9.5µs and 20KB → 3.5ns and zero.)

  - `collectTemplateSources` read the view file and globbed *and read every
    component file* on every render, then JSON-encoded the result — cache warm or
    not, production or dev. The finished `<script id="__breeze_tmpl__">` tag is now
    cached per view alongside the parsed template set, with the same devMode
    escape hatch. (`BenchmarkZZTemplateScriptCached` vs `…Script`: 1.2µs/9 allocs
    → 16.6ns/0.)

  - The injected block was built by concatenating four strings and then splicing
    that into the page, which copied the runtime once into `injection`, again into
    the buffer, and repeatedly as the buffer doubled to fit it. `execView` now
    computes the exact final length and appends each part once into a slice sized
    for it.

  - Template execution allocated a fresh `bytes.Buffer` per render and per
    `{{component}}` tag, growing each from zero. Those buffers are pooled
    (`renderBufPool`); the response body is still a fresh, exactly-sized slice,
    because gnet's async write path returns before the bytes reach the socket and
    a pooled body would be overwritten by the next render.

  `execView` now returns `[]byte` instead of writing into a caller-supplied
  buffer. It is unexported, and the exported surface — `RenderView`,
  `RenderComponent`, `RenderJSON`, `Router.View`, `Context.Render` — is unchanged.

- **Synchronous event dispatch allocates nothing.** (`BenchmarkEmit`: 3 allocs/168 B
  → 0/0 at every listener count; −52% time at one listener, −7% at 100, −2.3% at
  1000. `Recorder/disabled` −34%, `Metrics/disabled` −36%,
  `ContextMetadata/unused` −60%.) Two causes, both invisible without an escape
  analysis dump:

  - `emitCtx` passed the event to `b.finish` as an `any`, which boxes — and
    therefore allocates — for any payload wider than a pointer. Only the recorder
    and the observer read it, both are off by default, and both are already gated
    by an atomic flag. `payloadFor` checks those flags first and passes nil when
    nobody will look, so the dispatch no longer allocates a copy of the event to
    discard.

  - The middleware chain's closure captured `ran` and `stopped` by reference,
    which forced both onto the heap. Escape analysis is per-function, so the cost
    was paid on every dispatch merely because the closure existed in that
    function — including the overwhelmingly common case of no middleware at all.
    The closure moved to `runMiddlewareChain`, and the two variables are now
    ordinary stack locals in `emitCtx`.

  The middleware path kept its own necessary allocations and still improved
  (−20% allocs at one middleware, −11% at five) because it no longer boxes the
  payload either.

- **The dashboard's live-event queue no longer allocates when nobody is watching.**
  (`BenchmarkZZPushEventIdle`: 1 alloc/208 B → 0/0, −81% time.) `pushEvent` took
  `payload any`, so the caller boxed a `RequestRecord` — allocating, since it does
  not fit in a pointer word — *before* the function could check whether any
  WebSocket client was connected and drop it. It is now generic, so boxing happens
  at the append, on the path that actually keeps the value. This is on the
  slow-request path of every instrumented server, dashboard open or not.

#### Not changed, deliberately

- **`text/template` reflection dominates what is left of a render.** After the
  above, ~66% of remaining allocations in `BenchmarkZZRenderViewFull` are
  `reflect.Value.call` and friends inside `text/template`'s executor, reached
  through `map[string]any` page data. Removing that means not using
  `html/template`, which is a different framework, not an optimisation.

- **`SetHeader`'s map sizing.** `DefaultSecurityMiddleware` sets twelve headers
  into a map created with capacity 2, so it rehashes three times while filling.
  Raising the capacity to 8 was measured and produced no reliable improvement in
  bytes or allocations, and the timing runs were too noisy on this machine to
  claim anything — the whole benchmark is dominated by the fixture. Reverted
  rather than committed on a plausible-sounding argument.

- **`snapshotMessage` (25 allocs) and `flush` (`map[string]any` + `json.Marshal`).**
  Both run on the hub's own goroutine at 1Hz and 10Hz respectively, not on the
  request path. Pre-sizing them would trade clarity for allocations nobody is
  waiting on.

- **`EmitAsync` still allocates per listener** (one closure and one scheduled
  task each). That is what asynchronous means here; the Context is deliberately
  not pooled on that path because there is no point at which the last listener is
  known to have finished.

---

### Response headers set by middleware were discarded by the handler

`Context`'s three body methods — `JSON`, `WriteString`, `HTML` — assigned
`r.Headers = hdrsJSON`, one of three package-level shared maps, discarding whatever
was already on the response.

Every middleware that sets a response header does so **before** `ctx.Next()`, because
that is the only place it can: after `Next` returns, the handler has already written
the response. So `CORSMiddleware` and `SecurityMiddleware` computed up to eighteen
headers per request and the handler's `return ctx.JSON(...)` threw all of them away.

Nothing errored. `curl -i` showed a correct 200 with a correct body and no
`Access-Control-Allow-Origin`; a browser reported a CORS failure with no indication
that the server had computed the header and dropped it. Every `SecurityMiddleware`
header — CSP, HSTS, `X-Frame-Options` — was absent from every JSON response, which is
a live clickjacking and transport-security exposure rather than a missing hardening
nicety.

**Fixed** by routing all three through one `(*HTTPResponse).setContentType`, which
merges instead of assigning:

- `headersShared` is the discriminator, and it answers exactly the right question. It
  is true only when nothing has called `SetHeader`, so an untouched response still
  gets the shared map and its precomputed wire block — **the fast path is unchanged,
  at zero allocations and no map range at serialization time** — and only a response
  someone actually wrote a header to takes the merging branch.
- A handler's explicit `Content-Type` now wins, tracked by a new `ctypePinned` flag on
  the response rather than by looking for the key in the map. The map cannot answer
  that question: a body method leaves a `Content-Type` behind too, so
  `WriteString` then `JSON` on a middleware-touched response would find `text/plain`
  present, keep it, and send a JSON body labelled as text. Pinned means the caller
  chose it — `application/problem+json` from `ctx.JSON` is the case this makes
  possible — and unpinned means a previous body method's default, which is replaced.
- Any existing `Content-Type` is deleted before the new one is written, matched
  case-insensitively. The map is serialized verbatim, so a caller's `content-type` and
  a body method's `Content-Type` are two distinct keys to Go and both would be sent;
  RFC 9110 §5.3 lets a recipient treat that as malformed.
- `ServeStatic` pins its type too: it comes from the file extension, which is the most
  specific answer available.

Regression tests in `middlewares/header_preservation_test.go` drive a real chain
(middleware, then handler, in that order), which is the only way the bug was
observable — asserting `SetHeader` then `JSON` on a bare `Context` proves the
mechanism but not the thing that broke.

---

### Repository structure and code cleanliness

An audit of the repository against itself — structure, naming, dead code and
documentation drift — followed by fixing every finding. The audit is kept at
[`docs/repository-audit.md`](./docs/repository-audit.md) because its findings cite
paths and line numbers, so a future reader can check whether a rule is still earning
its place; the convention it produced is
[`docs/repository-structure.md`](./docs/repository-structure.md).

#### The finding that mattered most: the linter had never run

`.github/workflows/ci.yml` gated its lint step on
`hashFiles('.golangci.yml') != ''`, for a file that did not exist. The step had been
skipped on every run since it was added.

- **New `.golangci.yml`** (v2 format): `staticcheck` + `unused`, `-ST1000`, and no
  per-path exclusions at all — see the next section for the two it started with and
  why neither survived.
- **CI now runs golangci-lint unconditionally**, builds and vets the **nested kafka
  module** — previously invisible to all CI — and runs a Markdown link check.
- **New `internal/tools/linkcheck`**: fence- and code-span-aware, so Go generics like
  `Inspect[T](bus)` are not read as broken links. Exits non-zero on a broken one.

#### The linter configuration has no exclusions, and that is the point

Both exclusions this file originally shipped with are gone, replaced by fixes:

- **ST1012 on `events/errors.go`** — `events.Stop` now carries a `//lint:ignore` with
  its reason at the declaration. The name is deliberate: the value exists to be
  returned by a listener, so the call site reads `return events.Stop`, a statement
  about control flow in a position where `return events.ErrStop` would claim something
  failed. It is also exported API and documented under that name.
- **ST1005 on all of `internal/generator/`** — only one message actually tripped it,
  and it tripped on a trailing `."` that the sentence did not need. A blanket
  `text: ST1005` over a 40-file package would have suppressed every future instance
  too, which is the difference between an exception and a blind spot.

#### The MCP endpoint can now diagnose itself

`breeze_diagnose_service` reads the `diag` registry, so before this the endpoint
*answering the call* was the one subsystem missing from its own report.
`mcp.StartInProcess` now registers a probe under `mcp` — alongside `auto-mcp`, the
other MCP endpoint — reporting address, mode, tool counts and scope.

The three states it surfaces are the ones an agent cannot diagnose from outside,
because none of them produces an error anywhere:

- **A scope withheld a tool.** A client calling one gets the same `no such tool` as
  for a tool that does not exist. `reachable_tools` versus `tools`, plus
  `withheld_by_scope`, is the only place the two layers are visible at once — mode
  decides what is registered, scope decides what the credential reaches.
- **Generator mode in a container with no source tree.** It registers the full
  toolchain and every mutating tool fails at its first file operation. Nothing at
  startup knows whether the source is there, so nothing warns.
- **`AllowWorkspaceTools` on in production.** The process will `chdir` into and
  rewrite its own tree while serving requests.

Notes also fire for an unscoped token, `AllowedOrigins: ["*"]`, and a non-loopback
bind. The probe is registered by `StartInProcess` rather than from an `init`, for the
same reason the WebSocket hub's is: before the endpoint exists there is nothing to
report, and a probe answering "off" for a feature the application never asked for is a
row in every diagnostics read that no reader wants.

`mcp/diag_test.go` asserts it both ways — directly through `diag.Get`, and end to end
through a handshaken MCP session calling `breeze_diagnose_service`, which is the path
that would catch a break at any of the four joints between the probe and the agent.

#### Two real bugs, both invisible because of the above

- **`fleet/aggregator/blastradius.go`** — `ComputeBlastRadius` took a `Config`,
  normalised it with `withDefaults()`, and then read no field of it (SA4006). Every
  threshold is applied by `Incidents` before it calls here. The parameter is gone;
  the doc comment says why, because a normalisation that reads as if it mattered is
  worse than its absence.
- **`observability/observability_test.go`** — `TestDefaultCollectorIsStable`
  asserted `Default() != Default()`, identical expressions on both sides (SA4000), so
  it passed whether or not the singleton worked. It now binds both calls and adds a
  16-goroutine race check, which is the half that would actually catch a `Default()`
  built on a nil check instead of `sync.Once`.
#### Structure

- `cmd/main.go` → **`cmd/api-example/`**; `example_template/` →
  **`cmd/templates-example/`**; `events/events-app/` → **`cmd/events-example/`**. Every
  runnable example now lives under `cmd/`, one directory per example.
- `cmd/event-validator/` — a `package main` harness that ran 10 million emits and
  printed unconditional `PASS:` lines, never run by CI and never under `-race` —
  **replaced by `events/stress_test.go`**. Two tests now cover the global bus under
  registration churn and self-unsubscribe during concurrent dispatch, with the
  delivery count asserted rather than eyeballed.
- **`README.md` in each of the seven examples**: what it demonstrates, how to run it,
  what to look for. Package doc comments added to `cmd/events-example` and
  `cmd/templates-example`.
- **Seven new subsystem references**: [`binding.md`](./docs/binding.md),
  [`middlewares.md`](./docs/middlewares.md), [`diag.md`](./docs/diag.md),
  [`rpc.md`](./docs/rpc.md), [`scalar.md`](./docs/scalar.md),
  [`migrate.md`](./docs/migrate.md) and [`client.md`](./docs/client.md), plus
  [`docs/README.md`](./docs/README.md) as the index.
- **Benchmark files unified on `bench_test.go`.** The root package's three
  (`router_bench_test.go`, `zzperf_bench_test.go`, `zzrender_bench_test.go`) are now
  one file; `dashboard/` and `middlewares/` renamed theirs. The `Benchmark**ZZ**…`
  *function* names are unchanged — they are the identifiers every recorded baseline in
  this file is keyed to, and renaming them would make a `benchstat` comparison report
  "no benchmarks" rather than a regression. The two chain-composition tests that had
  been living in the router's benchmark file moved to `router_chain_test.go`.
- **13 committed build artifacts removed** from the index (`build.log`, `*.log`,
  `c_*.json`, and a file literally named `$($f.FullName)`), with `.gitignore` rules
  and a comment explaining why.
- **CodeQL** no longer excludes `example_template/**`, a path that no longer exists.
  An exclusion for a moved path is worse than none: it silently stops matching and
  nobody notices the coverage came back.
- `Dockerfile`, `docker-compose.yml` and `README.md` updated for the moved example
  target (`./cmd` → `./cmd/api-example`).

#### Duplication reconciled

Seven helpers existed in two or three copies each, and several had **diverged** —
the dangerous kind:

- **`humanBytes`** printed `KiB/MiB/GiB` in `internal/mcp` and `KB/MB/GB` in
  `middlewares` and `video`, while all three divided by 1024 and fed the same
  diagnostics page. Now one **`diag.HumanBytes`**, binary units, with a test at the
  boundaries the copies disagreed on. Each copy carried a comment explaining it could
  not be shared because the alternative was a forbidden import — each was right about
  the import and wrong about the conclusion: `diag` is the leaf all three already
  depend on.
- **`msOf`** truncated to microseconds in `events` and kept nanosecond noise in
  `workflow`, and both fed the same dashboard. Now one **`diag.Milliseconds`**.
- **`toSlug`** turned `HTTPServer` into `http_server` in the generator and
  `h_t_t_p_server` in `migrate`, and both named migration files. The `migrate` copy
  was **dead** — that package discovers and runs migrations, it does not write them —
  and is gone, with a note at its former site.
- **`firstLine`** truncated to 160 characters in `internal/mcp` and not at all in
  `scalar`. The MCP one is now **`bodyExcerpt`**, named for what it produces, and both
  doc comments state why they must not be interchanged.
- **`contains`** ×2 → `slices.Contains`. **`itoa`** ×2 → `strconv.Itoa`; the `oauth2`
  copy did not handle negatives and was correct only because its one call site cannot
  pass one.

#### Dead code

Fifteen unreachable symbols deleted, each with the comment that documented it:
`dashboard` `jsonStringField`, `currentMaxProcs`, `templatesDir`, `procPid`,
`requestsPerSec`; `fleet` `tags.recorder`; `internal/generator` `zeroLiteral`,
`blockMarkers` and four dead proto→Go type mappers; `(*changeSetStore).open`,
`(*portAllocator).inUse`, `(*mount).resolve`, `panickyObserver.calls`;
`migrate.nextVersion`. Also 3× S1021 in `binding/bind_test.go`.

#### Comments corrected

Six comments confidently described code that had been deleted. `dashboard/cpu.go`
documented a `runtime.NumGoroutine()`-based approximation for a function that reads
`/proc/self/stat`; `dashboard/collector.go` claimed a field was "updated by sampler"
when the sampler never touched it; `dashboard/middleware.go` cited "PHASE 1-9 of the
runtime audit", a document not in this repository, and now states the actual
mechanism — pooled request buffers, and a mis-attributed record rather than a crash.

#### Refactors, zero behavioural change

The bar for this section was that no test's expected output changed. If one had, the
refactor changed behaviour and would have been reverted.

- **`dashboard.registerRoutes`** (196 lines) split into `registerAuthRoutes`,
  `registerPageRoutes` and `registerAPIRoutes`. Split by *dependency*, not length:
  the view routes need the extracted template directory and cannot be registered
  without it, the API routes need neither, and the WebSocket route needs the `*Breeze`
  rather than the `*Router`. That is what makes the template-extraction failure branch
  obviously correct — the JSON API stays up when templates cannot be written.
- **`dashboard.jsonError`** replaces six hand-rolled
  `ctx.JSON(map[string]string{"error": …})` sites. Modelled on
  `aggregator.writeJSON`, and deliberately single-key: the sites that add a second
  field — the unreachable aggregator's URL, the list of registered subsystems — build
  their own map rather than widening this one for the exception.
- Receiver naming: `*Breeze` `b`→`s` across the ten methods in
  `websocket_engine.go` (21 methods already used `s`); `*route` `rt`→`r` in
  `router.go` (six already used `r`).
- `breeze.go:OnTraffic` and `video/handler.go:serve` are **left long** — measured hot
  paths where splitting risks the inlining and allocation behaviour the numbers in
  this file verify. Recorded in `repository-structure.md`'s deviation list rather than
  left for someone to rediscover and "fix".

#### Corrections to this file and the README

- `README.md`: `21`→`23` features (verified against `breeze add --list`), a dead ToC
  anchor removed, two `###` siblings un-nested from under the WebSocket section, four
  bare `docs/mcp-walkthrough.md` mentions turned into links, a pointer to
  `docs/README.md`, the deprecated `NewWorkerPool` in the quick-start replaced with
  `NewEventLoopWorkerPool`, and a new **Importable packages** table — `binding`,
  `client`, `scalar`, `migrate`, `rpc`, `observability`, `fleet`, `dashboard` and
  `mcp` appeared **zero times** in it before.
- `cmd/templates-example/main.go` was the last caller of the deprecated
  `breeze.NewWorkerPool` outside `workerpool.go`.
- This file: six concurrent `## [Unreleased]` sections consolidated under one heading,
  `## Bug Fixes` demoted to `###` under v1.3.1 where it belongs, the `## [v.1.4.1]`
  typo fixed, and `## File Inventory` deleted — it described a zip-distribution layout
  ("Replace your entire `breeze/` directory") and listed files as "ORIGINAL
  (unchanged)" that had changed many times since.

### Security Hardening

#### Security

- **MCP filesystem tools are confined to a workspace.** Every tool that takes a
  path — `breeze_new`, `breeze_add`, `breeze_generate`, `breeze_verify_project`,
  `breeze_run_benchmarks`, `breeze_check_idioms`, the planning tools, the change-set
  tools, the knowledge tools — resolved it with `filepath.Abs` and used it. So
  `{"path": "/etc"}` and `{"path": "C:\\Users\\someone\\else"}` were honoured.

  Two of those do not merely read. `breeze_verify_project` and
  `breeze_run_benchmarks` run `go test` in the directory they are given, and
  `go test` compiles and executes what it finds. An agent that could name any path
  could therefore run any code already on the host, under the server's identity, and
  read its stdout back as a tool result. No injection was needed — the feature did
  it on request.

  The default is now the working directory. `--workspace` takes one or more roots
  and `--allow-any-path` removes the confinement; they are mutually exclusive,
  because "confine to these roots, and also to nothing" is not a statement. The
  startup banner reports which is in force either way, with a warning line when it
  is off.

  The check is centralised rather than per call site. `resolvePath` in
  `internal/mcp/confine.go` is the only way any tool obtains a usable path, so a new
  tool cannot be added without it — a per-site list would have to stay complete, and
  the failure mode of an incomplete list is silent: the tool that was missed works
  exactly as before.

  That failure mode was not hypothetical. `breeze_explain_project`,
  `breeze_suggest_next_steps` and `breeze_diff_config` share a read path that chdirs
  into the directory it is given and reads `go.mod`, the features file, the route
  registry and `models/`, and it was still unconfined after every other tool was
  fixed. `breeze_diff_config` was the worse of the two shapes: it returned
  `"valid": true` with an empty change list and put the refusal in a note, so an
  agent reading the structured result would have concluded the comparison succeeded.
  The confinement now lives in `inProject` — the function that performs the chdir —
  so a future reader of a project cannot reach the filesystem without it. A test
  drives all 16 path-taking tools against an out-of-workspace path and asserts that
  each is refused *because of the workspace*, and a second test reads every tool's
  own JSON Schema to catch a new path argument that was never added to the first
  test's list.

  Both the roots and the candidate are symlink-resolved before comparison. A prefix
  test is not a containment test — a symlink inside the workspace pointing at `/`
  passes one trivially, and that is the standard way out of a directory jail. A
  Windows directory *junction* is refused by name rather than resolved:
  `filepath.EvalSymlinks` returns a junction's own path and reports success, so
  where it points cannot be established, and a path whose containment cannot be
  established is refused rather than assumed. A path that does not exist yet is
  allowed — that is what `breeze_new` is given — by resolving its nearest existing
  ancestor, which is where the new entry will actually land.

- **Generator path flags no longer escape the project.** `breeze_generate` forwards
  its `flags` object to the selected generator's `FlagSet` verbatim — deliberately,
  so `internal/generator` stays the authority on which flags each kind accepts. That
  also meant `{"flags": {"dir": "../../../../etc"}}` reached `--dir` and the
  generator wrote there. The workspace confines the directory a generator runs *in*;
  only the generator can confine what it then does with a path.

  `validatePathFlag` now guards `--dir` on `generate model` and `makemigration`,
  `--root` on `static` and `video`, `--dir` on `i18n`,
  `--views`/`--components`/`--layout` on `templates`, and `--file` on
  `breeze routes`. Absolute paths are refused outright rather than
  resolved-and-compared: one that happens to point inside the project is a value
  nobody types, so accepting it would add a second shape to validate for no benefit.

  A test derives the list of path-like flags from the feature registry rather than
  trusting one, so a new feature with a `--root` cannot inherit the hole silently.

  A second test covers the `breeze generate` kinds, which are a separate registry
  with their own `FlagSet`s — and it found `generate view --views` still unguarded
  after every feature flag was fixed. That one wrote its HTML template wherever it
  was pointed *and* embedded the path in the generated `router.View` call, so the
  running application would then have read templates from outside the project too.

- **No MCP tool can construct a shell command.** Every `exec.Command` in
  `internal/mcp` and `internal/generator` already passed an argument array, so no
  shell splits a caller-supplied value and `; rm -rf /` as a service name reaches
  Docker as one literal argument it rejects. That was true by inspection; it is now
  true by test. `TestNoToolStartsAShell` parses both packages and fails on an exec
  whose program is a shell, or which passes `-c` or `/c` anywhere.

  The property is worth pinning because its loss is not local. One
  `exec.Command("sh", "-c", ...)` written for a pipeline makes every identifier check
  in `docker_names.go` irrelevant at once, since those values were only ever safe as
  argv elements.

- **Provisioning cannot ask for host access, and cannot emit it either.** The
  orchestrator never granted a container a bind mount, `--privileged`, host
  networking or a shared namespace — there was no field for it. But the property held
  by absence, which is the weakest way for a security property to hold: a field added
  later, or a flag appended to `runContainer` for a plausible reason, would have
  granted host access with nothing objecting.

  Both directions are now closed. `dockerOptions` decodes with
  `DisallowUnknownFields`, so `{"docker": {"privileged": true}}` is refused with a
  message saying no such capability exists rather than being silently dropped — a
  dropped option looks to the caller like an honoured one, and leaves the audit
  question "can a tool request a privileged container" with the unsatisfying answer
  "it can ask, it just does not get one". And `dockerClient.exec` is now the single
  door every docker invocation passes through, checking the complete argv against the
  host-access flags: mounts, `--privileged`, `--cap-add`, `--device`,
  `--security-opt`, `--network`/`--pid`/`--ipc`/`--uts`, `--entrypoint`, `--user`,
  `--restart`, `--pull`. A test reads this package's source and fails on any call to
  the underlying runner that bypasses it.

  The strictness pays for itself outside security too: `wait_seconds` misspelled
  `wait_second` was previously ignored, so provisioning waited thirty seconds for an
  application the caller had explicitly told it not to wait for.

- **A provisioned container confines its own control plane.** `--workspace` confines
  the orchestrator and says nothing about the second `breeze-mcp` that provisioning
  starts *inside* each container — which runs in generator mode with the same tool
  set, in a filesystem holding `/etc`, `/usr`, the Go toolchain, and a Docker socket
  if one was mounted. The generated entrypoint now passes
  `--workspace /workspace`, the directory the project is copied into, and a test
  pins the flag and both Dockerfile variants' `WORKDIR` to the same constant so they
  cannot drift into a server confined to a directory the project is not in.

  The entrypoint also stopped word-splitting its own arguments. It built a
  `MCP_ARGS` string and expanded it unquoted, so a `BREEZE_MCP_SCOPE` of
  `runtime --allow-any-path` would have become two arguments and started that control
  plane unconfined. It now builds a positional list and invokes `breeze-mcp "$@"`.

- **Every filesystem call in `internal/mcp` is pinned to `resolvePath`.** Driving the
  16 path-taking tools proves those tools are confined; it cannot prove the absence of
  a seventeenth route to the filesystem, since a tool reading a path it derived rather
  than received would pass by not being in the list.
  `TestNoToolReachesTheFilesystemOutsideResolvePath` reads the package's own source
  and requires every `os.ReadFile`/`WriteFile`/`MkdirAll`/`Chdir`-family call to be in
  a function that either resolves the path itself or is named in an explicit list of
  functions whose caller already did — each with a written reason. The list is the
  audit; adding to it is a deliberate act rather than an omission.

- **Docker provisioning identifiers are validated against argument smuggling and
  registry redirection.** Nothing here was shell injection — `runDockerCommand`
  builds an argument array — but two other things were possible. A value beginning
  with `-` is read by Docker as a flag, so `--privileged` as a `container_name`
  landed in `docker run -d --name --privileged <image>` and Docker's parser took it
  as the flag it looks like: host-level capabilities, from a package that never
  offered a privileged option. And an `image_tag` naming a registry host
  (`evil.example/x`) combined with `skip_build` made the orchestrator pull and run an
  attacker's image on this host.

  `validateDockerOptions` is one function covering all four fields, so a third
  provisioning entry point cannot validate three of them. `docker.env` additionally
  refuses `BREEZE_MCP_SCOPE`, which the provisioned entrypoint honours and which
  therefore decides the new container's capability set — the orchestrator's decision
  rather than the request's, and the same reason `BREEZE_MCP_TOKEN` is already
  dropped in `prepare`.

- **`breeze_run_benchmarks` bounds what a benchmark request can ask for.** The
  `filter` reached `go test` as an argv element, so `-exec=/bin/sh` was read as Go's
  own flag — and `-exec` replaces the program that runs the compiled test binary.
  That is arbitrary execution with no shell anywhere in the path. A leading dash is
  now refused, with a message that names `-exec` rather than a character class.

  `benchtime` is bounded at 5 minutes and 100,000,000 iterations. `-benchtime 100h`
  is a request for a run that cannot finish inside the 10-minute benchmark timeout,
  so the effect was ten minutes of pinned CPU per call, repeatable — a denial of
  service on the host rather than a measurement. The duration limit is half the
  timeout so one maximal benchmark still leaves room for the rest of the suite, and a
  test asserts that relationship instead of leaving it in a comment.

- **Change sets are bounded.** `breeze_begin_change_set` has no required arguments —
  `project_path` defaults to the working directory — and each call copies the project
  into a temporary directory held until commit or discard, with nothing expiring it.
  That made a full project copy per call the cheapest denial of service in the
  package. At most 32 sets may be open and one set may hold at most 100 staged calls;
  both are checked before the expensive part, so a refusal prevents the copy rather
  than cleaning up after it.

- **`provision_fleet` bounds its services list.** Each entry is a generated project,
  a `docker build` with a 15-minute timeout, three or four allocated ports and a
  running container, provisioned sequentially. The limit is 12 — above any fleet this
  repository's own examples describe — and it is checked before the first port is
  allocated, so a rejected request has not already built anything.

- **The dashboard's API Explorer can no longer be used to fetch arbitrary URLs.**
  `POST /dashboard/api/api-explorer` took a URL and the *server* fetched it: a
  relative path was resolved against the request's `Host` header, and an absolute
  URL was passed through untouched.

  A request the server makes is not a request the caller could have made — it
  comes from inside the deployment, so it reached what the deployment reaches:
  `http://169.254.169.254/latest/meta-data/iam/security-credentials/` (cloud role
  credentials), `http://postgres:5432` and any other name that resolves only
  inside the cluster, and every port on the host including admin interfaces bound
  to loopback precisely because loopback was assumed unreachable. The response
  body came back verbatim in the JSON, so this was a read primitive rather than a
  blind one. The dashboard's own auth does not gate it: that auth is a no-op when
  `Username` or `Password` is empty, which is exactly what
  `breeze add dashboard --no-auth` generates.

  The target is now constructed rather than accepted. It is always `127.0.0.1` on
  the port the application is listening on; the caller's URL contributes only a
  path and query. An absolute URL is still accepted so the snippet panel's output
  can be pasted back, but by comparison — the host must be a loopback spelling and
  the port must be ours, and the request is rebuilt locally regardless, so no
  caller-supplied authority survives into the dial.

  This is a whitelist because a blacklist cannot work here: a hostname the
  attacker controls can resolve anywhere, and can resolve differently on the
  second lookup than the first, so checking the name is not checking the
  destination. Redirects are no longer followed either — a route on the service
  that reflects a parameter into a `Location` would otherwise reopen the hole
  through the front door. The redirect response is returned as-is, which is also
  what someone debugging a redirect wanted to see.

- **`middleware.JWTAuthMiddleware` refuses an empty `AccessSecret`**, and refuses
  `EnableRefreshToken` with no `RefreshSecret`.

  An empty string is a valid HMAC key. A middleware constructed without a secret
  did not reject every token, which is the intuitive reading and what the
  generated code used to claim — it *accepted* every token an attacker signed with
  `""`, carrying whatever claims they chose. `RequiredRoles: []string{"admin"}`
  was bypassable by anyone, because the key was public knowledge. Nothing in the
  request or the logs looked wrong.

  It panics at construction rather than returning an error or failing closed per
  request. A constructor's error is the kind that gets assigned to `_` in a setup
  function, and refusing every request turns a misconfiguration into an
  unexplained outage. This fails at startup, in the developer's terminal, naming
  the field — the same choice `oauth2`'s `mustNormalize` makes for the same
  reason. A test signs a token with `""` against the framework's own JWT library
  to demonstrate the forgery the refusal prevents.

- **`breeze add jwt` now exits when its secret variable is unset** instead of
  logging a warning and serving. The generated `setupJwt` called
  `log.Println("warning: … will reject every token")`, which was both wrong about
  the behaviour and too quiet about the consequence.

- **The `jwt` diagnostic probe reports how verification is configured, and no key
  material.** Algorithm, secret *lengths*, context key, required roles and which
  hooks are custom. It holds a copied `jwtFacts` value rather than a pointer to
  `JWTOptions`, so there is no path from a report back to a secret — this probe's
  output is served by `GET /dashboard/api/diagnostics`, whose auth may be a no-op.

  A secret under 32 bytes is reported as `degraded`, not as a note. HS256 with a
  key shorter than its hash output (RFC 7518 §3.2) is recoverable offline from a
  single captured token — no interaction with the service, no rate limit, no log
  entry — and a recovered key mints tokens with any claims. That is the same end
  state as the empty secret the constructor now refuses, a few CPU-hours later.

#### Added

- `breeze-mcp --workspace <dirs>` and `--allow-any-path`, also accepted by
  `breeze start mcp-server`. `--workspace` takes a comma-separated list of roots.
  They are mutually exclusive, the default is confine-to-CWD, and the startup banner
  states which applies.

- `Breeze.ListenPort()` reports the port passed to `Run`, or 0 before it is
  called. A subsystem can be handed the application without being handed its
  bootstrap; the API Explorer needed the real listener address, because deriving
  it from the `Host` header would have meant a caller-supplied header decided
  where the server connected — the same hole in a different field.

---

### Route Descriptions Reach Agents

#### Changed

- **A route's documentation now reaches the dashboard and the MCP tools, not just
  the OpenAPI document.** `Title`, `Description` and `Tags` from a `scalar.Doc`
  wrapper were only ever read by `scalar.Generate()`. Every other consumer — the
  Routes page, the API Explorer, `breeze_inspect_routes` — showed a method and a
  pattern, so the sentence the developer wrote about what an endpoint does was
  invisible to the two audiences most in need of it.

  `dashboard.RouteStat` gains `Summary`, `Description`, `Tags` and `Documented`,
  joined against the Scalar registry at read time by `describeRoute`. The join is
  deliberately not done at registration: copying summaries into the route
  accumulator would put documentation in a hot-path struct and freeze a route's
  description at its first request.

- **The API Explorer fills the input schemas it already declared.** `Summary` and
  `Tags` were declared on `APIExplorerRoute` and never populated; `explorerInputs`
  now derives body, query, param and header groups from the route's `RouteDoc`,
  with field types and per-field descriptions from `description:"…"` struct tags.
  The pattern-derived fallback is retained for undocumented routes, since a bare
  `:id` typed as string is still better than nothing.

- **`documented` is reported even when false.** A route absent from the Scalar
  registry is also absent from the generated OpenAPI document — so it is invisible
  to every client generator and every agent reading the spec. The dashboard and
  `breeze_inspect_routes` are in a position to say so and nothing else is, so the
  field is always sent and the MCP routes report carries a note explaining the
  consequence.

---

### Handler Error Returns

#### Breaking

- `breeze.HandlerFunc` is now `func(*Context) error`. Every handler and every
  middleware — including ones written against earlier versions — must return an
  error, and `ctx.Next()` now returns the error the rest of the chain produced.

  Before, a handler that failed had nowhere to say so. It wrote a status itself,
  or it logged and returned, and nothing above it could tell the difference
  between a request that succeeded and one that gave up. There was no single
  place to add error reporting, because there was no single thing being
  reported.

  **Migrating a handler.** Add the return type; return `nil` where it used to
  fall off the end, or return the body call directly:

  ```go
  // before
  router.Handle(breeze.GET, "/orders/:id", func(ctx *breeze.Context) {
      ctx.JSON(order)
  })

  // after
  router.Handle(breeze.GET, "/orders/:id", func(ctx *breeze.Context) error {
      return ctx.JSON(order)
  })
  ```

  **Migrating a middleware.** Propagate `ctx.Next()`. A middleware that
  discards it turns every downstream failure into a silent success:

  ```go
  // before
  func mw(ctx *breeze.Context) {
      ctx.Next()
  }

  // after
  func mw(ctx *breeze.Context) error {
      return ctx.Next()
  }
  ```

  A middleware with work to do after the handler holds the error and returns it
  once its own instrumentation has run, so a failing request is still logged or
  traced:

  ```go
  func mw(ctx *breeze.Context) error {
      start := time.Now()
      err := ctx.Next()
      record(time.Since(start)) // still runs when the request failed
      return err
  }
  ```

  A middleware that refuses a request writes its own response and returns
  `nil` — the refusal *is* the answer, so there is nothing for the error handler
  to do. Use `ctx.Abort()` as before to stop the chain.

- `Context.WriteString`, `Context.JSON`, `Context.HTML` and `Context.Render`
  now return an error, and `TemplateEngine.RenderView`/`RenderComponent` do
  too. The bodies they wrote before are still written, so ignoring the return
  leaves existing behaviour unchanged; propagating it gets the cause into the
  log instead of only into one user's browser.

#### Added

- `Breeze.ErrorHandler` — one hook, called once per failed request, that turns a
  returned error into a response. Leave it nil for the framework default.
- `breeze.HTTPError` with `NewHTTPError(status, message)` and
  `WrapHTTPError(status, message, err)`. This is how a handler says *404* rather
  than *something went wrong*: the framework cannot infer a status from an
  arbitrary error value, and guessing would turn a deliberate 404 into a 500 or
  the reverse. `Message` is sent to the client; the wrapped cause is logged,
  visible to `errors.Is`/`errors.As`, and never transmitted.
- The default error handler writes RFC 9457 problem+json, matching the shape
  `Bind` already produces so a client needs one error parser rather than two. A
  `*binding.ValidationError` keeps its field-level 422 — so the common
  `if err := ctx.Bind(&in); err != nil { return err }` does not downgrade into a
  generic 500 — an `*HTTPError` produces its own status, and anything else is
  logged to stderr and answered with a generic 500. An arbitrary error's text
  routinely names hosts, credentials and query fragments, so it is not sent to a
  remote caller unless the application chooses to.
- An error always produces a response. A custom `ErrorHandler` that writes
  nothing is corrected to a 500 rather than trusted, because the alternative is
  a connection that receives nothing at all.

#### Changed

- Auto-MCP tool results now carry `handler_error` when the route's chain
  returned an error, and the error is resolved to a response before the result
  is built — so an MCP tool call and an HTTP request to the same failing route
  report the same status and the same body.
- `Router.View`, `Router.Fragment` and `Router.EnableReRender` propagate render
  errors instead of discarding them. A template that fails to parse is a
  deployment fault, and it now reaches the operator's log.
- `breeze generate handler|middleware|resource` and both `breeze new` templates
  emit the new signature.

---

### Subsystem Diagnostics

#### Added

- **`diag` — a diagnostic registry every subsystem reports into.** One call now
  answers "what is every part of this process actually doing": `GET
  /dashboard/api/diagnostics`, or the `breeze_diagnose_service` MCP tool.

  Before this, a fact a subsystem knew was reachable only by holding a typed
  handle to that subsystem. The event bus knew its listener counts, the fleet
  tracer knew how many spans it had dropped, the template engine knew whether it
  was re-parsing on every render — and a diagnostic tool would have had to be
  handed every handle the application constructed. Nothing had the whole picture,
  so nothing could report it. An agent asking "why are my responses not
  compressed" had no way to find out that the middleware was never installed.

  Probes are registered for: events, observability, workflow, video (per mount,
  and per prefix as `video:<prefix>`), docs/scalar, router, workerpool, auto-mcp,
  websocket, templates, i18n, static, jsonrpc, migrate, oauth2, compression,
  etag, ratelimit, cors, security, jwt, locale, logging, recovery, fleet
  (including the no-op tracer, whose report is the answer to "why are there no
  traces"), and the dashboard itself.

  A test asserts the completeness both ways: every `breeze add` feature has a
  probe, and every probe's name is either a feature or a listed framework
  subsystem. `tuning` is the one exemption — it is two application setters, and
  both are reported inside the router probe's detail.

- **`diag` is a zero-dependency leaf package**, importable from any layer, so an
  application's own subsystems can join the same registry:

  ```go
  diag.Register("billing", func() diag.Report {
      if !gateway.Configured() {
          return diag.Off("no payment gateway is configured; call billing.Configure(key)")
      }
      return diag.OK(fmt.Sprintf("%d charge(s) settled", settled.Load()), nil)
  })
  ```

  It has to be a leaf. The import graph is `breeze → binding, rpc, scalar,
  internal/mcp`; `dashboard → breeze, events, observability, video`; `fleet →
  dashboard`; `workflow → events, observability`. A registry in the root package
  would be unusable by events, workflow, observability or scalar, and one in
  `dashboard` would be unusable by nearly everything.

- **Four statuses, not a boolean.** `off` means not installed, or installed and
  deliberately disabled — and it is not a fault. Collapsing it into "unhealthy"
  is what makes a dashboard lie: "installed and idle", "installed and unhappy"
  and "never wired up" are three different answers wanting three different next
  actions. Every `off` summary names the call that would turn it on. `unknown` is
  reserved for a probe that could not answer, which includes one that panicked —
  contained per probe, so one broken subsystem cannot hide the reports that would
  explain it.

- **`breeze_diagnose_service`** — the 40th MCP tool. It reads the whole registry,
  sorts degraded first (then unknown, then ok, then off — the order someone
  debugging reads in), summarises the statuses, and carries every subsystem's
  notes through verbatim. Optional `subsystem` reads one probe instead of running
  them all; optional `status` filters the list. Classified as `runtime`, so an
  existing `--scope runtime` token reaches it with no change, and served by the
  in-process endpoint.

#### Performance

- **Nothing is added to a request path.** Probes run only when someone reads
  them. Registration is one slice append per subsystem at startup, so a process
  that never reads its diagnostics pays one pointer per registered subsystem and
  not one instruction per request. The registry itself is copy-on-write behind an
  `atomic.Pointer`, so reading contends with nothing — including with another
  reader on a process that is already in trouble.

- **The counted facts are gated.** A few numbers cannot be recovered after the
  fact and must be counted as they happen: compression ratios, ETag hit rates,
  rate-limit rejections, static-file hits. Those go through `diag.Counter`, which
  reads one process-wide `atomic.Bool` before touching anything. With counting off
  the cost is a load of a global that is written approximately never — it sits in
  every core's cache in shared state, generates no coherence traffic, and the
  branch predicts perfectly. Unlike the increment it protects, it does not get
  worse as cores are added.

  Counting is off by default. `dashboard.Install` and `mcp.StartInProcess` enable
  it, since a process with either has already accepted per-request
  instrumentation; `diag.EnableCounters()` turns it on at runtime with no restart,
  and the reports then cover the window from that moment rather than pretending to
  cover the process's life.

  Unconditional atomics are used only where the unit of work already does I/O —
  workflow execution and step, video responses, JSON-RPC unknown-method calls,
  recovered panics, and the OAuth2 flow counters. In each of those the atomic is
  unmeasurable beside a file read or a round trip to a third party, and the number
  is one that must be trustworthy on a process that never enabled counting.

- **A zero is never ambiguous.** Every counter-backed report carries `counting`,
  so "nothing happened" cannot be read as "nothing was measured". Reports whose
  numbers are exact regardless — recovered panics, unknown JSON-RPC methods,
  OAuth2 logins — say so explicitly.

#### Changed

- `Router.ServeStatic` records its prefix and root for the `static` probe. A
  wildcard route gives no way to recover the directory behind it, and "which
  directory is this serving from" is the whole question when a static mount 404s
  for a file the developer can see on disk. The probe also reports the resolved
  absolute path and whether the directory exists — a missing root answers 404 for
  every request under its prefix with no error at startup.
- `middleware.RecoveryMiddleware` counts recovered panics and keeps the most
  recent value. A recovered panic returns a bare 500 and prints a stack trace to
  stdout; the middleware doing its job is precisely why nothing else in the
  process reports it.
- `rpc.NewServer` registers a probe reporting the method table. A JSON-RPC
  listener has no routes and its calls do not reach the dashboard, so a server
  whose methods were registered on a different `Registry` answers `-32601` to
  everything and looks like a client bug from the client's side. An empty method
  table is reported as degraded.
- `migrate.Runner.Up`, `Down` and `Status` record their outcome, and the probe
  reports it. A failed migration at startup leaves a process running and serving
  against a half-applied schema; `breeze migrate` prints to a terminal that is
  gone by the time anyone asks. The probe deliberately does not query — answering
  "how many are pending" needs a round trip, and a probe that queries hangs when
  the database is the problem, which is when the endpoint gets read.
- `oauth2` counts logins started against callbacks completed, per provider, and
  reports each provider's resolved redirect URL. Logins started with zero
  callbacks is the signature of every redirect-URL mismatch there is, and from
  inside the process nothing else looks like it: the login handler ran correctly,
  the browser left, and nothing came back.
- `mcp.StartInProcess` calls `diag.EnableCounters()`, so an embedded endpoint gets
  counted diagnostics without the dashboard — which is the normal shape for an
  app-runtime embed.

---

### Native Fleet Tracing

#### Fleet

- Added W3C Trace Context parsing/formatting, bounded baggage and custom span
  tags, root-only fixed-rate sampling, and lightweight always-sample-errors.
- Added non-blocking per-service tracers with bounded drop-oldest buffers,
  asynchronous batch export, heartbeats, timeout/retry discipline, and disabled
  zero-overhead fast paths.
- Added HTTP and in-process events transports plus isolated gnet/WebSocket
  compatibility adapters without adding a mandatory dependency; gRPC is
  explicitly planned rather than partially advertised.
- Added a standalone bounded in-memory Fleet Aggregator with authenticated span
  and heartbeat ingestion, service registry, TTL eviction, orphan/skew-aware
  trace assembly, topology percentiles, deterministic root-cause summaries,
  blast radius, and a multiplexed event stream.
- Added asynchronous live OpenAPI contract validation with bounded deduped
  violations and source-side sensitive-payload redaction.
- Added `go run ./cmd/fleet-aggregator` and the full Fleet guide at
  `docs/fleet-tracing.md`.

#### Dashboard

- Added capability-gated Fleet View as the 15th page. An empty
  `FleetAggregatorURL` keeps the nav and capability hidden; a configured but
  unreachable aggregator produces an explicit degraded state without affecting
  any existing dashboard API.
- Added server-side Fleet API proxying so aggregator credentials stay out of the
  browser, plus trace filtering support on dashboard logs.

#### JSON-RPC 2.0 (`rpc/`)

- Added a full JSON-RPC 2.0 implementation as a **peer protocol on gnet**, not a
  route on the HTTP router. It sits on the same event-loop primitives the HTTP
  layer uses, so it does not go through `net/http` and adds no reflection to the
  dispatch path.
- Covers single requests, notifications, batches, the five standard error codes
  (-32700, -32600, -32601, -32602, -32603) and the reserved
  application-defined range, with exact `id` echo including large-integer
  precision.
- Handlers register as `reg.Register(method, handler)`, mirroring how HTTP routes
  are registered, and compose middleware the same way. `RegisterBlocking` moves a
  method off the event loop for handlers that block.
- Frames JSON values off the raw byte stream, so pipelined, packed and
  split-across-reads messages all decode; a message cap closes runaway
  connections instead of buffering without bound.
- Added a stdio transport (`rpc.NewStdioServer`, `rpc.NewStdioServerOS`) over the
  same dispatcher, for peers that speak JSON-RPC over a pipe rather than a
  socket.

##### Benchmarks

Measured on a 12-core Windows box, `-benchtime=300ms`. Short runs, so treat
these as the right order of magnitude rather than settled figures:

| Benchmark | ns/op | B/op | allocs/op |
|---|---|---|---|
| `RegistryLookup` | **38.2** | **0** | **0** |
| `AppendErrorResponse` | 64.3 | **0** | **0** |
| `AppendResponse` | 114.2 | 2 | 1 |
| `NextValue` (framing only) | 144.4 | **0** | **0** |
| `HandleNotification` | 327.5 | 160 | 4 |
| `HandleSingleNoParams` | 477.7 | 216 | 7 |
| `HandleSingle` | 1331 | 329 | 15 |
| `OnTrafficSingle` (full event-loop path) | 2391 | 321 | 14 |
| `StdioSingle` | 1396 | 248 | 8 |

Batch dispatch is linear in N, which is the property worth pinning — a batch
should not degrade superlinearly:

| Batch size | ns/op | ns per request | allocs/op |
|---|---|---|---|
| N=1 | 1462 | 1462 | 20 |
| N=10 | 10,956 | 1096 | 164 |
| N=100 | 104,967 | 1050 | 1604 |
| N=1000 | 1,491,056 | 1491 | 16,010 |

The three pieces that are hot on every message — framing, method lookup, and
error serialisation — are all allocation-free. The remaining allocations are in
`github.com/nelthaarion/go-json-plus` unmarshalling of params and the result value, which is where the
next round of tightening belongs if the numbers ever justify it. Nothing has been
optimised speculatively beyond that point.

#### MCP server (`cmd/breeze-mcp`, `internal/mcp`)

- Added a Model Context Protocol server exposing Breeze's own tooling to an MCP
  client over stdio. It is built on the `rpc` dispatcher above rather than a
  second JSON-RPC implementation.
- Implements `initialize`, `notifications/initialized`, `tools/list` and
  `tools/call`, with five tools in this initial version: `breeze_new`,
  `breeze_generate`, `breeze_add`, `breeze_features` and `breeze_routes`. Each
  one calls the real generator rather than reimplementing it, so a tool call and
  the equivalent CLI invocation produce the same files.
- Generator progress is captured rather than written through, because stdout is
  the protocol stream on this transport and printed output would corrupt it.
  Diagnostics go to stderr.

#### MCP network transport and fleet provisioning

- Added MCP Streamable HTTP alongside stdio: `breeze-mcp --port 2000` serves the
  same registry, the same schemas and the same dispatcher over HTTP. No-flag
  behaviour is unchanged and covered by a regression test that asserts stdout
  carries nothing but JSON-RPC and stderr nothing at all.
- One process serves one transport, deliberately. The generators chdir and
  capture `os.Stdout` under a process-wide lock, so serving both at once would
  let a network tool call contend with stdio's own protocol stream.
- Verified against the published transport specification rather than from memory
  (2025-06-18, 2025-11-25 and 2026-07-28). What is implemented is Streamable HTTP
  for the handshake-based revisions, since this server's vocabulary is
  handshake-based; the 2026-07-28 revision's compatibility rules are followed for
  the mechanisms it removed — GET and DELETE answer 405, and a client announcing
  2026-07-28 is told this server is handshake-based rather than half-served.
- Network mode is authenticated and loopback-bound by default. A bearer token is
  required on every request including `initialize`, `Origin` is validated with an
  explicit 403, and `--host` is the only thing that widens the bind.
- Added Category H, four Docker-aware provisioning tools: `provision_service`,
  `list_provisioned_services`, `deprovision_service` and `provision_fleet`. They
  reuse the existing generation and Fleet-wiring paths — `generator.New` and
  `generator.ApplyConfig` — rather than reimplementing either, which is asserted
  by tests that read the generated tree.
- Provisioning returns `control_port`, `control_token` and `app_port` explicitly,
  never a bare `port`, plus the Fleet Aggregator's own separate address where one
  is hosted. The token is issued once, at provision time, is passed to the
  container by environment variable rather than argv, and is never stored — so
  `list_provisioned_services` cannot report it.
- One port allocator covers control, app and aggregator ports together, so no two
  addresses of any kind collide within an orchestrator's lifetime. The registry
  persists to a JSON file beside the binary and restores the allocator's
  reservations on restart, so a restarted orchestrator can still safely tear down
  what it created.

#### MCP in-process endpoint

- Added `mcp.StartInProcess(app, cfg)` / `mcp.ServeInProcess`: a generated
  application can serve an MCP control endpoint from its own process, beside its
  own traffic, with no separate `breeze-mcp` process. It wraps the same network
  server the binary uses, so the two cannot drift on defaults — bearer token
  required on every request, `Origin` validated, loopback unless told otherwise.
- It serves 15 of the 39 tools. The excluded 24 are excluded for two independent
  reasons, either of which is sufficient: they mutate process-global state
  (`chdir`, `os.Stdout`) under a lock, which would change the working directory
  of the server currently serving requests; and they need a source tree, which a
  `go build`-deployed binary does not have. `mcp.Tools()` and
  `mcp.ExcludedTools()` report both lists at runtime, and a test asserts the
  classification against the registry in both directions so a tool added later
  cannot default silently into either group.
- `breeze_routes` is classified workspace-only despite being read-only, because
  it runs through the generator and so takes the capture lock. Its live
  equivalent `breeze_get_routes` is in the in-process set.
- `InProcessConfig.AllowWorkspaceTools` restores the excluded set for a
  development container that runs from its own clone. It is a real risk, not a
  formality: the chdir window cannot be closed from inside the process, because
  the working directory is one shared value.
  `TestWorkspaceToolInProcessUnderLoad` documents that consequence rather than
  claiming safety.
- This is distinct from Auto-MCP. `app.EnableMCP(addr)` exposes the application's
  own `MCPTool`-tagged business routes so an agent can *call* the service;
  in-process exposes framework introspection so an agent can *understand* a
  running instance. Both can run at once, on different ports — `EnableMCP` now
  records its address and `StartInProcess` refuses that port with an error naming
  both features.
- Verified `-race` clean with app traffic and tool calls interleaved.

#### MCP server mode is required, with no default (breaking)

- **Breaking:** every MCP server construction path now requires a mode, and there
  is no default. `--mode generator` or `--mode app-runtime` on `breeze-mcp` and
  `breeze start mcp-server`; `Mode:` on `mcp.InProcessConfig`,
  `internal/mcp.NetworkConfig` and `internal/mcp.InProcessConfig`. Construction
  fails with an error naming both values if it is unset.
  - Migration: add `--mode=generator` to an existing `breeze-mcp` invocation or
    client `args`, and `Mode: mcp.ModeAppRuntime` to an existing
    `StartInProcess` config. Nothing else changes.
  - Why no default: `generator` would mean a deployed application that omitted the
    flag silently exposes project generation and Docker provisioning to whoever
    holds its token — a privilege escalation nobody selected. `app-runtime` would
    mean a developer's server silently lacks the tools they are using, reported as
    "unknown tool" for a documented tool, which reads as a broken build. One is
    dangerous and the other is confusing, so neither is assumed.
- The two modes differ **structurally**, not by configuration. A
  `mode: "app-runtime"` server has no generating, planning, verification or
  provisioning tool in its registry at all, so `tools/list` cannot advertise one
  and `tools/call` reports an unknown name. There is no scope check to
  misconfigure and no code path from an app-runtime server to a generator.
  `TestAppRuntimeRegistryExcludesMutatingTools` asserts it both by name and by
  walking the whole registry, so a tool added later is caught too.
- `initialize` now returns `breezeServerKind`, populated from the same `Mode` that
  decided what was registered — so it cannot disagree with `tools/list`. It carries
  a vendor prefix because it is a Breeze extension rather than a spec field. An
  agent reads it instead of inferring the server kind from a binary's name, a port
  number, or the shape of the tool list.
- `NewNetworkServer` refuses a `Server` built for one mode handed to a transport
  configured for the other, and `NewInProcess` refuses `AllowWorkspaceTools` in
  app-runtime mode rather than silently ignoring it — a caller who set it believes
  they enabled something.
- Added `portPurposeAppMCP`, a fourth port purpose, for a provisioned service that
  also exposes its own app-runtime endpoint (`docker.enable_app_mcp`, off by
  default). It comes from the same single allocator as the control, app and
  aggregator ports, in the same `allocateN` call so a partial failure releases what
  it took; it is persisted, re-reserved on restart, and released on deprovision.
  `provision_service` returns it as `app_mcp_port` / `app_mcp_url`.
  - It is deliberately *not* the control port. The control port serves the
    generator-level toolchain over that container's source tree; this one serves
    read-only introspection of the running process. Sharing one number would hand
    every agent that only wanted to read the ability to rewrite the project.

#### `breeze start mcp-server`

- Added `breeze start mcp-server`, the same MCP server reached from the CLI that is
  already installed. An agent working on a Breeze project has the `breeze` binary;
  requiring it to locate a second executable first is a discovery problem whose
  failure mode ("breeze-mcp: not found") reads as "MCP is unsupported".
- It is a second entrypoint, not a second implementation. Flag parsing, defaults,
  the loopback bind, token generation, the stdio-or-network rule and the startup
  banner all moved into `internal/mcpcmd` and both commands are a call into it.
  `cmd/breeze-mcp/main.go` shrank from ~194 lines to ~83.
- **Fixed:** the subcommand printed no startup banner. In network mode an operator
  had no way to see the generated token or confirm the endpoint address — the
  earlier shared-code refactor had covered server construction but left the
  announcement inline in `cmd/breeze-mcp`. Both now go through one `announce`.
  `TestEntrypointsPrintTheSameBanner` compares the whole normalised banner for six
  flag combinations, rather than checking that some output exists, because a weaker
  assertion would also have passed a subcommand printing something different.

#### Per-token capability scoping

- Added `--scope`, a second permission layer beside `--mode`. Mode decides what a
  server *has*; scope decides what a *credential* reaches. Both apply, and neither
  replaces the other: a `{fleet}` token on a generator server cannot provision, and an
  unscoped token on an app-runtime server still cannot generate because there is
  nothing registered to reach.
- Every one of the 39 tools is classified into exactly one of eight categories —
  `generation`, `introspection`, `planning`, `knowledge`, `verification`, `runtime`,
  `fleet`, `provisioning`. One category per tool, never two: a tool in two categories
  would mean either grant reaches it, which makes the narrower grant a lie.
  `TestEveryToolHasACapability` asserts the table and the registry agree in *both*
  directions, so a tool added later cannot go unclassified and a stale entry cannot
  name a tool that no longer exists.
  - Categories rather than tool names, because a token minted with 39 names would be
    stale the moment a tool was added, and whoever minted it would need the whole
    inventory.
  - An unclassified tool is withheld from every scoped token rather than granted. The
    failure mode of withholding is a missing capability, which is visible; of granting
    is an unreviewed tool reachable by a credential meant to be narrow.
- `initialize` now returns `breezeCapabilities` with `granted`, `known` and `scoped`.
  Both lists are always present: `granted` alone cannot tell an agent whether a tool it
  cannot find was never built or was withheld, and that difference decides whether to
  give up or ask for a wider credential. `scoped` distinguishes an unscoped token from
  one deliberately minted with all eight.
  - This is the primary mechanism, and the reason there is deliberately **no**
    `list_features` tool: an agent that has handshaken already has the answer, and a
    third way to ask one question is the one most likely to drift. It is sound because
    scope is fixed for a token's lifetime, so a handshake snapshot cannot go stale.
- `tools/list` omits out-of-scope tools, and `tools/call` refuses them as a **structured
  tool result** carrying `requires`, `granted`, `known` and `retry_will_succeed: false`
  — not a `-32602`. The request was well-formed and the tool does exist; the answer is
  "no". A parameter error would tell a model its call was malformed, which is false and
  invites it to reformat and retry indefinitely.
- Added `GET /mcp/features` for a person with curl, or tooling that would rather not
  implement a handshake to learn one fact. Same bearer token as `/mcp` — the report
  describes a credential's privileges — `GET` only, network mode only.
  `TestFeaturesEndpointAgreesWithTheHandshake` compares it against both the
  `initialize` payload and `tools/list`, so the three cannot disagree.
- `InProcessConfig.Scope` scopes an embedded endpoint, exported alongside
  `mcp.NewScope`, `mcp.ParseScope`, `mcp.UnscopedScope`, `mcp.Capabilities` and the
  eight `mcp.Cap*` constants so an application never needs the internal package.
- Omitting `--scope` grants everything, so every existing command line and embed is
  unaffected. Making it mandatory would break working deployments to protect a loopback
  default that is already the trust boundary. The risky combination is not silent: a
  generator-mode server on a non-loopback bind with an unscoped token is warned at
  startup, and the warning names `--scope` as the fix — then stops once a scope is in
  force, because a warning that fires after it has been acted on gets filtered out.
- The startup banner reports the scope either way, since "all capabilities" is a
  security-relevant fact and an operator who passed `--scope` needs to see it took.
- `--scope` applies on stdio as well, where it is not a credential boundary — the process
  boundary already is one — but the operator declaring what this subprocess should offer
  at all, which an editor configuration can legitimately want. Leaving it out would make
  the flag parse and do nothing on the transport most people use, and would make
  `breezeCapabilities` untrue on the one transport where `/mcp/features` cannot exist.

#### Provisioned containers build from local source

Five bugs, all in the same place and all invisible until a container actually ran.

- **Provisioning could not build from a development orchestrator at all.** The generated
  Dockerfile ran `go install  github.com/nelthaarion/breeze/v2/cmd/breeze-mcp@<pin>` and let
  the project's own go.mod resolve Breeze from the proxy. A working tree ahead of the
  newest tag — which it is, continuously — meant `module found, but does not contain
  package`, for `fleet/` and for `cmd/breeze-mcp` itself. An orchestrator could not
  provision a container running the code it was built from.
  - Fixed by copying the module's source into the build context under `breeze-src/` and
    adding a `replace`, whenever that source is on disk. Both binaries are then compiled
    from the tree that provisioned them. A released binary with no local clone falls back
    to the proxy and the version pin, which is correct there.
  - Compiled inside the image rather than copied in from the host: the orchestrator may
    be Windows or arm64 while the image is linux/amd64, and a copied executable produces
    a container whose control plane cannot exec.
  - Only what `go build` reads is copied — `.go` files, `go.mod`, `go.sum` and the
    `//go:embed` assets. `.git` and friends are skipped, because a build context is
    hashed and sent to the daemon whole.
- **The builder image was pinned to `golang:1.25-alpine`.** Two go.mod files in the
  context carry a `go` directive, and the golang images set `GOTOOLCHAIN=local`, so a
  toolchain upgrade on the host broke every provision with `go.mod requires go >= 1.26.4
  (running go 1.25.14)`. The tag is now derived from `runtime.Version()`, so the builder
  and the directive are the same number by construction.
- **The provisioned control plane never started.** Its entrypoint ran `breeze-mcp --port
  … --host 0.0.0.0` with no `--mode` — required since the mode work — so the process
  exited immediately. The container still reported healthy, because the probe targets the
  application, and the control port simply refused connections with nothing anywhere
  explaining why. The entrypoint now passes `--mode generator` and honours
  `BREEZE_MCP_SCOPE` for a scoped control token.
- **`provision_fleet` published an aggregator port nothing listened on.** The generator
  emits a *tracer*, never an aggregator, so the port was mapped into a container where no
  aggregator existed. Every service exported spans into a closed connection and the fleet
  reported an empty topology with no error to explain it. The image now also builds
  `cmd/fleet-aggregator`, and the entrypoint starts it only when `FLEET_AGGREGATOR_PORT`
  is set — on the one service `aggregator.hosted_by` names.
- **Services were pointed at the aggregator by an address they could not reach.**
  `FLEET_WRITE_URL` carried `127.0.0.1:<port>`, which inside a container is that
  container. Export is asynchronous and best-effort, so nothing failed: the fleet ran
  correctly and recorded nothing. Tracers now use `host.docker.internal`, and every
  container gets `--add-host host.docker.internal:host-gateway` so the name resolves on
  Linux as well as Docker Desktop. The reported `aggregator_url` stays host-side, because
  that is the address the caller connects to — the two are deliberately different
  spellings of one listener.
- **Fleet tools now accept a mount URL as well as an origin.** Every other place that
  names an aggregator names its mount: `fleet.TracerConfig.AggregatorURL`,
  `dashboard.Config.FleetAggregatorURL` and `provision_fleet`'s own returned
  `aggregator_url` are all `http://host:9000/fleet`. The tools took an origin plus a
  separate `base_path`, so pasting the value one already had produced
  `/fleet/fleet/api/…` and a 404 reporting that the aggregator feature was not installed
  — when it was, at the address given.

`TestLiveProvisionServiceReachableOnBothAddresses` and
`TestLiveProvisionFleetTracesFlowBetweenServices` now pass against a real daemon. They
were the only tests that could have caught any of this, which is why they exist.

#### Dashboard serves the minified bundles by default

- The dashboard layout linked `dashboard.css` and `dashboard.js` even though the
  minified pair was already generated and committed — about 55KB of comments and
  indentation per page load, paid by whoever opened the dashboard. It now links
  `dashboard.min.css` and `dashboard.min.js`, with `Config.DevMode` selecting the
  readable pair, matching what `TemplateConfig.DevMode` already did for the SPA
  runtime.
- Both files stay served under `/assets` either way, so a developer can still open
  the readable copy by URL. `TestLayoutReferencesAssetsThroughData` fails if a
  filename is hardcoded in the template again.

#### Test correction: SPA runtime invariants

- `TestSPARuntimeInvariants` asserted source-text properties of the SPA runtime
  against `breezeRuntime()`, which serves the **minified** bundle outside
  DevMode. esbuild renames locals and collapses whitespace, so all 19 snippets
  were absent from what the test read, and the failure said the runtime had
  regressed when the runtime was fine. It now reads the embedded `spa.js`
  directly — the file a regressing edit would touch — and
  `TestSPAMinifiedMatchesSource` remains what proves the shipped bundle came
  from that source, so no coverage is lost.
- Replaced the test's backtick check, which could never fire: the runtime is an
  embedded file rather than a Go raw string literal, so a backtick in it is
  harmless. The real hazard at that boundary is a `</script>` sequence, since
  `breezeRuntime()` wraps the bundle in a `<script>` tag; that is what the check
  now asserts.

#### CLI generator

- Extracted the generator out of `package main` into `internal/generator` with a
  small exported API, so the CLI and the MCP server drive the same code. CLI
  behaviour and flags are unchanged.
- The generator is driven by one unified `ProjectConfig` schema, settable from a
  YAML config file or from `--dotted.path` flags that resolve against the same
  struct, so both paths produce an identical configuration.

#### Documentation viewer: Scalar only

Swagger UI generation was **removed**, and Scalar is now the only documentation
viewer the framework ships. This is a change of direction: the earlier plan was
to keep Swagger UI available as an opt-in choice.

The reason for the change is that two viewers over one generated spec meant two
HTML generators, two sets of asset/CDN decisions and two things to keep working,
to render a document that is identical in both. Scalar renders the OpenAPI 3.1
output the `scalar` package already produces, so the second viewer was cost
without capability.

**Migration.** `middleware.SwaggerOptions` and `middleware.SwaggerMiddleware`
remain as deprecated aliases of `ScalarOptions`/`ScalarMiddleware`, so existing
code keeps compiling. What changes is what gets served: the UI path renders
Scalar. The spec endpoint is unaffected — `/openapi.json` still serves the same
document, so any external tool that consumes the spec directly (including
Swagger UI hosted elsewhere) keeps working unchanged.

#### Removed

- Removed `dashboard/spa.go`, `dashboard/spajavascript.go` and
  `dashboard/spa_css.go` (~1,400 lines). These held an unused
  JavaScript/CSS single-page dashboard: `dashboard.SPA()` had no callers
  anywhere in the repository, and the dashboard is served from the
  server-rendered templates in `dashboard/templates/` instead. Nothing
  referenced the removed symbols, so there is no migration.

---

## [v1.8.0] — Throughput

### Inline Handler Execution

Non-blocking handlers now run **directly on the `gnet` event-loop goroutine**
that read the request, instead of being dispatched through the worker pool.

`gnet` already runs one event loop per core and pins each connection to one,
so the parallelism was there before the pool got involved. Every request was
being pushed through a single `chan poolTask` guarded by one mutex that every
loop contended for — which re-serialised work that had already been spread
across cores, and charged two goroutine handoffs plus an `AsyncWrite` poller
wakeup for the privilege. For a handler that serialises a small JSON object,
that scheduling *was* most of the work being done.

**⚠️ Behaviour change.** A handler on the inline path must not block: the
event-loop goroutine it occupies is also serving every other connection
pinned to that reactor, so a SQL query or a file read stalls all of them.
Routes that block must be registered with the new **`Router.HandleBlocking`**,
which dispatches through the worker pool exactly as before.

```go
router.Handle(breeze.GET, "/users/:id", getUser)          // in-memory → inline
router.HandleBlocking(breeze.POST, "/orders", createOrder) // I/O → worker pool
```

Every I/O-bound route the framework ships was converted: static files, video
streaming, template `View`/`Fragment`/re-render, the whole dashboard, the
OpenAPI/Scalar endpoints, the OAuth2 login/callback/logout flow, and the
WebSocket upgrade. `Breeze.SetInlineExecution(false)` restores the previous
behaviour globally for applications that would rather not audit route by
route.

### Request Path

- **The per-event copy of the request bytes is gone.** `OnTraffic` used to
  copy every buffer out of `gnet` before parsing. It now parses `gnet`'s own
  read buffer in place and copies only when a partial request must be carried
  across events. Verified against `gnet`'s `Conn.Next` and `Conn.write`: the
  read buffer stays valid for the whole `OnTraffic` call because `write`
  never touches it.
- **`HTTPRequest` and its header map are pooled**, joining `Context`,
  `HTTPResponse`, and the route-parameter maps.
- **Response bytes are appended into a pooled wire buffer** on the inline
  path. `Conn.Write` is synchronous and has finished with the caller's slice
  by the time it returns — it either completes the syscall or copies the
  remainder into the connection's outbound buffer — which is what makes
  pooling those bytes safe. `AsyncWrite` does *not* copy, so the pooled
  dispatch path still serialises into a fresh slice.
- **`Bytes()` no longer walks a map** for the common case; a raw header blob
  is appended directly.
- **400/404/500 responses are precomputed** and written synchronously rather
  than built and pushed through `AsyncWrite` from inside the event loop.
- **Header keys are lowercased in place.** The old `toLowerASCII` scanned for
  an uppercase byte and returned a zero-copy view when it found none,
  allocating only otherwise — but that fast path never fired. Every header a
  real client puts on the wire is capitalised (`Host`, `User-Agent`, `Accept`,
  `Connection`, …), so the allocating branch was taken for essentially every
  header of every request, and it allocated **twice**: a scratch buffer and
  then the string conversion. A four-header `GET` paid eight heap allocations
  before it reached the router; a browser's eleven headers paid twenty-two.
  Keys are now lowercased in place inside the buffer the parser already owns,
  which costs one pass over bytes already in L1 and allocates nothing.
- **The WebSocket lookup is off the HTTP path.** `OnTraffic` opened with
  `wsConns.Load(c.Fd())`. `sync.Map` keys are `interface{}`, and the runtime
  only keeps preallocated boxes for integers 0–255 — so on any server busy
  enough for the file descriptors to reach the thousands, that conversion
  **heap-allocated once per request**, plus a hash probe, to answer a question
  that is "no" for every request on an HTTP-only server. The map is now behind
  an `atomic.Int64` count of upgraded connections, so the probe happens only
  once at least one WebSocket connection exists. `cleanupWS` decrements via
  `LoadAndDelete`, so the double-call path (a `Close` frame *and* `OnClose`)
  cannot drift the count negative.

### Zero-Copy Headers (opt-in)

With the above in place, an inline request had exactly one allocation left: the
copy of its header block into memory the request owns, which `Path` and every
header key and value point into. **`Breeze.SetZeroCopyHeaders(true)`** removes
that copy, so a request is parsed, routed, handled and answered with **zero
heap allocations by the framework**.

A few hundred bytes per request is not much on its own. At high request rates it
is a continuous stream of short-lived garbage, and the mark work for it lands as
GC assist on the very event-loop goroutines that are supposed to be serving
connections.

The flag is **off by default**, because it narrows the lifetime of every string
on the request: they become views into the connection's read buffer, which is
reused for the next read. Handlers are unaffected — a request bound for a worker
goroutine is re-parsed into owned memory first (`promoteRequest`), so `ctx.Req`
is always fully valid *inside* a handler. What changes is that keeping one of
those strings *after* the handler returns is no longer allowed without
`strings.Clone`. The failure mode is not a crash: the bytes stay readable, so a
retained string silently becomes a fragment of a later request — and as a map
key it stays in the bucket its original hash chose, so every subsequent lookup
misses.

Promotion is only paid by routes that need it. A blocking route is about to do
disk or network I/O, so a second pass over a few hundred bytes still in L1 does
not register; and when the buffer is one Breeze concatenated itself (a request
split across events), those bytes are already Go-owned and nothing is promoted
at all.

Three retention sites in the framework's own code were fixed so the shipped
middlewares hold to the new contract:

- `middlewares/cache.go` — the ETag cache used `ctx.Req.Path` directly as a key
  in a long-lived map. Now cloned.
- `dashboard/middleware.go` — the collector captured `Path`, `User-Agent`,
  the client IP and the selected header set into a `RequestRecord` that goes
  into a ring buffer and is marshalled later, possibly on the hub's goroutine.
  Now cloned. This is the collector's slow path by construction, so the copies
  only land on requests that are already being watched or already slow.
- `dashboard/collector.go` — `trackUniqueIP` inserted a string sliced out of
  `X-Forwarded-For` as a key in the unique-IP set. Now cloned on insert only,
  so an IP already seen stays allocation-free.

### Routing

- **O(1) exact-path lookup.** Routes are bucketed per HTTP method, and each
  bucket carries a map of static paths, so a non-parameterised route resolves
  in one hash probe instead of an ordered scan with a path split. Measured:
  **15ns against 92ns**.

- **Map eligibility is per-path, not per-bucket.** The map may only answer when
  the ordered scan would have reached the same route, because matching is
  first-registered-wins. The first version enforced that by closing the map as
  soon as any `:param` or wildcard route joined the bucket. Safe, but far too
  blunt: a single `ServeStatic` call registers a wildcard, and from that point
  every static route in the bucket fell back to the scan for the life of the
  process. In the sample app that was every hot `GET` — `/users`, `/ws/stats`,
  `/` — all paying 92ns instead of 15ns because `/files/*` happened to be
  registered before them.

  A dynamic route can only shadow a static route registered *after* it, so the
  precise test is whether any route already in the bucket also matches the
  candidate's path. That costs O(routes²) once at startup and nothing at
  request time. `/files/*` does not match `/users`, so `/users` keeps the map;
  `/users/me` registered after `/users/:id` correctly does not.

  `router_index_test.go` pins both directions, including a property test that
  re-runs every lookup with the map removed and asserts the scan agrees.

### Dashboard Fast Path

The dashboard middleware runs ahead of its own "is anyone watching" check, so
whatever it does there is paid by every request the server ever handles. Three
things it did there did not belong on a request path:

- **`trackDailyCount` formatted a date and took a global mutex per request.**
  `time.Now().UTC().Format("2006-01-02")` allocates a string and walks the
  layout every call, and the lock funnelled every event loop through one cache
  line to perform a single increment — the worst shape a lock can have, and a
  hard ceiling on how far throughput can scale with cores. Today's tally now
  lives in a pair of atomics keyed by UTC day number; the formatting and the
  map write happen once per day, at the rollover. Readers fold the live counter
  back in, so `TodayCount`, `DailyCounts` and the persisted state are unchanged.

- **`trackUniqueIP` took a write lock per request.** Behind any proxy —
  i.e. anywhere `X-Forwarded-For` is set — every request took a global
  exclusive mutex to re-learn an IP already in the set. The already-seen case
  now resolves under a read lock, with the write lock reserved for a genuinely
  new IP and re-checked once taken.

- **`requestsToday` counted the wrong thing, twice.** It was incremented on
  every request and never reset at a day boundary, so it held requests since
  process start — exactly what `requestsTotal` already held — while costing a
  second atomic read-modify-write in the same cache line as it. Removed; the
  sampler reports `TodayCount()`, which answers the question the field was
  named for.

- **Cache-line padding on the hot counters.** `requestsTotal` and the new
  `dayCount` are both bumped on every request from every event loop, so each
  now occupies its own line. Same reasoning as the worker pool's counters
  below; the cold ones (sampler-driven, per-session) still share.

### Worker Pool

- **Cache-line padding on the metrics counters.** Five adjacent
  `atomic.Int64` fields shared a single 64-byte line, so incrementing any one
  of them invalidated that line on every other core holding it. `submitted`
  and `queued` are both bumped on every successful `Submit`, and `Submit` was
  being called concurrently by every event loop at once — two guaranteed
  line-stealing read-modify-writes per request. Each counter now occupies its
  own line.

### Benchmarks

The root package's `bench_test.go` (then `zzperf_bench_test.go`) pairs each changed
stage against the approach it replaced, so a regression shows up as a number rather
than an argument. Measured on a 12-core Windows box, `-benchtime=2s`:

| Benchmark | ns/op | B/op | allocs/op |
|---|---|---|---|
| `ParsePublic` (exported, allocating) | 499.6 | 544 | 4 |
| `ParsePooled` (default) | 330.9 | 112 | 1 |
| `ParsePooledZeroCopy` | **275.6** | **0** | **0** |
| `LookupStaticMap` | **15.3** | 0 | 0 |
| `LookupOrderedScan` | 91.5 | 0 | 0 |
| `SerializeAlloc` (AsyncWrite path) | 72.0 | 128 | 1 |
| `SerializePooled` (inline path) | **31.9** | **0** | **0** |
| `PipelineDispatch` (old whole path) | 1892 | 1252 | 10 |
| `PipelineInline` | 1212 | 579 | 5 |
| `PipelineInlineZeroCopy` | **1196** | 466 | 4 |

Parse, route and serialize together are now **~325ns and zero allocations**.
Every allocation `PipelineInlineZeroCopy` still reports belongs to the handler.

#### Where the remaining time actually goes

That last point is the one worth acting on, so it has its own benchmarks. The
same two-field JSON payload, three ways:

| Handler style | ns/op | B/op | allocs/op |
|---|---|---|---|
| `json.Marshal(map[string]string{…})` | 777.8 | 512 | 8 |
| `json.Marshal(struct{…})` | 167.8 | 32 | 1 |
| hand-appended into a pooled buffer | **15.6** | **0** | **0** |

Marshalling a **map** costs more than twice the framework's entire request
path. `github.com/nelthaarion/go-json-plus` caches an encoder per type, so a struct writes its fields
directly, while a map is allocated, hashed, reflected over, and has its keys
sorted before a byte is written — for identical output. Prefer a struct in any
handler that is on a hot path; drop to hand-appending only where it measurably
matters.

#### A caution about end-to-end numbers

Local `bombardier` runs cannot resolve changes of this size, and it is worth
knowing that before drawing conclusions from one:

- The load generator competes with the server for the same cores. Dropping the
  server from `GOMAXPROCS=12` to `6` *raised* throughput (38.2k → 39.2k req/s),
  and two concurrent clients summed to the same total as one (44.2k vs 46.6k).
  The box saturates as a whole, well below what the framework can do.
- Run-to-run variance swamps the signal. Five consecutive runs of one unchanged
  binary measured 43.1k, 38.1k, 33.2k, 33.3k, 32.4k req/s — a **1.33x spread**,
  declining as the machine heats up. The first run of a session is always the
  fastest, so comparing a fresh baseline against a rebuilt candidate reliably
  invents a regression that is not there.
- For reference, `net/http` serving a precomputed body on the same box measured
  32.4k req/s against Breeze's 37.1k — three very different servers landing
  within 15% of each other is the harness reporting its own ceiling, not theirs.
- gnet has no `epoll`/`kqueue` on Windows and falls back to
  goroutine-per-connection, so these numbers say nothing about Linux behaviour
  either way.

Use the Go microbenchmarks above to evaluate request-path changes. For
end-to-end figures, drive the load from a separate machine.

---

## [v1.7.0] — Video Streaming

### New Features

#### Byte-Range Video Streaming (`video`)

A media handler that lets browsers **seek**, which is the whole difficulty:
a `<video>` element never downloads a file in one go — it reads the
container header, jumps to wherever the viewer clicked, and reads forward
from there. Each jump is a separate request carrying a `Range` header.
Ignore it and the video still plays, which is what makes the bug expensive
to find: the scrubber is simply dead.

- **`video.Mount(router, video.Config{Root: "./media"})`** registers `GET`
  and `HEAD` on `/videos/*filepath`. Correct `206 Partial Content` with
  `Content-Range`, `416` for unsatisfiable ranges, and `200` for malformed
  ones (which RFC 9110 requires be ignored rather than rejected).
- **Bounded memory**: one pooled chunk in flight per response (256 KiB
  default), so ten thousand viewers cost ten thousand chunks rather than
  ten thousand copies of the file. Open-ended `Range: bytes=0-` — which
  players routinely send — is capped at `MaxChunkSize` (4 MiB) so an
  opening request cannot pin an entire movie in memory.
- **Traversal defence ordered deliberately**: percent-decode *first* (or
  `%2e%2e%2f` walks past a literal-dot check), reject NUL and backslash,
  reject any `..` segment outright rather than cleaning it away — cleaning
  is safe but silently rewrites an attack into a legitimate-looking lookup,
  so neither the logs nor `Authorize` ever learn it happened — hide
  dotfiles, allow-list extensions, and only then touch the disk, proving
  containment against the symlink-resolved real path.
- **404, never 403**, for everything about a file's existence, so the
  filesystem cannot be mapped by watching which refusals differ. The real
  reason goes to `OnError`, never to the wire.
- **Optional signed, expiring URLs** (`video.Sign`) verified *before* any
  filesystem access, so an unauthenticated flood costs no disk I/O.
  Constant-time comparison, with the expiry inside the signed payload so it
  cannot be extended by editing the query string.
- **Conditional requests answered before the file is opened**, so a
  revalidation costs a stat instead of a transfer. `If-None-Match` takes
  precedence over `If-Modified-Since`, and `If-Range` is honoured so a
  resumed download cannot be silently corrupted.
- **Publishes `StreamServed` and an `observability.Signal`.** A viewer who
  closes the tab is reported as **cancelled, not failed** — in video that
  is the most common way a request ends, and counting those as errors would
  make a healthy server look like an outage.

Structurally this could not be a thin wrapper: `HTTPResponse.Bytes()`
always emits `Content-Length: len(Body)` and always writes `Body`, so a
`206` covering one slice of a file, a bodyless `304`, and a multi-write
stream whose head goes out before the bytes exist are all outside what it
can express. The package therefore takes over the connection and serialises
its own head.

#### Dashboard: Video page (`dashboard`)

- **`Collector.AttachVideo(bus) func()`** aggregates `StreamServed` **by
  file** — throughput, seeks, disconnects and errors per title. Separate
  from `AttachEvents` on purpose, so a dashboard with no media allocates
  nothing; every tracker method tolerates a nil receiver.
- Streaming breaks the one-row-per-request model the Live Requests feed
  assumes: a single viewer emits hundreds of range requests for one file,
  so that page shows the same filename repeatedly, interleaved with
  unrelated traffic — and it cannot report throughput at all, because
  bandwidth is a property of a stream, not of any one request.
- Rates use a fixed 10-second window rather than the span between samples,
  which would read two requests 3 ms apart as tens of MB/s of "sustained"
  throughput. `304`s are excluded so a well-cached file does not look slow.
  The file table is bounded with idle-first eviction, so path-probing
  cannot push a live stream off the page.

### Maintenance

- Toolchain moved to **Go 1.25.13**, which clears five standard-library
  advisories (`net/url`, `html/template`, `crypto/tls`, `encoding/asn1`,
  `net/http`). Both CI workflows resolve their toolchain with
  `go-version-file: go.mod`, so the `go` directive is the single source of
  truth — and it is also what `govulncheck` reads to decide which stdlib to
  analyse.
- `Dockerfile` `GO_VERSION` raised from `1.24`, which had fallen below the
  `go.mod` requirement. That failure is quiet rather than loud: the
  toolchain simply downloads the needed version, and the image stops
  matching the base layer it advertises.
- `golang.org/x/sync` → v0.22.0, `golang.org/x/sys` → v0.47.0.

---

## [v1.6.0] — Event System & Workflow Orchestration


### New Features

#### Event System (`events`)

A new internal communication layer for the framework: a typed,
allocation-conscious publish/subscribe system that lets any subsystem
(router, middleware, OAuth2, plugins, dashboard, scheduler, websocket)
observe and extend behaviour without importing each other. Zero external
dependencies.

- **Events are plain structs** — no interface, no embedding, no
  registration step. `type UserCreated struct { UserID uint64 }` is a
  complete event.
- **Generic, reflection-free dispatch**: `On`, `Once`, `Off`, `Before`,
  `After`, `Emit`. `reflect.Type` is used only as a map key to identify
  an event type — never to read fields, build values, or call handlers.
  A dispatch resolves to a strongly typed slice via one type assertion
  and calls each handler through a direct func value.
- **Two forms of every operation**: a package-level function on the
  `Default` bus, plus an explicit-bus form (`events.Emit(e)` /
  `events.EmitBus(myBus, e)`) for applications that want isolation. Go
  forbids generic methods, which is why the typed operations are
  functions taking a `*Bus`. Type-explicit variants (`OnType[T]`,
  `OnceTypeBus[T]`, …) are available where inference is unwanted.
- **Lock-free dispatch**: registration takes a mutex and publishes an
  immutable snapshot via `atomic.Pointer`; dispatch does a single atomic
  load and takes no lock. A listener added mid-dispatch does not affect
  the dispatch already in flight.
- **Ordering computed at registration, never during `Emit`**:
  before-hooks, then listeners by descending priority, then after-hooks.
  `Subscription.Priority` / `.Where` / `.Unsubscribe` configure a
  listener through a chainable handle.
- **Flow control**: returning `events.Stop` halts propagation;
  `ctx.Cancel()` stops the remaining listeners; `Config.ContinueOnError`
  chooses between failing fast and aggregating into a `*MultiError`.
- **Async emission** — `EmitAsync`, `EmitAsyncWait`, `EmitAsyncCtx` —
  with a selectable `AsyncMode` (`AsyncGoroutine` or `AsyncWorkerPool`),
  configurable `Workers` / `QueueSize`, and an `AsyncOverflow` policy
  (`OverflowBlock`, `OverflowSpawn`, `OverflowDrop`) for a full queue.
- **Panic recovery** with a configurable `PanicMode` and `PanicHandler`,
  so a panicking listener cannot take down the application.
- **Middleware** around every dispatch via `Use(...Middleware)`.
- **Introspection for the dashboard**: `List`, `CountEvents`,
  `CountListeners`, `HasEvent`, `SetName`/`GetName`, `Inspect` /
  `InspectAll` (registered listeners, priorities, execution order) and
  per-event `Metrics` (dispatch, listener, failure, panic, stopped and
  filtered counts; total/average/min/max duration; last dispatch time),
  per event type or aggregated for the bus via `TotalMetrics`.
- **Optional ring-buffer recorder** (`EnableRecorder`,
  `EnableRecorderWithPayload`, `History`, `DisableRecorder`) for
  debugging recent dispatches, off by default.
- **Built-in framework events** covering application lifecycle, router,
  HTTP, authentication, OAuth, plugins, websocket, scheduler and
  configuration reload, so modules can hook framework internals without
  patching them.
- **Tested**: unit, concurrency and race coverage for concurrent
  registration and dispatch, priorities, filters, once listeners,
  cancellation, panic recovery, middleware and the recorder. Passes
  `go test -race`; `go vet` clean; benchmarks included. Coverage 97.1%.

See `events/README.md` for full documentation.

#### Workflow Orchestration (`workflow`)

Durable, in-process orchestration for multi-step business processes,
with no broker and no required database.

- **Declarative steps with a validated DAG** — sequential by default;
  `WithDependsOn` opts into parallelism. Cycles, duplicate names,
  unknown dependencies and nil handlers are rejected at registration,
  and the graph is topologically sorted once rather than per execution.
- **Retries** with `BackoffExponential` and jitter, plus `NonRetryable`
  to end a doomed attempt sequence early while preserving the original
  error's identity under `errors.Is`.
- **Compensation (Saga)**: rollback runs in reverse over the steps that
  actually succeeded. A failing compensation handler does not stop the
  others — the remaining side effects still need undoing — and emits
  `WorkflowCompensationFailed`.
- **Timeouts and cancellation** per attempt and per execution, including
  cancellable retry backoff so shutdown never waits out a long delay.
- **Event triggers**: `workflow.OnType[UserRegistered](def)` starts an
  execution from a bus event, asynchronously, without blocking the
  emitter.
- **Durability and resume**: a nine-method `Store` interface with no
  driver or ORM behind it (`MemoryStore` by default). `Resume` continues
  interrupted executions and does not re-run completed steps.
- **Idempotency keys**, which is what makes at-least-once event delivery
  safe to trigger workflows with.
- **Observability**: every execution publishes framework events and one
  observability signal carrying each step as a span, so workflows render
  through the same dashboard pipeline as HTTP requests with no
  workflow-specific code.
- **Tested**: `go test -race` clean, `go vet` clean, benchmarks
  included. Coverage 95.3%.

See `workflow/README.md` for full documentation.

#### Live workflow view (dashboard)

The observability signal for an execution is written when it *ends*, so
it can only describe history — a workflow that is retrying with backoff
or waiting on a slow dependency is exactly the one worth watching, and
the signal cannot show it.

- The dashboard now assembles an in-flight view from step events as they
  arrive, exposed as `live` in the `/events` API payload. No
  configuration: attaching the dashboard to a bus is enough.
- Every step of the plan is present from the first frame, so the whole
  chain is visible immediately instead of materialising node by node.
  A step is `pending`, `running`, `done`, `failed`, `retrying` or
  `compensated`.
- A retryable failure reads as `retrying`, not `failed` — a step has no
  verdict until its final attempt. After a successful rollback,
  completed steps become `compensated` rather than staying `done`, so
  the UI never claims an effect that has since been undone.
- In-flight state is kept out of the observability ring buffer, where a
  half-finished execution would masquerade as history. Tracking is
  bounded (64 executions, finished ones evicted first) and finished
  executions are swept ~30s after they end.

---

## [v1.5.0] — OAuth2 / Social Login

### New Features

#### OAuth2 Authentication (`middlewares/oauth2`)

A new, zero-config OAuth2 / OpenID Connect middleware package that adds
social login with only `ClientID` and `ClientSecret` required — every other
setting has a secure default.

- **Four providers out of the box**: Google, GitHub, Microsoft, and Discord.
  Each is a self-registering `ProviderDriver` (via `init()`) that normalizes
  the provider's profile into a common `User` (stable `ID`, `Email`, `Name`,
  `Username`, `Avatar`, `Provider`) and handles its own quirks — Google
  offline-access consent, GitHub private-email fallback via `/user/emails` +
  numeric id, Microsoft `common` tenant with scope echo on the token request,
  and Discord avatar-hash → CDN URL expansion.
- **Six composable middlewares**: `Login`, `Callback`, `Auth`, `Optional`,
  `Refresh`, and `Logout`, plus context accessors `CurrentUser`,
  `CurrentToken`, `IsAuthenticated` (with `UserFrom` / `TokenFrom` aliases).
- **Secure by default**:
  - **PKCE** (S256) enabled for every provider.
  - **CSRF protection** — the `state` is stored in a signed, short-lived,
    single-use cookie and compared in constant time; the flow cookie is
    cleared on the callback so a state can never be replayed.
  - **Signed, HttpOnly, `SameSite=Lax` cookies**; `Secure` auto-enables for
    `https://` origins.
  - **Open-redirect guard** — `?redirect=` overrides accept same-site paths
    only (absolute and protocol-relative URLs are rejected).
  - **Algorithm-pinned HS256 JWTs** to prevent `alg=none` / algorithm-confusion
    attacks.
  - **Bounded provider calls** — every outbound token/userinfo request runs
    under a timeout so a slow provider can't pin a worker goroutine.
- **Two session modes** (`Config.SessionMode`): `SessionModeCookie` (default,
  signed HMAC cookie) and `SessionModeJWT`. Every write **rotates** the
  session so a pre-login cookie can't be reused post-login.
- **Transparent token refresh** — the `Refresh` middleware renews an expiring
  access token using the stored refresh token and rotates the session cookie,
  layered in front of `Auth`.
- **Shared pooled HTTP client** across all provider calls for connection reuse,
  overridable via `Config.HTTPClient` (injected in tests).
- **Tested**: the suite drives the full `Login → Callback → Auth` flow against
  an in-process mock provider, plus PKCE, cookie signing, JWT tamper-rejection,
  state expiry, config defaults, open-redirect protection, and concurrent
  registry access. Passes `go test -race`; `go vet` clean; benchmarks included.

See `middlewares/oauth2/README.md` for full documentation.

---

## [v1.4.1] — Performance Improvements & gRPC Codegen


### New Features

#### gRPC Code Generation (`breeze generate grpc`)

A new CLI generator scans the project for `_grpc.go` files, treats every
interface declared in them as a gRPC service, and generates the
corresponding server/client scaffolding, adapters, and boilerplate:

- Each method's call style is driven by a `grpc_type` comment annotation
  (`Unary`, `ServerSideStreaming`, `ClientSideStreaming`, `Bidirectional`)
  rather than a naming convention.
- New CLI usage: `breeze generate grpc <InterfaceName> [--force]`.
- Implemented across five new files: `generate_grpc.go` (detection +
  parsing), `generate_grpc_adapters.go`, `generate_grpc_files.go`,
  `generate_grpc_tags.go`, and a matching test suite
  (`generate_grpc_test.go`).

#### Editable Database Browser (dashboard)

The dashboard's Database Browser can now perform writes, not just reads:

- New `DBWriter` interface (kept separate from `DBInspector` so existing
  read-only integrations don't break) with `InsertRow` / `UpdateRow` /
  `DeleteRow`, plus a sentinel `ErrRowNotFound` error.
- New `Config.AllowWrites` gate — defaults to `false`, so writes must be
  explicitly opted into.
- New HTTP endpoints: `POST /rows`, `PUT /rows/:pk`, `DELETE /rows/:pk`,
  with support for composite primary keys via a new `parsePK` helper.
- Table cache is invalidated automatically after any write.
- `TableData` now reports a `writable` flag so the UI can conditionally
  show edit controls.
- Inline edit / delete / new-row UI added to the Database Browser
  frontend.
- NULL cells are no longer overwritten with an empty string when a cell
  is blurred without being edited.

### Performance Improvements

- **Worker pool overhaul** (`workerpool.go`, new `pool.go`): the pool now
  supports a configurable `OverflowPolicy` (`OverflowBlock`,
  `OverflowReject`, `OverflowSpawn`) instead of always spawning a
  goroutine on backpressure, plus a two-phase shutdown to avoid
  send-on-closed-channel races. `*Context`, `*HTTPResponse`, and route
  parameter maps are now pooled via `sync.Pool` (see `pool.go`) to cut
  per-request allocations.
- **Router**: `Router.findRoute` builds the middleware chain (global +
  route middlewares + handler) in a single allocation instead of the
  previous double-build through a `finalHandler` closure, and route
  parameter maps are drawn from a pool instead of freshly allocated on
  every match.
- **Response serialization**: HTTP status lines are now generated from a
  precomputed lookup table instead of per-request string building, and
  the response buffer is preallocated using an estimated size instead of
  growing incrementally.
- **Context**: response header maps are now shared/copy-on-write
  (`headersShared`) to avoid an allocation when a handler never mutates
  headers, and header/body writes (`WriteString`, `JSON`, `HTML`,
  `Status`) route through a shared `ensureResponse` helper. Added
  `ctx.GetHeader`.
- **Compression middleware**: broader rework of the post-`Next()`
  pipeline (building on the ordering fix from the previous release) to
  reduce redundant work on the hot path.

### Bug Fixes

- **`dashboard/auth.go`** — Dashboard Basic Auth / login previously used a
  random per-call salt when hashing the password, so a PBKDF2 hash of a
  correct password could never match the stored hash and valid
  credentials were always rejected. Fixed by hashing against a fixed,
  package-level salt (fixes #27).
- **`dashboard/mask.go`** — Secret masking only matched plain
  `key=value` / `key:value` tokens, so JSON-style log lines such as
  `"authorization":"Bearer xyz"` were never redacted and could leak into
  the dashboard's log buffer. `maskLine` now recognizes quoted JSON keys
  and values and redacts them while preserving surrounding JSON
  punctuation (fixes #28).

### Documentation / Housekeeping

- Removed the "Support the Project" donation section from `README.md`.
- Added design spec and implementation plan docs for the editable
  Database Browser feature (later removed from the tree — see "Removed
  docs" commit).
- Documented `DBWriter` and the editable Database Browser in
  `dashboard/README.md`.

---

## [v1.3.1]

### New Features

### Developer Dashboard (`/dashboard`)

A production-grade, native developer dashboard inspired by Laravel Telescope,
Horizon, and Grafana. Designed specifically for Breeze.

**Pages (13 total):**

- Overview — real-time cards (RPS, latency, error rate, goroutines, heap,
  CPU, cache hit ratio, queue jobs) + 4 live charts
- Routes Explorer — every registered route with per-route latency stats
- API Explorer — native API client (no Scalar redirect) with one-click
  code generation in curl / Go / JavaScript / Python / C# / PHP
- Live Requests — every incoming request with method/status/route/user
  filters, slow-request highlighting
- Database Browser — paginated table browser with column metadata and
  foreign-key relationships (read-only)
- ORM Query Monitor — every SQL with args, duration, rows, file:line,
  slow-query highlighting, expandable rows
- Cache Monitor — driver, keys, hits/misses, hit rate, clear/cache-prefix
- Queue Monitor — pending/running/completed/failed with retry button
- Scheduler — task name, cron, last/next run, status, run/fail counts
- Logs — five tabs (App / HTTP / Errors / Panics / Warnings) with search
- Health — configurable probes with green/yellow/red indicators
- Performance — Go runtime metrics (goroutines, GC, heap, stack, CPU,
  network) with 4 live charts
- Developer Timeline — per-request hierarchical profiler with
  expandable steps and metadata (the headline feature)

**Architecture:**

- Single WebSocket connection multiplexes all live updates (no polling)
- 1Hz metrics sampler pushes runtime stats into a 10-minute ring buffer
- Self-contained SPA: HTML + CSS + JS inlined into a single response
  (zero external dependencies, zero asset pipeline)
- Custom canvas charts (no Chart.js / D3 / npm)
- HTTP Basic Auth with constant-time password comparison (SHA-256 +
  subtle.ConstantTimeCompare)
- Secret masking for Authorization, Cookie, API-Key, Token, Password headers
  and key=value patterns in log lines
- Zero-overhead fast path: when enabled: false, the middleware returns
  immediately after ctx.Next() — no allocations, no locks
- Ring buffers bound memory for every collector (requests, queries, logs,
  timelines, metrics)

**Configuration:**

```yaml
dashboard:
  enabled: true
  timeline: true
  queries: true
  metrics: true
  requests: true
  base_path: "/dashboard"
  username: "admin"
  password: "s3cret"
  max_requests: 1000
  max_queries: 500
  max_logs: 1000
  slow_query_ms: 100
  slow_request_ms: 500
```

**Installation:**

```go
coll := dashboard.Install(app, router, dashboard.DefaultConfig())
router.Use(coll.Middleware())
```

See `dashboard/README.md` for full documentation.

---

### Bug Fixes

#### 1. `types.go` — HTTP Method Typo

**Bug:** `OPTION Method = "OPTION"` — missing the trailing `S`.
RFC 9110 defines the method as `OPTIONS` (7 characters).

**Impact:** All CORS preflight requests (`OPTIONS /path`) failed to match
the constant, causing 404s on every cross-origin browser request.

**Fix:** `OPTIONS Method = "OPTIONS"`

---

#### 2. `request.go` — `internMethod` Never Matched OPTIONS

**Bug:** `internMethod` had a case-6 branch checking for `"OPTION"` (6 bytes),
which is not a real HTTP method. Real OPTIONS requests are 7 bytes
(`"OPTIONS"`), so they fell through to `Method(string(b))` — an allocation.
Worse, the returned `Method("OPTIONS")` never matched the `OPTION` constant.

**Fix:** Removed the 6-byte branch. Added a case-7 branch using the same
zero-alloc byte-comparison pattern:

```go
case 7:
    if b[0] == 'O' && b[1] == 'P' && b[2] == 'T' &&
       b[3] == 'I' && b[4] == 'O' && b[5] == 'N' && b[6] == 'S' {
        return OPTIONS
    }
```

---

#### 3. `websocket_engine.go` — Use-After-Put in Close Frame

**Bug:** In the `wsOpClose` handler:

```go
code, reason := parseClosePayload(frame.payload)
wsFramePool.Put(frame)                                    // returned to pool
echo := buildWSFrame(wsOpClose, frame.payload)            // reads stale data!
```

After `wsFramePool.Put(frame)`, another goroutine calling `parseWSFrame`
could grab the same `*wsFrame` and overwrite `frame.payload`. The subsequent
`buildWSFrame` call would read corrupted data — a use-after-free in pooled
memory.

**Fix:** Reorder — use `frame.payload` first, then return to pool:

```go
code, reason := parseClosePayload(frame.payload)
echo := buildWSFrame(wsOpClose, frame.payload)
wsFramePool.Put(frame)
```

---

### 3b. `websocket.go` — RFC 6455 Control Frame Validation

**Bug:** `parseWSFrame` did not enforce RFC 6455 §5.5 requirements for
control frames (Close, Ping, Pong):

1. Control frames MUST have a payload ≤ 125 bytes (no extended length
   encoding allowed).
2. Control frames MUST NOT be fragmented (FIN must be 1).

A malicious client could send an oversized or fragmented control frame,
which the parser would accept — potentially causing excessive memory
allocation or confusing the defragmentation logic.

**Fix:** Added validation early in `parseWSFrame`, after the opcode and
initial payload length are parsed:

```go
isControl := opcode >= wsOpClose
if isControl {
    if payLen > wsMaxControlPayload {
        return nil, -1 // control frame payload exceeds 125 bytes
    }
    if !fin {
        return nil, -1 // control frames must not be fragmented
    }
}
```

Also added a defensive invariant check using `wsMaxFrameHeader` (14 bytes =
2 + 8 + 4) to validate the parsed header size never exceeds the maximum:

```go
if offset > wsMaxFrameHeader {
    return nil, -1
}
```

This also silences the `unusedfunc` warnings for `wsMaxControlPayload` and
`wsMaxFrameHeader` — both constants are now referenced in the parser.

---

#### 4. `context.go` — Added Typed Store (Set/Get/MustGet)

**Why:** Needed for the JWT fix (#8 below). The existing `params` field is
`map[string]string`, which can't hold structured data like `jwt.MapClaims`.

**Added:**
```go
type Context struct {
    // ... existing fields ...
    store map[string]any  // lazy-initialized, nil until first Set
}

func (ctx *Context) Set(key string, val any)
func (ctx *Context) Get(key string) (any, bool)
func (ctx *Context) MustGet(key string) any
```

**Performance:** The `store` field is `nil` until the first `Set` call —
zero allocation for requests that don't use it. Same pattern as Gin/Echo/Fiber.

---

#### 5. `middlewares/compression.go` — Pre-Next Ordering Bug

**Bug:** The middleware checked `ctx.Res` **before** calling `ctx.Next()`.
At that point `ctx.Res` is always `nil` (handler hasn't run), so the
middleware short-circuited and **compression never ran** — the entire
feature was dead code.

**Fix:** Call `ctx.Next()` first, then post-process the response.

**Additional improvements:**
- Early-return on empty `Accept-Encoding`
- Early-return if `Content-Encoding` is already set (prevent double-compress)
- Added `Vary: Accept-Encoding` header for proper cache behavior
- Properly check `Close()` return value

---

#### 6. `middlewares/cache.go` — ETag Ordering + Query Key Collision

**Bug 1 (ordering):** Same as compression — checked `ctx.Res` before
`ctx.Next()`, so ETag generation never ran.

**Bug 2 (key collision):** The cache key was `ctx.Req.Path` only, so
`/api/users?page=1` and `/api/users?page=2` shared the same ETag entry,
causing false 304s.

**Fix:**
- Call `ctx.Next()` first, then compute ETag from the fresh response body
- Include query string in the cache key (only allocates when a query exists)
- Use `RLock` for the If-None-Match pre-check (concurrent 304 checks)
- Pre-check: skip the handler entirely on a known ETag match

---

#### 7. `middlewares/cors.go` — Missing Abort() on OPTIONS

**Bug:** On OPTIONS preflight, the middleware called `return` without
`ctx.Abort()`, leaving `ctx.index` at its current position. If any code
later called `ctx.Next()` on the same context, the chain would resume past
the CORS short-circuit.

**Fix:**
```go
if ctx.Req.Method == breeze.OPTIONS {
    ctx.Status(204)
    ctx.Abort()
    return
}
```

---

#### 8. `middlewares/rate_limiter.go` — Lock Held Across Next()

**Bug (critical performance):** The middleware held `mu.Lock()` with
`defer rl.mu.Unlock()` across `ctx.Next()`:

```go
rl.mu.Lock()
defer rl.mu.Unlock()
// ... counter update ...
ctx.Next()  // ← handler runs under lock!
```

This serialized **every request** through a single mutex, completely
defeating the WorkerPool's concurrency. A 16-core server would process
requests one at a time.

**Fix:**
- Do the map lookup + counter update under the lock
- Release the lock before `ctx.Next()`
- Pre-compute the 429 message at construction time (avoid `fmt.Sprintf`
  on every rejected request)

**Impact:** Before — lock held for entire handler duration (ms to seconds).
After — lock held for map ops only (microseconds).

---

#### 9. `middlewares/jwt.go` — Claims Stored as Unparseable String

**Bug:** The middleware stored JWT claims via:

```go
ctx.SetParam(opts.UserContextKey, fmt.Sprintf("%v", claims))
```

`fmt.Sprintf("%v", map[string]any{...})` produces a Go-specific
representation like `map[exp:1234 role:admin user_id:42]`. Downstream
handlers could not parse this back into structured data.

**Fix:** Use the new typed store:

```go
ctx.Set(opts.UserContextKey, claims)
```

Handlers retrieve claims with a type assertion:

```go
claims, ok := ctx.Get("user").(jwt.MapClaims)
```

---

<!-- The "File Inventory" section that stood here has been deleted.

     It described a zip-distribution layout — "Replace your entire breeze/
     directory with these files" — from before this project was a Go module. It
     listed a `breeze-final/` tree that has never existed in the repository, and
     labelled files "ORIGINAL (unchanged)" that have changed many times since.

     A changelog entry describing a historical state is fine; an inventory
     claiming to describe the current file set is not, because a reader has no way
     to tell it is stale. `go doc ./...` and the repository itself are the
     inventory now, and docs/repository-structure.md is the map. -->
