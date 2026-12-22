package app

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The MultiServer group lifecycle (ticket 09): the main listener plus
// the admin listener rise and fall together — bind all or none, serve
// all concurrently, drain all under one shared deadline.

func TestMultiServerServesAllAndShutsDownTogether(t *testing.T) {
	a, b := newFakeServer(), newFakeServer()
	ctx, cancel := context.WithCancel(context.Background())
	log, _ := testLogger()

	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, log, NewMultiServer(a, b), RunOptions{ShutdownTimeout: 2 * time.Second})
	}()

	<-a.serveStarted
	<-b.serveStarted
	if len(a.shutdownCalls) != 0 || len(b.shutdownCalls) != 0 {
		t.Fatal("Shutdown called before context cancellation")
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v, want clean exit", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not finish after cancellation")
	}
	for _, f := range []*fakeServer{a, b} {
		if len(f.shutdownCalls) != 1 {
			t.Errorf("Shutdown calls = %d, want 1", len(f.shutdownCalls))
		}
		if !<-f.shutdownLive {
			t.Error("Shutdown observed an expired ctx, want a live drain deadline")
		}
	}
}

func TestMultiServerListenFailureRollsBackBoundServers(t *testing.T) {
	a := newFakeServer()
	b := newFakeServer()
	b.listenErr = errors.New("admin port taken")

	m := NewMultiServer(a, b)
	if _, err := m.Listen(); err == nil {
		t.Fatal("Listen succeeded, want the second server's failure")
	}
	if got := a.closeCount.Load(); got != 1 {
		t.Errorf("rolled-back server Close calls = %d, want 1", got)
	}
	if got := b.closeCount.Load(); got != 0 {
		t.Errorf("failed server Close calls = %d, want 0 (it never bound)", got)
	}
}

func TestMultiServerServeReportsFirstFatalError(t *testing.T) {
	a, b := newFakeServer(), newFakeServer()
	a.serveErr = errors.New("accept died")
	close(a.serveBlock) // a's Serve returns the fatal error immediately

	m := NewMultiServer(a, b)
	errCh := make(chan error, 1)
	go func() { errCh <- m.Serve() }()

	select {
	case err := <-errCh:
		if !errors.Is(err, a.serveErr) {
			t.Errorf("Serve error = %v, want the first server's failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve blocked on the healthy server after a fatal error")
	}
	close(b.serveBlock) // let the leftover goroutine finish
}

func TestMultiServerShutdownDrainsAllUnderOneDeadline(t *testing.T) {
	a, b := newFakeServer(), newFakeServer()

	m := NewMultiServer(a, b)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v, want both drained in time", err)
	}
	for _, f := range []*fakeServer{a, b} {
		if len(f.shutdownCalls) != 1 {
			t.Errorf("Shutdown calls = %d, want 1", len(f.shutdownCalls))
		}
		if !<-f.shutdownLive {
			t.Error("Shutdown observed an expired ctx, want a live drain deadline")
		}
	}
}
