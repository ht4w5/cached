// coalesce.go holds the fill-mode machinery of the serving use case
// (GLOSSARY: Fill, Loader): per-key singleflight for the fill modes,
// the background-loader lifecycle, and the graceful-shutdown drain.
// The two modes coalesce differently:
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
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"golang.org/x/sync/singleflight"
)

// coalescer deduplicates concurrent fill work per key, per mode.
type coalescer struct {
	sync  singleflight.Group
	async singleflight.Group

	// Background-loader bookkeeping: the in-flight count and the
	// stopped flag share one lock, so Shutdown can never miss a loader
	// that has not yet been counted (a WaitGroup would race an Add
	// landing while Wait runs).
	mu      sync.Mutex
	loaders int
	stopped bool
}

// loaderEnter registers one starting loader and reports whether it may
// run; after Shutdown it refuses.
func (c *coalescer) loaderEnter() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return false
	}
	c.loaders++
	return true
}

// loaderLeave unregisters one finished loader.
func (c *coalescer) loaderLeave() {
	c.mu.Lock()
	c.loaders--
	c.mu.Unlock()
}

// loaderCount snapshots the in-flight loader count.
func (c *coalescer) loaderCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loaders
}

// stop refuses all future loaders.
func (c *coalescer) stop() {
	c.mu.Lock()
	c.stopped = true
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
func (s *FileServer) fillSync(name, urlPath string, decision domain.Decision, plan fillPlan) (ServeFile, error) {
	v, err, _ := s.fills.sync.Do(name, func() (any, error) {
		// Another request may have filled the key between this
		// caller's lookup miss and the singleflight window.
		if entry, ok := s.cache.Lookup(name); ok {
			return entry, nil
		}
		f, err := s.src.Open(name)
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
	return s.streamOrigin(name, urlPath)
}

// fillAsync answers a large miss immediately: the caller streams its
// own origin copy (BYPASS — first byte ≈ the file open) while at most
// one background loader per key fills the entry; a subsequent request
// hits RAM. A refused reservation silently drops the fill — the client
// already got its streamed copy (ADR-0002).
func (s *FileServer) fillAsync(name, urlPath string, plan fillPlan) (ServeFile, error) {
	s.spawnLoader(name, plan)
	return s.streamOrigin(name, urlPath)
}

// spawnLoader starts the one background loader for name while none
// is already running: the singleflight window is the whole load, so
// concurrent misses for the same key share it. The result channel is
// dropped on purpose — its buffered send never blocks, and a streaming
// client never waits for a background fill (PLAN, coalescing
// semantics: singleflight dedupes only the spawn).
func (s *FileServer) spawnLoader(name string, plan fillPlan) {
	_ = s.fills.async.DoChan(name, func() (any, error) {
		if !s.fills.loaderEnter() {
			return nil, nil // shutting down: no new loads
		}
		defer s.fills.loaderLeave()
		s.load(name, plan)
		return nil, nil
	})
}

// load is one background fill: the same reserve-before-read pipeline
// as the sync path, run detached from any request.
func (s *FileServer) load(name string, plan fillPlan) {
	f, err := s.src.Open(name)
	if err != nil {
		return // the origin vanished; the next miss may retry
	}
	_, _, _ = s.fillEntry(name, f, plan) // stored, or silently dropped (reservation refused)
	f.Close()
	s.cache.RecordFill(domain.FillAsync)
	if plan.modeForced {
		s.cache.RecordRuleDecision(domain.RuleForcedFill)
	}
}

// fillEntry executes one fill of name from its open handle through
// the cache's reserve-before-read pipeline, honoring the plan: a
// `cache: always` fill routes through forced admission, which waives
// the retention admission test — and if the hard cap refuses it
// (ErrCapRefused, never overridable), counts the warn and reports the
// fill as not stored so the caller falls back to streaming.
func (s *FileServer) fillEntry(name string, f domain.File, plan fillPlan) (*domain.Entry, bool, error) {
	if !plan.admitForced {
		return s.cache.Fill(name, f)
	}
	entry, stored, err := s.cache.FillAlways(name, f)
	switch {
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

// Shutdown stops the fill machinery: new background loaders are refused
// and in-flight loaders are drained until ctx expires. A loader's
// origin read is bounded by its reservation, so draining terminates on
// its own; the deadline exists for pathological origins. Call it after
// the HTTP server has drained (app.Run): request goroutines are the
// only loader spawners, so the in-flight count can only fall from here.
func (s *FileServer) Shutdown(ctx context.Context) error {
	s.fills.stop()
	for {
		if s.fills.loaderCount() == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}
