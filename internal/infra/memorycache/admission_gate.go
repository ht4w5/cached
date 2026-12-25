package memorycache

import (
	"fmt"
	"time"
)

// Fixed-window minimum-access admission gate defaults and bounds.
const (
	// DefaultMinAccesses is the gate default: disabled, matching the
	// pre-gate behavior where the first request to an uncached path may
	// fill it. Values 0 and 1 disable the gate; 2..15 enable it.
	DefaultMinAccesses = 0
	// MaxMinAccesses bounds the gate: counters are 4-bit and saturate
	// at 15, so a threshold above 15 could never open.
	MaxMinAccesses = 15
	// DefaultAccessWindow is the tumbling-window length when unset.
	DefaultAccessWindow = 5 * time.Minute
	// gateSketchWidthBits is the cache-wide sketch budget for the gate
	// (split across shards like the W-TinyLFU sketch): two rotating
	// banks of 4 rows × 2^width 4-bit counters, ~16MiB total at the
	// default cache-wide width regardless of shard count.
	gateSketchWidthBits = 22
)

// gateOptions is one cache's resolved minimum-access gate settings.
type gateOptions struct {
	enabled     bool
	minAccesses uint8
	window      time.Duration
	widthBits   int
	now         func() time.Time
}

// resolveAdmissionGate validates the gate options and fills defaults.
// Zero AccessWindow selects DefaultAccessWindow; nil Now selects
// time.Now.
func resolveAdmissionGate(o Options) (gateOptions, error) {
	if o.MinAccesses < 0 || o.MinAccesses > MaxMinAccesses {
		return gateOptions{}, fmt.Errorf("cache min_accesses must be %d..%d (got %d)",
			0, MaxMinAccesses, o.MinAccesses)
	}
	window := o.AccessWindow
	if window < 0 {
		return gateOptions{}, fmt.Errorf("cache access_window must not be negative (got %v)", o.AccessWindow)
	}
	if window == 0 {
		window = DefaultAccessWindow
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	g := gateOptions{
		enabled:     o.MinAccesses >= 2,
		minAccesses: uint8(o.MinAccesses),
		window:      window,
		widthBits:   sketchWidthFor(gateSketchWidthBits, o.Shards),
		now:         now,
	}
	return g, nil
}

// newGate allocates one shard's gate counter; nil when disabled.
func (g gateOptions) newGate() *accessGate {
	if !g.enabled {
		return nil
	}
	return newAccessGate(g.minAccesses, g.window, g.widthBits, g.now)
}

// accessGate is one shard's fixed-window access counter: two rotating
// banks of a 4-row, 4-bit saturating count-min sketch (weight 1 per
// request). The current bank counts requests in the tumbling window
// floor(unixNano/window); on an epoch change the next bank is cleared
// lazily and becomes current, so counts reset at the boundary and no
// per-key map grows over time.
type accessGate struct {
	minAccesses uint8
	window      time.Duration
	now         func() time.Time
	banks       [2]gateSketch
	active      uint8
	epoch       int64
	initialized bool
}

// gateSketch is a 4-row packed 4-bit saturating count-min sketch with
// no aging: its owning gate clears the bank at each window rotation.
type gateSketch struct {
	rows [4][]byte
	mask uint64
}

func newGateSketch(widthBits int) gateSketch {
	cells := uint64(1) << widthBits
	s := gateSketch{mask: cells - 1}
	for i := range s.rows {
		s.rows[i] = make([]byte, cells/2)
	}
	return s
}

// add increments key's counters by one, saturating each nibble at 15.
// The target nibble is masked before adding so the neighboring cell
// sharing the byte never leaks into this increment.
func (s *gateSketch) add(key string) {
	h := hash64(key)
	for r := uint64(0); r < 4; r++ {
		idx := (h + r*goldenRatio) & s.mask
		b := &s.rows[r][idx>>1]
		shift := (idx & 1) * 4
		v := ((*b >> shift) & 0x0F) + 1
		if v > 0x0F {
			v = 0x0F
		}
		*b = (*b &^ (0x0F << shift)) | (v << shift)
	}
}

// estimate returns the minimum over the four rows: collisions can only
// over-count a key, never under-count it.
func (s *gateSketch) estimate(key string) uint8 {
	h := hash64(key)
	est := uint8(0x0F)
	for r := uint64(0); r < 4; r++ {
		idx := (h + r*goldenRatio) & s.mask
		v := (s.rows[r][idx>>1] >> ((idx & 1) * 4)) & 0x0F
		if v < est {
			est = v
		}
	}
	return est
}

// clear zeroes every counter for reuse at the next window.
func (s *gateSketch) clear() {
	for _, row := range s.rows {
		clear(row)
	}
}

func newAccessGate(minAccesses uint8, window time.Duration, widthBits int, now func() time.Time) *accessGate {
	g := &accessGate{
		minAccesses: minAccesses,
		window:      window,
		now:         now,
	}
	g.banks[0] = newGateSketch(widthBits)
	g.banks[1] = newGateSketch(widthBits)
	return g
}

// epochFor returns floor(unixNano/window), the tumbling bucket index
// aligned to multiples of window since the Unix epoch. Go's integer
// division truncates toward zero, so pre-epoch times step down once.
func epochFor(now time.Time, window time.Duration) int64 {
	n := now.UnixNano()
	w := int64(window)
	q := n / w
	if n < 0 && n%w != 0 {
		q--
	}
	return q
}

// allow records one access of key and reports whether its count in the
// current fixed window has reached the threshold. Caller holds the
// owning shard's lock.
func (g *accessGate) allow(key string) bool {
	epoch := epochFor(g.now(), g.window)
	if !g.initialized {
		g.initialized = true
		g.epoch = epoch
		g.active = 0
	} else if epoch != g.epoch {
		if epoch == g.epoch+1 {
			next := g.active ^ 1
			g.banks[next].clear()
			g.active = next
		} else {
			// A gap (or clock step backwards): no old count can apply.
			g.banks[0].clear()
			g.banks[1].clear()
			g.active = 0
		}
		g.epoch = epoch
	}
	bank := &g.banks[g.active]
	bank.add(key)
	return bank.estimate(key) >= g.minAccesses
}
