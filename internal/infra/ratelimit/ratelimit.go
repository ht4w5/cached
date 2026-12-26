// Package ratelimit provides the process-wide origin disk read rate limit:
// a shared leaky-bucket limiter and a domain.File wrapper that paces reads
// before they hit the disk while preserving context cancellation.
package ratelimit

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

// ReadQuantum bounds one limited Read so pacing stays smooth (and a
// canceled wait stays short) instead of issuing one huge disk read.
const ReadQuantum = 64 << 10

// Stats is one snapshot of the limiter's observation counters. A nil
// limiter (rate limit disabled) reports zeros with LimitBytesPerSec 0.
type Stats struct {
	LimitBytesPerSec int64   `json:"limit_bytes_per_sec"`
	BytesTotal       int64   `json:"bytes_total"`
	ThrottledReads   int64   `json:"throttled_reads"`
	WaitSecondsTotal float64 `json:"wait_seconds_total"`
	Waiting          int64   `json:"waiting"`
}

// Limiter caps aggregate origin read throughput at a fixed byte rate.
// Wait reserves future time under one mutex, so concurrent readers share
// the budget and the aggregate rate never exceeds bytesPerSec. A nil
// *Limiter is a valid disabled limiter for Wait and Stats.
type Limiter struct {
	bytesPerSec int64

	// Hooks are injectable for deterministic tests; production uses
	// time.Now and a context-aware timer.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error

	mu   sync.Mutex
	next time.Time // earliest time the next reserved byte may be read

	bytesTotal     atomic.Int64
	throttledReads atomic.Int64
	waitNanos      atomic.Int64
	waiting        atomic.Int64
}

// New builds a limiter for bytesPerSec. A non-positive rate disables the
// limit and returns nil, so callers can pass the nil limiter around and
// skip wrapping entirely.
func New(bytesPerSec int64) *Limiter {
	if bytesPerSec <= 0 {
		return nil
	}
	return newWithHooks(bytesPerSec, time.Now, sleepContext)
}

func newWithHooks(bytesPerSec int64, now func() time.Time, sleep func(context.Context, time.Duration) error) *Limiter {
	if bytesPerSec <= 0 {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepContext
	}
	return &Limiter{bytesPerSec: bytesPerSec, now: now, sleep: sleep}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Wait blocks until n bytes fit under the aggregate rate. It reserves a
// slot under the mutex (first arrival immediate, later arrivals queued),
// then sleeps until that slot arrives or ctx is canceled. A canceled
// reservation is not reclaimed: that only ever under-utilizes the rate,
// never exceeds it.
func (l *Limiter) Wait(ctx context.Context, n int64) error {
	if l == nil || n <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	d := time.Duration(float64(n) * float64(time.Second) / float64(l.bytesPerSec))
	if d <= 0 {
		d = time.Nanosecond
	}

	l.mu.Lock()
	now := l.now()
	start := now
	if l.next.After(start) {
		start = l.next
	}
	l.next = start.Add(d)
	l.mu.Unlock()

	wait := start.Sub(now)
	if wait <= 0 {
		l.bytesTotal.Add(n)
		return nil
	}

	l.throttledReads.Add(1)
	l.waiting.Add(1)
	defer l.waiting.Add(-1)

	waitStart := l.now()
	err := l.sleep(ctx, wait)
	elapsed := l.now().Sub(waitStart)
	if elapsed > 0 {
		l.waitNanos.Add(int64(elapsed))
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.bytesTotal.Add(n)
	return nil
}

// Stats returns a nil-safe snapshot of the limiter's configured rate and
// observation counters.
func (l *Limiter) Stats() Stats {
	if l == nil {
		return Stats{}
	}
	return Stats{
		LimitBytesPerSec: l.bytesPerSec,
		BytesTotal:       l.bytesTotal.Load(),
		ThrottledReads:   l.throttledReads.Load(),
		WaitSecondsTotal: float64(l.waitNanos.Load()) / float64(time.Second),
		Waiting:          l.waiting.Load(),
	}
}

// limitedFile wraps an origin file with the shared limiter. Each Read is
// capped to ReadQuantum, its byte budget is waited for before the disk
// read, and ReadSeekCloser/Stat are delegated unchanged.
type limitedFile struct {
	domain.File
	limiter *Limiter
	ctx     context.Context
}

var _ domain.File = (*limitedFile)(nil)

// Wrap returns f unchanged when l is nil (or f is nil); otherwise it wraps
// f so every Read is paced by l and honors ctx for the wait.
func Wrap(f domain.File, l *Limiter, ctx context.Context) domain.File {
	if f == nil || l == nil {
		return f
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return &limitedFile{File: f, limiter: l, ctx: ctx}
}

func (f *limitedFile) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return f.File.Read(p)
	}
	if len(p) > ReadQuantum {
		p = p[:ReadQuantum]
	}
	if err := f.limiter.Wait(f.ctx, int64(len(p))); err != nil {
		return 0, err
	}
	return f.File.Read(p)
}
