package middleware

import (
	"fmt"
	"io"
	"runtime/debug"
	"strings"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/events"
)

// RecoveryOptions configures RecoveryMiddlewareWith. The zero value is exactly
// RecoveryMiddleware: the panic and its stack go to os.Stdout and the client gets a
// plain 500.
type RecoveryOptions struct {
	// Output receives the panic report, "[Breeze][PANIC] <value>" followed by the
	// goroutine's stack. Nil means os.Stdout, looked up when the panic happens. Use
	// io.Discard when the application reports panics some other way (a Handler, or
	// Events and a listener) and the report on stdout would only be noise.
	// A failed write or a panic from the writer does not replace the
	// original panic or prevent the recovery response.
	Output io.Writer

	// Events, when non-nil, receives an events.RequestPanicked for every panic this
	// middleware recovers. The dashboard shows it on its panic tab and its Events
	// page, and anything subscribed gets the value and the stack as data instead of
	// scraping them from stdout. A panic is rare and the event is built only when
	// something would receive it.
	Events *events.Bus

	// Handler writes the response for a recovered panic, in place of the default
	// plain-text 500 — a JSON error body, say, or a page. It runs after the panic has
	// been counted, reported and published, and must not panic itself (if it does,
	// that is contained and the default response is sent). stack is the goroutine's
	// stack at the point of the panic; do not send it to the client.
	//
	// If Handler leaves the context without a response the default is used.
	Handler func(ctx *breeze.Context, recovered any, stack []byte)
}

// RecoveryMiddleware returns a HandlerFunc that catches panics and returns 500.
// See RecoveryMiddlewareWith to redirect the report, publish an event or customise the
// response.
func RecoveryMiddleware() breeze.HandlerFunc { return RecoveryMiddlewareWith(RecoveryOptions{}) }

// RecoveryMiddlewareWith is RecoveryMiddleware with options.
func RecoveryMiddlewareWith(opts RecoveryOptions) breeze.HandlerFunc {
	recoveryInstalled.Store(true)
	rc := &recoverer{out: opts.Output, bus: opts.Events, handler: opts.Handler}
	return rc.handle
}

type recoverer struct {
	out     io.Writer // nil means os.Stdout when the panic happens
	bus     *events.Bus
	handler func(*breeze.Context, any, []byte)
}

func (rc *recoverer) handle(ctx *breeze.Context) error {
	defer func() {
		if r := recover(); r != nil {
			rc.recovered(ctx, r)
		}
	}()

	// Continue normal chain
	err := ctx.Next()

	// Gated, because this one does run on every request and the request that
	// did not panic is the uninteresting case.
	recoveryCounter.Hit()
	return err
}

// recovered is everything that happens after a panic. It is off the hot path by
// definition, so it spends allocations freely on being right.
func (rc *recoverer) recovered(ctx *breeze.Context, r any) {
	// Counted unconditionally, unlike every other middleware count in this package.
	// The gate exists to keep atomics off cheap hot paths, and this path is neither:
	// it has already formatted a stack trace and written it out, so an atomic add is
	// unmeasurable beside it. More to the point, "how many handlers panicked" is the
	// one number here that must not be lost because nobody remembered to turn
	// counting on — it is the reason this middleware exists.
	recoveredPanics.Add(1)
	lastPanicNanos.Store(time.Now().UnixNano())
	value := fmt.Sprintf("%v", r)
	storeLastPanic(value)

	stack := debug.Stack()
	rc.report(value, stack)
	rc.publish(ctx, r, stack)
	rc.respond(ctx, r, stack)

	// Stop middleware chain
	ctx.Abort()
}

// report writes "[Breeze][PANIC] <value>\n<stack>\n" to the output in one write, so the
// stack is not interleaved with other output line by line.
func (rc *recoverer) report(value string, stack []byte) {
	b := make([]byte, 0, len(value)+len(stack)+32)
	b = append(b, "[Breeze][PANIC] "...)
	b = append(b, value...)
	b = append(b, '\n')
	b = append(b, stack...)
	b = append(b, '\n')

	writeLogOutput(rc.out, b)
}

// publish emits events.RequestPanicked if anything would receive it. A listener's own
// panic must not escape the recovery that is handling the first one.
func (rc *recoverer) publish(ctx *breeze.Context, r any, stack []byte) {
	if rc.bus == nil || !events.HasAudienceBus[events.RequestPanicked](rc.bus) {
		return
	}
	defer func() { _ = recover() }()
	_ = events.EmitBus(rc.bus, events.RequestPanicked{
		RequestID: strings.Clone(requestIDOf(ctx)),
		Method:    string(ctx.Req.Method),
		Path:      strings.Clone(ctx.Req.Path), // the request's own string is a view into a reused buffer
		Value:     r,
		Stack:     stack,
	})
}

// respond writes the 500. A custom Handler gets the first go; the default covers a
// Handler that is absent, leaves no response, or panics.
func (rc *recoverer) respond(ctx *breeze.Context, r any, stack []byte) {
	if rc.handler != nil && rc.runHandler(ctx, r, stack) && ctx.Res != nil {
		return
	}

	// Never cacheable: whatever the handler had set before it panicked, this response
	// is an error and a shared cache must not keep it. A handler that marked its
	// success "public, max-age=3600" and then panicked used to turn that into an
	// hour of cached 500s.
	if ctx.Res == nil {
		ctx.Res = &breeze.HTTPResponse{
			Status: 500,
			Headers: map[string]string{
				"Content-Type":  "text/plain",
				"Cache-Control": "no-store",
			},
			Body: []byte("Internal Server Error"),
		}
		return
	}
	ctx.Status(500)
	ctx.Res.Body = []byte("Internal Server Error")
	ctx.SetHeader("Content-Type", "text/plain")
	ctx.SetHeader("Cache-Control", "no-store")
}

// runHandler calls the custom handler and reports whether it returned normally.
func (rc *recoverer) runHandler(ctx *breeze.Context, r any, stack []byte) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	rc.handler(ctx, r, stack)
	return true
}
