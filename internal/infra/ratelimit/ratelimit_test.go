package ratelimit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Unix(1_700_000_000, 0)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestDisabledLimiterAndWrap(t *testing.T) {
	if New(0) != nil || New(-1) != nil {
		t.Fatalf("New(non-positive) must return nil")
	}
	var nilLimiter *Limiter
	if err := nilLimiter.Wait(context.Background(), 1); err != nil {
		t.Errorf("nil Wait = %v, want nil", err)
	}
	if got := nilLimiter.Stats(); got != (Stats{}) {
		t.Errorf("nil Stats = %+v, want zero", got)
	}

	f := &memFile{data: []byte("hello")}
	if got := Wrap(f, nil, context.Background()); got != f {
		t.Errorf("Wrap with nil limiter must return the original file")
	}
	if got := Wrap(nil, New(1), context.Background()); got != nil {
		t.Errorf("Wrap(nil file) = %v, want nil", got)
	}
}

func TestWaitReservationSpacingAndStats(t *testing.T) {
	clock := newFakeClock()
	var waits []time.Duration
	l := newWithHooks(1000, clock.now, func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		clock.advance(d)
		return nil
	})
	ctx := context.Background()

	if err := l.Wait(ctx, 400); err != nil {
		t.Fatalf("first Wait: %v", err)
	}
	if len(waits) != 0 {
		t.Fatalf("first reservation waited %v, want immediate", waits)
	}
	if err := l.Wait(ctx, 600); err != nil {
		t.Fatalf("second Wait: %v", err)
	}
	if err := l.Wait(ctx, 500); err != nil {
		t.Fatalf("third Wait: %v", err)
	}
	wantWaits := []time.Duration{400 * time.Millisecond, 600 * time.Millisecond}
	if len(waits) != len(wantWaits) {
		t.Fatalf("waits = %v, want %v", waits, wantWaits)
	}
	for i := range wantWaits {
		if waits[i] != wantWaits[i] {
			t.Errorf("wait[%d] = %v, want %v", i, waits[i], wantWaits[i])
		}
	}

	st := l.Stats()
	if st.LimitBytesPerSec != 1000 {
		t.Errorf("LimitBytesPerSec = %d, want 1000", st.LimitBytesPerSec)
	}
	if st.BytesTotal != 1500 {
		t.Errorf("BytesTotal = %d, want 1500", st.BytesTotal)
	}
	if st.ThrottledReads != 2 {
		t.Errorf("ThrottledReads = %d, want 2", st.ThrottledReads)
	}
	if st.WaitSecondsTotal != 1.0 {
		t.Errorf("WaitSecondsTotal = %v, want 1.0", st.WaitSecondsTotal)
	}
	if st.Waiting != 0 {
		t.Errorf("Waiting = %d, want 0", st.Waiting)
	}
}

func TestWaitCancellationAndWaitingGauge(t *testing.T) {
	clock := newFakeClock()
	entered := make(chan time.Duration, 1)
	release := make(chan struct{})
	l := newWithHooks(1000, clock.now, func(ctx context.Context, d time.Duration) error {
		entered <- d
		<-release
		return ctx.Err()
	})

	// Pre-canceled context returns before reserving anything.
	pre, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	if err := l.Wait(pre, 1000); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled Wait = %v, want context.Canceled", err)
	}
	if st := l.Stats(); st.BytesTotal != 0 || st.ThrottledReads != 0 {
		t.Fatalf("pre-canceled Wait moved stats: %+v", st)
	}

	// Occupy the first second without sleeping, then make the next wait block.
	if err := l.Wait(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	// The fake clock did not advance, so next is one second ahead.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Wait(ctx, 500) }()

	select {
	case d := <-entered:
		if d != time.Second {
			t.Errorf("blocked wait = %v, want 1s", d)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not enter sleep")
	}
	if st := l.Stats(); st.Waiting != 1 || st.ThrottledReads != 1 {
		t.Errorf("while waiting stats = %+v, want Waiting=1 ThrottledReads=1", st)
	}
	cancel()
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Wait = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled Wait did not return")
	}
	st := l.Stats()
	if st.Waiting != 0 {
		t.Errorf("Waiting after cancel = %d, want 0", st.Waiting)
	}
	if st.BytesTotal != 1000 {
		t.Errorf("BytesTotal = %d, want 1000 (canceled reservation not admitted)", st.BytesTotal)
	}
}

func TestWaitAggregateRateAcrossConcurrentReaders(t *testing.T) {
	const (
		rate    = 256 << 10 // 256KiB/s
		readers = 8
		each    = 16 << 10 // 16KiB each -> 128KiB total, 0.5s paced
	)
	l := New(rate)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	begin := time.Now()
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := l.Wait(context.Background(), each); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Wait: %v", err)
	}
	elapsed := time.Since(begin)
	// First chunk is immediate; the remaining seven reserve 7 * 62.5ms =
	// 437.5ms of spread. Allow scheduling slack below that.
	if elapsed < 400*time.Millisecond {
		t.Errorf("aggregate wait took %v, want >= 400ms for 128KiB at 256KiB/s", elapsed)
	}
	st := l.Stats()
	if st.BytesTotal != readers*each {
		t.Errorf("BytesTotal = %d, want %d", st.BytesTotal, readers*each)
	}
	if st.ThrottledReads != readers-1 {
		t.Errorf("ThrottledReads = %d, want %d", st.ThrottledReads, readers-1)
	}
	if st.WaitSecondsTotal <= 0 {
		t.Errorf("WaitSecondsTotal = %v, want > 0", st.WaitSecondsTotal)
	}
	if st.Waiting != 0 {
		t.Errorf("Waiting = %d, want 0", st.Waiting)
	}
}

func TestLimitedFileChunksReadsAndDelegates(t *testing.T) {
	clock := newFakeClock()
	l := newWithHooks(1<<30, clock.now, func(_ context.Context, d time.Duration) error {
		clock.advance(d)
		return nil
	})
	data := bytes.Repeat([]byte("abcdefgh"), 200*1024/8) // 200KiB
	base := &memFile{data: data, stat: domain.FileStat{Size: int64(len(data)), ModTime: time.Unix(42, 0)}}
	f := Wrap(base, l, context.Background())

	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("read back %d bytes matching original = false", len(got))
	}
	if base.maxRead > ReadQuantum {
		t.Errorf("underlying max read = %d, want <= quantum %d", base.maxRead, ReadQuantum)
	}
	if base.reads < 4 {
		t.Errorf("underlying reads = %d, want >= 4 for 200KiB in 64KiB chunks", base.reads)
	}

	// Seek, Stat, and Close delegate unchanged.
	if _, err := f.Seek(10, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	var buf [5]byte
	n, err := f.Read(buf[:])
	if err != nil {
		t.Fatalf("Read after Seek: %v", err)
	}
	if n != 5 || string(buf[:]) != "cdefg" {
		t.Errorf("Read after Seek = %q (%d), want %q", buf[:n], n, "cdefg")
	}
	st, err := f.Stat()
	if err != nil || st.Size != int64(len(data)) || !st.ModTime.Equal(time.Unix(42, 0)) {
		t.Errorf("Stat = (%+v, %v), want base metadata", st, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !base.closed {
		t.Errorf("Close did not reach underlying file")
	}

	// Zero-length reads do not charge the limiter.
	before := l.Stats().BytesTotal
	if n, err := f.Read(nil); n != 0 || err != nil {
		t.Errorf("zero-length Read = (%d, %v), want (0, nil)", n, err)
	}
	if after := l.Stats().BytesTotal; after != before {
		t.Errorf("zero-length Read charged %d bytes", after-before)
	}
}

func TestLimitedFileShortReadAndCancellation(t *testing.T) {
	// Short/EOF read: a 64KiB request against a 10-byte file returns 10
	// and may reserve the full requested quantum.
	clock := newFakeClock()
	l := newWithHooks(1<<30, clock.now, func(_ context.Context, d time.Duration) error {
		clock.advance(d)
		return nil
	})
	base := &memFile{data: []byte("0123456789")}
	f := Wrap(base, l, context.Background())
	var buf [ReadQuantum]byte
	n, err := f.Read(buf[:])
	if n != 10 || (err != nil && !errors.Is(err, io.EOF)) {
		t.Fatalf("short Read = (%d, %v), want (10, nil/EOF)", n, err)
	}
	if got := l.Stats().BytesTotal; got != ReadQuantum {
		t.Errorf("short Read reserved %d bytes, want %d", got, ReadQuantum)
	}

	// Blocked wait cancellation returns before reading the underlying file.
	clock2 := newFakeClock()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	blocking := newWithHooks(1000, clock2.now, func(ctx context.Context, _ time.Duration) error {
		entered <- struct{}{}
		<-release
		return ctx.Err()
	})
	if err := blocking.Wait(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	target := &memFile{data: []byte("must not be read")}
	ctx, cancel := context.WithCancel(context.Background())
	wrapped := Wrap(target, blocking, ctx)
	done := make(chan error, 1)
	var readBuf [1]byte
	go func() {
		_, err := wrapped.Read(readBuf[:])
		done <- err
	}()
	<-entered
	cancel()
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled wrapped Read = %v, want context.Canceled", err)
	}
	if target.reads != 0 {
		t.Errorf("underlying file read %d times after canceled wait, want 0", target.reads)
	}
}

type memFile struct {
	data    []byte
	off     int64
	stat    domain.FileStat
	closed  bool
	maxRead int
	reads   int
}

var _ domain.File = (*memFile)(nil)

func (f *memFile) Read(p []byte) (int, error) {
	f.reads++
	if len(p) > f.maxRead {
		f.maxRead = len(p)
	}
	if f.off >= int64(len(f.data)) {
		if len(p) == 0 {
			return 0, nil
		}
		return 0, io.EOF
	}
	n := copy(p, f.data[f.off:])
	f.off += int64(n)
	return n, nil
}

func (f *memFile) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = f.off + offset
	case io.SeekEnd:
		next = int64(len(f.data)) + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if next < 0 {
		return 0, errors.New("negative position")
	}
	f.off = next
	return next, nil
}

func (f *memFile) Stat() (domain.FileStat, error) { return f.stat, nil }

func (f *memFile) Close() error {
	f.closed = true
	return nil
}
