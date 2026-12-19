package breeze

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/nelthaarion/breeze/v2/rpc"
)

type recordingTransport struct{ stops atomic.Int64 }

func (t *recordingTransport) Stop(context.Context) error { t.stops.Add(1); return nil }

var _ Transport = (*rpc.Server)(nil)

func TestAttachTransportStopsBeforeHTTPResult(t *testing.T) {
	app := New(NewRouter(), NewEventLoopWorkerPool(1))
	auxiliary := &recordingTransport{}
	app.AttachTransport(auxiliary)
	app.AttachTransport(rpc.NewServer(rpc.NewRegistry()))
	err := app.Stop(context.Background())
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Stop = %v, want ErrNotRunning", err)
	}
	if auxiliary.stops.Load() != 1 {
		t.Fatalf("auxiliary stops = %d", auxiliary.stops.Load())
	}
	if err := app.Stop(context.Background()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("second Stop = %v", err)
	}
	if auxiliary.stops.Load() != 1 {
		t.Fatal("second Breeze Stop repeated transport teardown")
	}
}
