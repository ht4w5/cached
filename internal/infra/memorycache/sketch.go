package memorycache

// countMinSketch is the approximate frequency table over every
// requested path, rejected ones included (GLOSSARY: Sketch): 4 rows
// of 2^widthBits 4-bit counters, two packed per byte. A key hashes to
// one cell per row; the estimate is the minimum over the rows, so
// hash collisions can only ever over-count a key, never under-count
// it — the admission test stays conservative.
//
// Aging is periodic halving: every weighted increment counts toward
// the next halving, and when the additions since the last one reach
// the configured aging threshold, every counter is halved. At that
// pace an average cell absorbs ~0.5 additions per cycle, so a key
// nobody requests decays to zero within a few cycles, while a key
// still being requested re-accumulates faster than the halving removes
// — the sketch approximates a sliding window of popularity instead of
// the all-time counts that saturate a plain LFU. The aging threshold is
// an explicit knob (`cache.sketch_aging_adds`, defaulting to the legacy
// width-derived `2^(width+1)` when zero) decoupled from `width_bits`, so
// sketch width now controls collision accuracy independently of aging.
//
// All methods run under the owning shard's lock; nothing here needs
// atomics of its own.
type countMinSketch struct {
	rows      [4][]byte // packed counters, low nibble = even cell, high = odd
	mask      uint64    // cells-per-row minus one (a power of two)
	agingAdds uint64    // weighted additions per halving (0 -> cells/2 legacy)
	adds      uint64    // weighted additions since the last halving
}

// goldenRatio spreads one hash across the rows: multiplying an odd
// constant by the row index steps the cell index decorrelated amounts
// per row, the standard count-min layout.
const goldenRatio = 0x9E3779B97F4A7C15

func newCountMinSketch(widthBits int, agingAdds uint64) countMinSketch {
	cells := uint64(1) << widthBits
	if agingAdds == 0 {
		// Legacy width-derived pace: width also moved the aging
		// threshold (cells/2 = 2^width+1 weighted additions).
		agingAdds = (cells * 4) / 2
	}
	s := countMinSketch{
		mask:      cells - 1,
		agingAdds: agingAdds,
	}
	for i := range s.rows {
		s.rows[i] = make([]byte, cells/2)
	}
	return s
}

// add increments key's counters by inc, saturating at 15, and counts
// the increment toward the next halving.
func (s *countMinSketch) add(key string, inc uint8) {
	h := hash64(key)
	for r := uint64(0); r < 4; r++ {
		idx := (h + r*goldenRatio) & s.mask
		b := &s.rows[r][idx>>1]
		shift := (idx & 1) * 4
		// Mask the target nibble before adding: the other half of
		// the byte belongs to the neighboring cell and must not leak
		// into this cell's increment (even at shift 0).
		v := ((*b >> shift) & 0x0F) + inc
		if v > 0x0F {
			v = 0x0F
		}
		*b = (*b &^ (0x0F << shift)) | (v << shift)
	}
	s.adds += uint64(inc)
	if s.adds >= s.agingAdds {
		s.halve()
		s.adds = 0
	}
}

// estimate returns key's approximate weighted access count.
func (s *countMinSketch) estimate(key string) uint8 {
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

// halve halves every counter, rounding down: yesterday's popularity
// ages out (user story 9).
func (s *countMinSketch) halve() {
	for _, row := range s.rows {
		for i, b := range row {
			// Both nibbles shift toward zero; the mask drops the bit
			// that leaks across the nibble boundary.
			row[i] = (b >> 1) & 0x77
		}
	}
}

// hash64 is FNV-1a with a final avalanche step, giving the sketch's
// cell indices a well-spread 64-bit value even for short keys.
func hash64(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 29
	return h
}
