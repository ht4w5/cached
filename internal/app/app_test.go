package app

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// fakeServer is an in-package double of the Server port for exercising
// the Run lifecycle: what Run calls, in what order, with what deadlines,
// and which errors Run turns into startup failures versus clean exits.
type fakeServer struct {
	listenErr error
	serveErr  error

	serveStarted chan struct{} // closed when Serve is entered
	serveBlock   chan struct{} // Serve blocks until closed

	shutdownCalls chan context.Context // one per Shutdown call
	shutdownLive  chan bool            // ctx liveness observed inside the drain
	shutdownErr   error

	closeCount atomic.Int64 // one per Close call (rollback observation)
}

func newFakeServer() *fakeServer {
	return &fakeServer{
		serveStarted:  make(chan struct{}),
		serveBlock:    make(chan struct{}),
		shutdownCalls: make(chan context.Context, 4),
		shutdownLive:  make(chan bool, 4),
	}
}

func (f *fakeServer) Listen() (net.Addr, error) {
	if f.listenErr != nil {
		return nil, f.listenErr
	}
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, nil
}

func (f *fakeServer) Serve() error {
	close(f.serveStarted)
	<-f.serveBlock
	return f.serveErr
}

func (f *fakeServer) Shutdown(ctx context.Context) error {
	f.shutdownCalls <- ctx
	f.shutdownLive <- ctx.Err() == nil
	close(f.serveBlock)
	return f.shutdownErr
}

// Close immediately stops the fake, counting the call so group-lifecycle
// rollback (MultiServer) is observable.
func (f *fakeServer) Close() error {
	f.closeCount.Add(1)
	return nil
}

func testLogger() (zerolog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return zerolog.New(&buf).With().Timestamp().Logger(), &buf
}

func TestRunServesUntilContextCanceledThenShutsDown(t *testing.T) {
	f := newFakeServer()
	log, logbuf := testLogger()
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- Run(ctx, log, f, RunOptions{ShutdownTimeout: 2 * time.Second}) }()

	<-f.serveStarted
	if len(f.shutdownCalls) != 0 {
		t.Fatal("Shutdown called before context cancellation")
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}

	// Shutdown ran once with a fresh, deadline-bounded context that was
	// live for the whole drain window (observed at call time, before Run's
	// cleanup cancels it).
	select {
	case shCtx := <-f.shutdownCalls:
		dl, ok := shCtx.Deadline()
		if !ok {
			t.Fatal("Shutdown context has no deadline")
		}
		if remaining := time.Until(dl); remaining < time.Second || remaining > 3*time.Second {
			t.Errorf("Shutdown deadline = %v, want ~2s", remaining)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown was not called")
	}
	if live := <-f.shutdownLive; !live {
		t.Error("Shutdown context was already canceled; Run must give the drain its full window")
	}

	if !strings.Contains(logbuf.String(), "listening") {
		t.Errorf("listening log line missing: %q", logbuf.String())
	}
}

func TestRunDefaultsShutdownTimeout(t *testing.T) {
	f := newFakeServer()
	log, _ := testLogger()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- Run(ctx, log, f, RunOptions{}) }() // zero options
	<-f.serveStarted
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	select {
	case shCtx := <-f.shutdownCalls:
		dl, _ := shCtx.Deadline()
		if remaining := time.Until(dl); remaining < 29*time.Second || remaining > 31*time.Second {
			t.Errorf("Shutdown deadline = %v, want ~30s default", remaining)
		}
	default:
		t.Fatal("Shutdown was not called")
	}
}

func TestRunExitsCleanlyWhenDrainDeadlineExceeded(t *testing.T) {
	f := newFakeServer()
	f.shutdownErr = context.DeadlineExceeded
	log, _ := testLogger()
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- Run(ctx, log, f, RunOptions{ShutdownTimeout: 50 * time.Millisecond}) }()
	<-f.serveStarted
	cancel()

	// The drain deadline is not a failure: restarts must exit 0 even while
	// a slow transfer was cut off.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after deadline-exceeded drain: %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run hung on deadline-exceeded drain")
	}
}

func TestRunPropagatesListenError(t *testing.T) {
	f := newFakeServer()
	f.listenErr = errors.New("address already in use")
	log, _ := testLogger()

	err := Run(context.Background(), log, f, RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("Run with failing Listen: err = %v, want listen error", err)
	}
}

func TestRunPropagatesUnexpectedServeError(t *testing.T) {
	f := newFakeServer()
	f.serveErr = errors.New("accept: fd broken")
	close(f.serveBlock) // Serve returns the error immediately
	log, _ := testLogger()

	err := Run(context.Background(), log, f, RunOptions{})
	if err == nil || !strings.Contains(err.Error(), "fd broken") {
		t.Fatalf("Run with failing Serve: err = %v, want serve error", err)
	}
}

func TestRunReturnsNilWhenServerStopsOnItsOwn(t *testing.T) {
	f := newFakeServer()
	close(f.serveBlock) // Serve returns nil immediately (already closed)
	log, _ := testLogger()

	if err := Run(context.Background(), log, f, RunOptions{}); err != nil {
		t.Fatalf("Run with server stopping on its own: %v, want nil", err)
	}
}
