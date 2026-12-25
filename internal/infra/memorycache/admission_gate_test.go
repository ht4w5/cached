package memorycache

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fixedClock returns a clock function whose time the test can advance.
type fixedClock struct {
	now atomic.Int64 // UnixNano
}

func newFixedClock(t time.Time) *fixedClock {
	c := &fixedClock{}
	c.now.Store(t.UnixNano())
	return c
}

func (c *fixedClock) Time() time.Time { return time.Unix(0, c.now.Load()) }

func (c *fixedClock) advance(d time.Duration) { c.now.Add(int64(d)) }

func TestEpochForFloor(t *testing.T) {
	// Tumbling buckets use floor(unixNano/window), including before the
	// Unix epoch where integer division alone would truncate toward zero.
	cases := []struct {
		at   time.Time
		want int64
	}{
		{time.Unix(10, 0), 1},
		{time.Unix(9, 0), 0},
		{time.Unix(-1, 0), -1},
		{time.Unix(-10, 0), -1},
		{time.Unix(-11, 0), -2},
	}
	for _, tc := range cases {
		if got := epochFor(tc.at, 10*time.Second); got != tc.want {
			t.Errorf("epochFor(%v, 10s) = %d, want %d", tc.at, got, tc.want)
		}
	}
}

func TestAccessGateThresholdAndDisabled(t *testing.T) {
	// Threshold semantics: request N-1 is withheld, request N opens the
	// gate, and later requests in the same window stay open.
	clock := newFixedClock(time.Unix(1_700_000_000, 0))
	g := newAccessGate(3, 10*time.Second, 12, clock.Time)
	if g.allow("pool/a.deb") {
		t.Fatal("access 1: gate open, want closed below threshold 3")
	}
	if g.allow("pool/a.deb") {
		t.Fatal("access 2: gate open, want closed below threshold 3")
	}
	if !g.allow("pool/a.deb") {
		t.Fatal("access 3: gate closed, want open at threshold 3")
	}
	if !g.allow("pool/a.deb") {
		t.Fatal("access 4: gate closed, want open after threshold")
	}

	// 0 and 1 disable the gate: first access is allowed and no gate
	// storage is allocated.
	for _, min := range []int{0, 1} {
		opts, err := resolveAdmissionGate(Options{MinAccesses: min, Shards: 4})
		if err != nil {
			t.Fatalf("min_accesses=%d: %v", min, err)
		}
		if opts.enabled || opts.newGate() != nil {
			t.Errorf("min_accesses=%d: gate enabled, want disabled", min)
		}
	}
	c := newTestCache(t, Options{Cap: 1 << 20, Shards: 2, MinAccesses: 0})
	for i := 0; i < 5; i++ {
		if !c.RecordAccess("pool/a.deb") {
			t.Fatalf("disabled gate request %d: closed, want open", i+1)
		}
	}
	if c.shards[0].gate != nil || c.shards[1].gate != nil {
		t.Fatal("disabled gate allocated shard gate sketches")
	}
}

func TestAccessGateTumblingWindowBoundary(t *testing.T) {
	// Windows are tumbling and aligned to epoch multiples of the window.
	// 1_700_000_000 seconds is a multiple of 10 seconds.
	base := time.Unix(1_700_000_000, 0)
	clock := newFixedClock(base)
	g := newAccessGate(2, 10*time.Second, 12, clock.Time)

	if g.allow("pool/a.deb") {
		t.Fatal("window 1 access 1: open, want closed")
	}
	if !g.allow("pool/a.deb") {
		t.Fatal("window 1 access 2: closed, want open")
	}

	// Advance to the exact next bucket boundary: counts reset to zero,
	// so the first access of the new window is below threshold again.
	clock.advance(10 * time.Second)
	if g.allow("pool/a.deb") {
		t.Fatal("window 2 access 1: open, want closed after rotation")
	}
	// Still inside the second bucket: the second access reaches the
	// threshold and opens the gate.
	clock.advance(9 * time.Second)
	if !g.allow("pool/a.deb") {
		t.Fatal("window 2 access 2 after +19s: closed, want open at threshold 2")
	}
	// Crossing into the third bucket resets again.
	clock.advance(1 * time.Second)
	if g.allow("pool/a.deb") {
		t.Fatal("window 3 access 1: open, want closed")
	}
	if !g.allow("pool/a.deb") {
		t.Fatal("window 3 access 2: closed, want open")
	}

	// A multi-window gap clears both banks; stale counts never apply.
	clock.advance(50 * time.Second)
	if g.allow("pool/a.deb") {
		t.Fatal("after 5-window gap: open, want closed")
	}
}

func TestAccessGateCountsAreSaturatingAndNeverUndercount(t *testing.T) {
	clock := newFixedClock(time.Unix(1_700_000_000, 0))
	g := newAccessGate(15, 5*time.Minute, 4, clock.Time)
	key := "pool/saturate.deb"

	for i := 1; i <= 14; i++ {
		if g.allow(key) {
			t.Fatalf("access %d: open below threshold 15", i)
		}
	}
	if !g.allow(key) {
		t.Fatal("access 15: closed at threshold 15")
	}
	for i := 0; i < 30; i++ {
		if !g.allow(key) {
			t.Fatalf("saturated access %d: closed after threshold", i)
		}
	}
	bank := &g.banks[g.active]
	if got := bank.estimate(key); got != 15 {
		t.Errorf("estimate after saturation = %d, want 15", got)
	}
	// Packed counters stay within 4-bit nibbles (the neighboring nibble
	// never bleeds into an increment).
	h := hash64(key)
	for r := uint64(0); r < 4; r++ {
		idx := (h + r*goldenRatio) & bank.mask
		b := bank.rows[r][idx>>1]
		shift := (idx & 1) * 4
		if got := (b >> shift) & 0x0F; got != 15 {
			t.Fatalf("row %d cell %d nibble = %d, want saturated 15", r, idx, got)
		}
	}

	// A fresh key with collisions can only be over-counted, never
	// under-counted: its true count of 1 is a lower bound on estimate.
	other := "pool/other.deb"
	g.allow(other)
	if got := bank.estimate(other); got < 1 {
		t.Errorf("estimate of once-accessed key = %d, want >= 1 (never undercount)", got)
	}
}

func TestAccessGateConcurrentAccessRaceSafe(t *testing.T) {
	clock := newFixedClock(time.Unix(1_700_000_000, 0))
	c := newTestCache(t, Options{
		Cap:          1 << 20,
		Shards:       4,
		MinAccesses:  4,
		AccessWindow: time.Hour,
		Now:          clock.Time,
	})
	key := "pool/concurrent.deb"
	const workers = 32
	var allowed atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if c.RecordAccess(key) {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	// One key, no collisions: requests 1..3 are closed, 4..32 are open.
	if got, want := allowed.Load(), int64(workers-3); got != want {
		t.Errorf("allowed accesses = %d, want %d", got, want)
	}
	if !c.RecordAccess(key) {
		t.Error("subsequent access closed after threshold")
	}

	// Concurrent different keys and hits/lookups still run race-free.
	var wg2 sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg2.Add(1)
		go func(w int) {
			defer wg2.Done()
			for i := 0; i < 100; i++ {
				k := fmt.Sprintf("pool/key-%d-%d.deb", w, i%5)
				c.RecordAccess(k)
				c.Lookup(k)
			}
		}(w)
	}
	wg2.Wait()
}

func TestOptionsAdmissionGateValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts Options
		want string
	}{
		{"negative min_accesses", Options{Cap: 1 << 20, Shards: 1, MinAccesses: -1}, "min_accesses"},
		{"min_accesses above 15", Options{Cap: 1 << 20, Shards: 1, MinAccesses: 16}, "min_accesses"},
		{"negative access_window", Options{Cap: 1 << 20, Shards: 1, AccessWindow: -time.Second}, "access_window"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.opts)
			if err == nil {
				t.Fatal("New succeeded, want validation error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want naming %q", err, tt.want)
			}
		})
	}

	// Zero AccessWindow selects the documented 5m default; a valid gate
	// opens on the configured threshold.
	clock := newFixedClock(time.Unix(1_700_000_000, 0))
	c := newTestCache(t, Options{
		Cap: 1 << 20, Shards: 1,
		MinAccesses: 2, AccessWindow: 0, Now: clock.Time,
	})
	if c.shards[0].gate == nil || c.shards[0].gate.window != DefaultAccessWindow {
		t.Fatalf("zero access_window gate = %+v, want default %v", c.shards[0].gate, DefaultAccessWindow)
	}
	if c.RecordAccess("a") {
		t.Fatal("first access opened threshold-2 gate")
	}
	if !c.RecordAccess("a") {
		t.Fatal("second access did not open threshold-2 gate")
	}
}

func TestStatsAdmissionGatedCounts(t *testing.T) {
	c := newTestCache(t, Options{Cap: 1 << 20, Shards: 1, MinAccesses: 2})
	c.RecordAdmissionGated()
	c.RecordAdmissionGated()
	c.RecordAdmissionGated()
	if got := c.Stats().AdmissionGated; got != 3 {
		t.Errorf("AdmissionGated = %d, want 3", got)
	}
	c.RecordBypass(100)
	if st := c.Stats(); st.AdmissionGated != 3 || st.Bypasses != 1 || st.BytesServedFromDisk != 100 {
		t.Errorf("stats = %+v, want gate counter separate from bypass stats", st)
	}
}

// newTestCache is a small in-package helper mirroring the external test
// package's constructor.
func newTestCache(t *testing.T, opts Options) *Cache {
	t.Helper()
	c, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}
