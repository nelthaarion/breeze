package breeze

// lifecycle_events_test.go — the application lifecycle events (events.ApplicationStarting,
// ApplicationStarted, ApplicationStopping, ApplicationStopped).
//
// They were declared, and documented as emitted by Breeze, and nothing emitted them: a listener
// registered for one waited for ever. These tests run a real server on a real port, because
// the property is that the events arrive at the lifecycle boundaries they name.

import (
	"context"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2/events"
)

type lifecycleLog struct {
	mu       sync.Mutex
	order    []string
	starting events.ApplicationStarting
	started  events.ApplicationStarted
	stopping events.ApplicationStopping
	stopped  events.ApplicationStopped
}

func (l *lifecycleLog) add(name string) {
	l.mu.Lock()
	l.order = append(l.order, name)
	l.mu.Unlock()
}

func (l *lifecycleLog) has(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, n := range l.order {
		if n == name {
			return true
		}
	}
	return false
}

func listenLifecycle(t *testing.T) *lifecycleLog {
	t.Helper()
	l := &lifecycleLog{}
	subs := []interface{ Unsubscribe() }{
		events.On(events.ApplicationStarting{}, func(_ *events.Context, e events.ApplicationStarting) error {
			l.mu.Lock()
			l.starting = e
			l.mu.Unlock()
			l.add("starting")
			return nil
		}),
		events.On(events.ApplicationStarted{}, func(_ *events.Context, e events.ApplicationStarted) error {
			l.mu.Lock()
			l.started = e
			l.mu.Unlock()
			l.add("started")
			return nil
		}),
		events.On(events.ApplicationStopping{}, func(_ *events.Context, e events.ApplicationStopping) error {
			l.mu.Lock()
			l.stopping = e
			l.mu.Unlock()
			l.add("stopping")
			return nil
		}),
		events.On(events.ApplicationStopped{}, func(_ *events.Context, e events.ApplicationStopped) error {
			l.mu.Lock()
			l.stopped = e
			l.mu.Unlock()
			l.add("stopped")
			return nil
		}),
	}
	t.Cleanup(func() {
		for _, s := range subs {
			s.Unsubscribe()
		}
	})
	return l
}

func TestServerEmitsTheApplicationLifecycleEvents(t *testing.T) {
	l := listenLifecycle(t)

	app, port, runErr := stopTestServer(t, nil)

	// ApplicationStarted is dispatched asynchronously from the boot hook, so wait for it.
	deadline := time.Now().Add(5 * time.Second)
	for !l.has("started") {
		if time.Now().After(deadline) {
			t.Fatal("ApplicationStarted was never emitted")
		}
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := app.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := runErr(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	want := []string{"starting", "started", "stopping", "stopped"}
	if len(l.order) != len(want) {
		t.Fatalf("lifecycle events = %v, want %v", l.order, want)
	}
	for i := range want {
		if l.order[i] != want[i] {
			t.Fatalf("lifecycle events = %v, want %v", l.order, want)
		}
	}

	suffix := ":" + strconv.Itoa(port)
	if got := l.starting.Address; len(got) < len(suffix) || got[len(got)-len(suffix):] != suffix {
		t.Errorf("ApplicationStarting.Address = %q, want it to end in %s", got, suffix)
	}
	if l.starting.Time.IsZero() {
		t.Error("ApplicationStarting.Time is zero")
	}
	if got := l.started.Address; len(got) < len(suffix) || got[len(got)-len(suffix):] != suffix {
		t.Errorf("ApplicationStarted.Address = %q, want it to end in %s", got, suffix)
	}
	if l.started.StartupDuration < 0 || l.started.Time.IsZero() {
		t.Errorf("ApplicationStarted = %+v", l.started)
	}
	if l.stopping.Reason == "" || l.stopping.Time.IsZero() {
		t.Errorf("ApplicationStopping = %+v, want a reason and a time", l.stopping)
	}
	if l.stopped.Uptime <= 0 || l.stopped.Time.IsZero() {
		t.Errorf("ApplicationStopped = %+v, want a positive uptime", l.stopped)
	}
}

// TestStoppingListenerRunsBeforeConnectionsAreDrained: ApplicationStopping is documented as the
// hook for flushing buffers before connections are drained, so Stop waits for its listeners.
func TestStoppingListenerRunsBeforeConnectionsAreDrained(t *testing.T) {
	var finished bool
	var mu sync.Mutex
	sub := events.On(events.ApplicationStopping{}, func(*events.Context, events.ApplicationStopping) error {
		time.Sleep(80 * time.Millisecond) // a slow flush
		mu.Lock()
		finished = true
		mu.Unlock()
		return nil
	})
	defer sub.Unsubscribe()

	app, _, runErr := stopTestServer(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := app.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	_ = runErr()

	mu.Lock()
	defer mu.Unlock()
	if !finished {
		t.Fatal("Stop returned before the ApplicationStopping listener finished")
	}
}

// TestHungStoppingListenerCannotOutliveTheStopContext: waiting for lifecycle listeners is bounded
// by the context Stop was given, so a listener that never returns cannot make Stop unbounded.
func TestHungStoppingListenerCannotOutliveTheStopContext(t *testing.T) {
	release := make(chan struct{})
	sub := events.On(events.ApplicationStopping{}, func(*events.Context, events.ApplicationStopping) error {
		<-release
		return nil
	})
	defer sub.Unsubscribe()
	defer close(release)

	// Stop's context ends while the listener above is still hanging, so by the time Stop emits
	// ApplicationStopped there is no time left to wait for it, and emitBounded does not: it
	// leaves the delivery to finish on its own goroutine and returns. That is the behaviour
	// under test, and it means this server's last event is still on its way when Stop is back.
	// events.Default is one bus for the whole process, so a delivery that has not started when
	// this test returns goes to whoever has subscribed by then, which is the next test, the one
	// that asserts a server which never ran emits nothing. Seeing the event here is what makes
	// it safe to return: a dispatch walks the listeners registered when it began.
	stoppedDelivered := make(chan struct{})
	var deliveredOnce sync.Once
	stoppedSub := events.On(events.ApplicationStopped{}, func(*events.Context, events.ApplicationStopped) error {
		deliveredOnce.Do(func() { close(stoppedDelivered) })
		return nil
	})
	defer stoppedSub.Unsubscribe()

	app, _, runErr := stopTestServer(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- app.Stop(ctx) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Stop did not return although its context had expired: a lifecycle listener held it")
	}
	if time.Since(start) > 12*time.Second {
		t.Fatalf("Stop took %s", time.Since(start))
	}
	_ = runErr()

	select {
	case <-stoppedDelivered:
	case <-time.After(10 * time.Second):
		t.Fatal("ApplicationStopped was never delivered: giving up the wait must not give up the delivery")
	}
}

// TestStopWithoutRunEmitsNothing: a server that never ran has nothing that is stopping.
func TestStopWithoutRunEmitsNothing(t *testing.T) {
	l := listenLifecycle(t)
	app := New(NewRouter(), NewEventLoopWorkerPool(runtime.NumCPU()))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := app.Stop(ctx); err == nil {
		t.Fatal("Stop on a server that never ran should report ErrNotRunning")
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.order) != 0 {
		t.Fatalf("lifecycle events %v for a server that never ran", l.order)
	}
}

// TestApplicationStartingIsEmittedBeforeTheServerListens: the event is documented as the point where
// listeners may still change configuration, so it has to be delivered — synchronously — before the
// port is bound.
func TestApplicationStartingIsEmittedBeforeTheServerListens(t *testing.T) {
	port := wsTestPort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	var ran, listening atomic.Bool
	sub := events.On(events.ApplicationStarting{}, func(_ *events.Context, e events.ApplicationStarting) error {
		if !strings.HasSuffix(e.Address, ":"+strconv.Itoa(port)) {
			return nil
		}
		ran.Store(true)
		if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			_ = conn.Close()
			listening.Store(true)
		}
		return nil
	})
	defer sub.Unsubscribe()

	app := New(NewRouter(), NewEventLoopWorkerPool(runtime.NumCPU()))
	done := make(chan struct{})
	go func() { defer close(done); _ = app.Run(port, false) }()
	wsWaitForListener(t, port)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = app.Stop(ctx)
	<-done

	if !ran.Load() {
		t.Fatal("ApplicationStarting was never delivered for this server")
	}
	if listening.Load() {
		t.Fatal("the server was already accepting connections when ApplicationStarting was delivered")
	}
}
