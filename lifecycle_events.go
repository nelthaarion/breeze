package breeze

// lifecycle_events.go — the application lifecycle events the events package
// documents: ApplicationStarting, ApplicationStarted, ApplicationStopping and
// ApplicationStopped.
//
// They were declared, described in the events README as "Breeze emits built-in
// events", and emitted by nothing: a listener registered for them waited for ever.
// They are published on events.Default, which is where that README tells
// applications to subscribe.
//
// Every emit here happens once per process, at a lifecycle boundary and never on
// the request path, so none of this costs a request anything. The per-request
// events in the same package (RequestStarted, RequestFinished, ...) are a
// different matter — they would sit on the hottest path in the framework — and are
// deliberately not emitted from here; see events.RequestStarted.

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/nelthaarion/breeze/v2/events"
)

// emitStarting announces that the server is about to bind. It runs on the caller's
// goroutine and waits for its listeners, because the event is documented as the
// point where "listeners may still mutate configuration": a listener that sets
// something has to finish before the engine options are read.
func (s *Breeze) emitStarting(host string, port int) {
	now := time.Now()
	s.startingAt.Store(now.UnixNano())
	_ = events.Emit(events.ApplicationStarting{
		Address: net.JoinHostPort(host, strconv.Itoa(port)),
		Time:    now,
	})
}

// emitStarted announces that the engine is up. It is called from OnBoot, which gnet
// runs before its event loops start accepting, so it is dispatched asynchronously:
// a slow listener must not delay the first connection.
func (s *Breeze) emitStarted() {
	now := time.Now()
	s.bootedAt.Store(now.UnixNano())

	var took time.Duration
	if started := s.startingAt.Load(); started != 0 {
		took = now.Sub(time.Unix(0, started))
	}
	host := ""
	if h := s.listenHost.Load(); h != nil {
		host = *h
	}
	_ = events.EmitAsync(events.ApplicationStarted{
		Address:         net.JoinHostPort(host, strconv.FormatInt(s.listenPort.Load(), 10)),
		StartupDuration: took,
		Time:            now,
	})
}

// emitStopping announces the start of a graceful shutdown. Stop waits for its
// listeners — the event exists so they can flush buffers and release external
// resources before connections are drained — but never past ctx: a listener that
// hangs must not turn a bounded Stop into an unbounded one.
func (s *Breeze) emitStopping(ctx context.Context) {
	if !s.runCalled.Load() {
		return // never ran: there is nothing that is stopping
	}
	emitBounded(ctx, events.ApplicationStopping{
		Reason: "Stop called",
		Time:   time.Now(),
	})
}

// emitStopped announces that a shutdown finished. err is Stop's own result: a
// Stop that found no running engine did not stop anything, so it says nothing.
func (s *Breeze) emitStopped(ctx context.Context, err error) {
	if !s.runCalled.Load() || errors.Is(err, ErrNotRunning) {
		return
	}
	var up time.Duration
	if booted := s.bootedAt.Load(); booted != 0 {
		up = time.Since(time.Unix(0, booted))
	}
	emitBounded(ctx, events.ApplicationStopped{Uptime: up, Time: time.Now()})
}

// emitBounded delivers ev on events.Default and waits for its listeners, but only
// until ctx ends. The delivery itself is not abandoned when the wait is: the
// listeners it started keep running, which is all a lifecycle event can promise.
func emitBounded[T any](ctx context.Context, ev T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = events.Emit(ev)
	}()
	if ctx == nil {
		<-done
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}
