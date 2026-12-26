// coalesce.go holds the fill-mode machinery of the serving use case
// (GLOSSARY: Fill, Loader): per-key singleflight for the fill modes,
// the background-loader lifecycle, and the shutdown cancellation of
// in-flight fills (the spec's "cancel async fills"). The two modes
// coalesce differently:
//
//   - sync fills are result-sharing — one fill runs and every waiter
//     receives the same entry, because the request was going to wait
//     for the read anyway;
//   - async fills dedupe only the *spawn* of the background loader —
//     every request streams independently, and nobody waits for a
//     loader whose result a later request will hit (PLAN, "Fill modes:
//     synchronous vs async").

package app

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ht4w5/cached/internal/domain"
	"golang.org/x/sync/singleflight"
)

// coalescer deduplicates concurrent fill work per key, per mode.
type coalescer struct {
	sync  singleflight.Group
	async singleflight.Group

	// Background-loader bookkeeping: the stopped flag and every
	// in-flight loader's cancel func share one lock, so Shutdown can
	// never miss a loader that has not yet been counted (a WaitGroup
	// would race an Add landing while Wait runs). stop() refuses new
	// loaders and fires every registered cancel — the fills stop
	// mid-read and unwind on their own.
	mu      sync.Mutex
	stopped bool
	next    int
	cancels map[int]context.CancelFunc
}

// loaderEnter registers one starting loader and returns its
// context — cancelled by stop, which stops the fill mid-read — plus
// the func that unregisters the loader when it finishes. After stop
// it refuses the loader outright: no new loads behind a shutdown.
func (c *coalescer) loaderEnter() (context.Context, func(), bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return context.Background(), func() {}, false
	}
	if c.cancels == nil {
		c.cancels = make(map[int]context.CancelFunc)
	}
	id := c.next
	c.next++
	ctx, cancel := context.WithCancel(context.Background())
	c.cancels[id] = cancel
	leave := func() {
		cancel() // a finished loader's fill is done; the cancel is a harmless no-op
		c.mu.Lock()
		delete(c.cancels, id)
		c.mu.Unlock()
	}
	return ctx, leave, true
}

// stop refuses all future loaders and cancels every in-flight one:
// each interrupted fill unwinds through its reservation-release path
// on its own — nothing waits for it here.
func (c *coalescer) stop() {
	c.mu.Lock()
	c.stopped = true
	for _, cancel := range c.cancels {
		cancel()
	}
	c.mu.Unlock()
}

// fillSync fills name synchronously: the request waits for the read and
// is then served from RAM. Concurrent sync misses for the same key
// coalesce — the singleflight leader performs the one origin read, and
// every waiter receives the shared entry, each stamped with its own
// caller's decision (MISS for an uncached path, STALE after a
// revalidation mismatch — the decision describes the request, not the
// fill). A
// fill that produced no entry (hard-cap refusal, the file grew
// mid-read, a failed origin read) falls back to streaming each caller
// its own origin copy (BYPASS): waiters never share a streaming
// handle, because a handle belongs to exactly one response.
func (s *FileServer) fillSync(ctx context.Context, name, urlPath string, decision domain.Decision, plan fillPlan) (ServeFile, error) {
	v, err, _ := s.fills.sync.Do(name, func() (any, error) {
		// Another request may have filled the key between this
		// caller's lookup miss and the singleflight window.
		if entry, ok := s.cache.Lookup(name); ok {
			return entry, nil
		}
		// Sync fills are shared by the singleflight and independent of any
		// one caller's request context; pace with background so the fill
		// completes once started (the 64KiB quantum bounds shutdown waits).
		f, err := s.openOrigin(context.Background(), name)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
		}
		entry, stored, ferr := s.fillEntry(name, f, plan)
		f.Close() // Fill never closes the caller's handle (ticket 03); this fill owns it
		s.cache.RecordFill(domain.FillSync)
		if plan.modeForced {
			s.cache.RecordRuleDecision(domain.RuleForcedFill)
		}
		if ferr != nil {
			return nil, ferr
		}
		if !stored {
			return nil, errFillNotStored
		}
		return entry, nil
	})
	if err == nil {
		return fromEntry(v.(*domain.Entry), decision), nil
	}
	if errors.Is(err, ErrNotFound) {
		return ServeFile{}, err // the origin vanished under the request
	}
	// No shared entry: stream this caller's own origin copy.
	return s.streamOrigin(ctx, name, urlPath)
}

// fillAsync answers a large miss immediately: the caller streams its
// own origin copy (BYPASS — first byte ≈ the file open) while at most
// one background loader per key fills the entry; a subsequent request
// hits RAM. A refused reservation silently drops the fill — the client
// already got its streamed copy (ADR-0002).
func (s *FileServer) fillAsync(ctx context.Context, name, urlPath string, plan fillPlan) (ServeFile, error) {
	s.spawnLoader(name, plan)
	return s.streamOrigin(ctx, name, urlPath)
}

// spawnLoader starts the one background loader for name while none
// is already running: the singleflight window is the whole load, so
// concurrent misses for the same key share it. The result channel is
// dropped on purpose — its buffered send never blocks, and a streaming
// client never waits for a background fill (PLAN, coalescing
// semantics: singleflight dedupes only the spawn).
func (s *FileServer) spawnLoader(name string, plan fillPlan) {
	_ = s.fills.async.DoChan(name, func() (any, error) {
		ctx, leave, ok := s.fills.loaderEnter()
		if !ok {
			return nil, nil // shutting down: no new loads
		}
		defer leave()
		s.load(ctx, name, plan)
		return nil, nil
	})
}

// load is one background fill: the same reserve-before-read pipeline
// as the sync path, run detached from any request. The handle is
// wrapped so Shutdown's cancellation stops the fill mid-read.
func (s *FileServer) load(ctx context.Context, name string, plan fillPlan) {
	f, err := s.openOrigin(ctx, name)
	if err != nil {
		return // the origin vanished; the next miss may retry
	}
	_, _, _ = s.fillEntry(name, &cancelableFile{File: f, ctx: ctx}, plan) // stored, silently dropped (reservation refused), or cancelled by shutdown
	f.Close()
	s.cache.RecordFill(domain.FillAsync)
	if plan.modeForced {
		s.cache.RecordRuleDecision(domain.RuleForcedFill)
	}
}

// cancelableFile races each Read against the loader context's
// cancellation: Shutdown must stop a background fill mid-read (the
// spec's "cancel async fills"), and an origin read is not otherwise
// interruptible. A read that loses the race reports the context error
// and the fill pipeline unwinds through its normal
// reservation-release path; the abandoned read completes on its own
// (a regular-file read is bounded by its reservation) and its bytes
// are discarded — nothing waits on it. Only the async loader path
// wraps its handle: sync fills belong to their requests, which the
// HTTP drain deadline governs.
type cancelableFile struct {
	domain.File
	ctx context.Context
}

func (f *cancelableFile) Read(p []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		n, err := f.File.Read(p)
		ch <- result{n, err}
	}()
	select {
	case r := <-ch:
		return r.n, r.err
	case <-f.ctx.Done():
		return 0, f.ctx.Err()
	}
}

// fillEntry executes one fill of name from its open handle through
// the cache's reserve-before-read pipeline, honoring the plan: a
// `cache: always` fill routes through forced admission, which waives
// the retention admission test — and if the hard cap refuses it
// (ErrCapRefused, never overridable), counts the warn and reports the
// fill as not stored so the caller falls back to streaming. A
// reservation-budget refusal (ErrReservationRefused) also falls back
// to streaming, but is not a hard-cap refusal: its own aggregate
// counter is incremented by the cache and no always-cap refusal is
// recorded.
func (s *FileServer) fillEntry(name string, f domain.File, plan fillPlan) (*domain.Entry, bool, error) {
	if !plan.admitForced {
		return s.cache.Fill(name, f)
	}
	entry, stored, err := s.cache.FillAlways(name, f)
	switch {
	case errors.Is(err, domain.ErrReservationRefused):
		return nil, false, nil // reservation budget reached: stream (BYPASS)
	case errors.Is(err, domain.ErrCapRefused):
		s.cache.RecordRuleDecision(domain.RuleAlwaysCapRefusal)
		return nil, false, nil // the cap is never overridable: stream (BYPASS)
	case err != nil:
		return nil, false, err
	case stored:
		s.cache.RecordRuleDecision(domain.RuleForcedAdmission)
	}
	return entry, stored, nil
}

// Shutdown stops the fill machinery: new background loaders are
// refused, and every in-flight loader is cancelled — the spec's
// shutdown decision ("cancel async fills") — so an interrupted fill
// unwinds through its reservation-release path without Shutdown ever
// waiting on an origin read, stalled or not. Call it after the HTTP
// servers have drained (app.Run): request goroutines are the only
// loader spawners, so nothing new can start from here.
func (s *FileServer) Shutdown() {
	s.fills.stop()
}
