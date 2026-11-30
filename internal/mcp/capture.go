package mcp

// capture.go — running the generator without corrupting the protocol stream.
//
// The generator reports progress with 40-odd bare fmt.Print calls. Those go to
// os.Stdout, and on a stdio transport os.Stdout is the protocol stream: a single
// "Created models/user.go" landing between two JSON-RPC frames makes the session
// unparseable, and the peer's error would point at the framing rather than at the
// real cause.
//
// So os.Stdout is replaced with a pipe for the duration of a call, and what the
// generator printed is returned as the tool's result. The output stops being noise
// and becomes the answer: "Created models/user.go" is exactly what the caller
// wanted to know.
//
// The alternative was threading an io.Writer through every generator function.
// That is the better design and it is not what this does, because it would mean
// touching all 36 files for a refactor unrelated to the reason for the change, in
// the same commit. This confines the workaround to one file and one comment.

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
)

// captureMu serialises captures.
//
// os.Stdout is process-global, so two concurrent captures would each restore

// whatever they happened to see, and one would restore the other's pipe as the
// real stdout — permanently. rpc dispatch can run handlers concurrently, so this
// is a real possibility rather than a theoretical one.
//
// Serialising also means a tool call is effectively single-threaded, which is
// correct for a different reason: the generators chdir, and chdir is per-process
// too.
var captureMu sync.Mutex

// captureHolder identifies the goroutine currently inside captureStdout, or is
// empty when no capture is running.
//
// This exists because the lock above is not reentrant, and the mistake it
// prevents is easy to make and expensive to diagnose: a caller that wraps a
// capture around something which captures internally — a tool, or a sandbox run —
// waits for a lock its own goroutine is holding. sync.Mutex has no owner and no
// deadlock detection, so the runtime cannot see that nothing will ever release
// it. The process does not crash and no test fails; the call simply never
// returns, and `go test` reports it ten minutes later as a package-wide timeout
// with a stack dump that names the lock rather than the nesting.
//
// Reporting it instead turns that into an immediate, located failure.
var captureHolder atomic.Value

// goroutineID returns the current goroutine's id.
//
// Parsing it out of a stack header is not something to do on a hot path, and
// this is not one: it runs twice per generator invocation, each of which is
// already writing files. It is the only way to identify a goroutine from
// portable Go, and identity is the whole point — the guard has to distinguish
// "this goroutine is nesting" (a bug, and a hang) from "another goroutine is
// waiting" (correct, and what the lock is for).
func goroutineID() string {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	// The header is "goroutine 123 [running]:\n".
	fields := bytes.Fields(buf[:n])
	if len(fields) < 2 {
		return ""
	}
	return string(fields[1])
}

// captureStdout runs fn with os.Stdout redirected, returning what fn printed.
//
// The returned error is fn's own. A failure to set up the pipe is reported
// separately, because the two mean different things to a caller: one is a bad
// request, the other is a broken process.
//
// Captures must not nest. A nested call is refused rather than deadlocking; see
// captureHolder.
func captureStdout(fn func() error) (string, error) {
	self := goroutineID()
	if holder, ok := captureHolder.Load().(string); ok && holder != "" && holder == self {
		return "", fmt.Errorf("mcp: captureStdout is already running on goroutine %s: "+
			"nesting it would deadlock, because the lock that makes stdout redirection and chdir "+
			"safe is process-wide and not reentrant; call the inner operation directly instead of "+
			"wrapping it in another capture", self)
	}

	captureMu.Lock()
	captureHolder.Store(self)
	defer func() {
		captureHolder.Store("")
		captureMu.Unlock()
	}()

	r, w, err := os.Pipe()
	if err != nil {
		return "", fmt.Errorf("mcp: cannot create a pipe to capture output: %w", err)
	}

	saved := os.Stdout
	os.Stdout = w

	// The reader runs in its own goroutine because a pipe has a finite buffer:
	// if the generator prints more than that while nothing is draining, its
	// write blocks and the call deadlocks. Draining concurrently is what makes
	// the amount of output irrelevant.
	var (
		buf  bytes.Buffer
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		_, _ = io.Copy(&buf, r)
	}()

	// The restore is deferred so a panic in fn cannot leave os.Stdout pointing at
	// a pipe nobody reads. Without this, one panicking generator would silently
	// break every later response in the session.
	var (
		fnErr  error
		panicV any
	)
	func() {
		defer func() {
			panicV = recover()
			os.Stdout = saved
			_ = w.Close() // unblocks the reader
			<-done        // wait for the drain to finish before reading buf
			_ = r.Close()
		}()
		fnErr = fn()
	}()
	if panicV != nil {
		// Restoration has already happened. Re-panicking preserves the caller's
		// recovery contract instead of turning a programmer bug into a fake
		// success with whatever happened to be printed before it.
		panic(panicV)
	}

	return buf.String(), fnErr
}

// runInDir runs fn with the process working directory set to dir.
//
// The generators resolve paths relative to the working directory, which is what
// makes them reusable across commands but also means an MCP client — whose
// working directory is wherever it happened to start — has to be able to say
// where the project is.
//
// This deliberately does not take captureMu, even though chdir is process-global
// for the same reason os.Stdout is. Taking it would make captureHolder name this
// goroutine, and an operation that captures internally — which is the supported
// composition, and the one the plan and knowledge tools use — would then refuse
// itself as a nested capture. Callers that need both hold the capture lock on the
// outside, where captureStdout has already taken it and runInDir is serialised
// along with it.
func runInDir(dir string, fn func() error) error {
	if dir == "" {
		return fn()
	}

	prev, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("mcp: cannot determine the current directory: %w", err)
	}

	if err := os.Chdir(dir); err != nil {
		return fmt.Errorf("mcp: cannot enter %s: %w", dir, err)
	}
	defer func() { _ = os.Chdir(prev) }()

	return fn()
}
