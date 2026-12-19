package middleware

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/diag"
)

// route_limits.go — per-route body-size and time limits, and the composite limiter's
// diagnostic probe.
//
// # Body size
//
// The server-wide limit (Breeze.SetMaxRequestBody, 8 MiB by default) bounds what any
// request may make the server buffer; the parser enforces it before the body arrives.
// RouteLimits.MaxBodyBytes is a tighter limit for one route or group: a login form has
// no business sending 8 MiB. The route is only known once the request is parsed, so this
// check runs on the buffered body — it protects the handler and what it allocates, while
// SetMaxRequestBody remains the bound on buffering.
//
// # Time
//
// Go cannot stop a running handler, and answering while it still runs would race with
// it. RouteLimits.Timeout is therefore cooperative and honest about it: the handler gets
// a context.Context with that deadline from RequestContext(ctx), passes it to its
// database and HTTP calls, and those calls abort when it expires. If the chain then
// returns an error caused by the deadline, the response is 504 Gateway Timeout instead of
// whatever the error would have produced. A handler that ignores the context is not cut
// off. Use it on blocking routes (HandleBlocking), which are the ones that wait.

// RouteLimitOptions configures RouteLimits.
type RouteLimitOptions struct {
	// MaxBodyBytes refuses (413) a request whose body is larger. Zero: no limit beyond
	// the server's.
	MaxBodyBytes int64
	// Timeout is the deadline of RequestContext for the rest of the chain. Zero: none.
	Timeout time.Duration
}

// ErrRouteTimeout is the error a timed-out chain is answered with (504).
var ErrRouteTimeout = breeze.NewHTTPError(504, "Gateway Timeout")

const routeDeadlineKey = "breeze.middleware.route_deadline"

var routeLimitRejections atomic.Uint64

// RouteLimits applies per-route body-size and time limits; see the file comment.
func RouteLimits(opts RouteLimitOptions) breeze.HandlerFunc {
	if opts.MaxBodyBytes < 0 || opts.Timeout < 0 {
		panic("breeze/middleware: RouteLimits: negative limit")
	}
	maxBody, timeout := opts.MaxBodyBytes, opts.Timeout
	return func(ctx *breeze.Context) error {
		if maxBody > 0 && ctx.Req != nil && int64(len(ctx.Req.Body)) > maxBody {
			routeLimitRejections.Add(1)
			ctx.Status(413)
			return ctx.WriteString("Request Entity Too Large")
		}
		if timeout <= 0 {
			return ctx.Next()
		}
		c, cancel := context.WithTimeout(context.Background(), timeout)
		ctx.Set(routeDeadlineKey, c)
		err := ctx.Next()
		expired := c.Err() != nil
		cancel()
		if err != nil && expired && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			routeLimitRejections.Add(1)
			return ErrRouteTimeout
		}
		return err
	}
}

// RequestContext returns the context carrying the route's deadline (RouteLimits'
// Timeout), or context.Background() when the route has none.
func RequestContext(ctx *breeze.Context) context.Context {
	if v, ok := ctx.Get(routeDeadlineKey); ok {
		if c, ok := v.(context.Context); ok {
			return c
		}
	}
	return context.Background()
}

// --- composite limiter diagnostics ---

const diagCompositeRateLimit = "ratelimit_composite"

var (
	compositeInstalled atomic.Bool
	compositeHandle    atomic.Pointer[CompositeRateLimiter]
	compositeCounter   diag.Counter
)

func init() { diag.Register(diagCompositeRateLimit, compositeProbe) }

func compositeProbe() diag.Report {
	if !compositeInstalled.Load() {
		return diag.Off("CompositeRateLimit is not installed")
	}
	snap := compositeCounter.Snapshot()
	detail := counterDetail(snap, "allowed", "rejected_429")
	var notes []string
	if !snap.Counting {
		notes = append(notes, notCountingNote)
	}
	if l := compositeHandle.Load(); l != nil {
		st := l.Stats()
		detail["capacity"] = st.Capacity
		detail["tracked_keys"] = st.Tracked
		detail["evictions"] = st.Evictions
		detail["rejected_by_dimension"] = st.RejectedBy
		dims := make([]string, 0, len(l.specs))
		for i := range l.specs {
			s := &l.specs[i]
			dims = append(dims, fmt.Sprintf("%s rate=%g/s burst=%d per_key=%v", s.dim, s.limit.Rate, s.limit.Burst, s.perKey != nil))
		}
		detail["dimensions"] = dims
		if st.Capacity > 0 && st.Tracked*10 >= st.Capacity*9 && st.Evictions > 0 {
			notes = append(notes, fmt.Sprintf("The key table is over 90%% full and has evicted %d keys: under this "+
				"much key churn evicted keys become briefly more lenient. Raise MaxKeys if the churn is legitimate.", st.Evictions))
		}
	}
	detail["route_limit_rejections"] = routeLimitRejections.Load()
	return diag.OK(fmt.Sprintf("installed; %d request(s) allowed, %d rejected", snap.Hits, snap.Misses), detail).WithNotes(notes...)
}
