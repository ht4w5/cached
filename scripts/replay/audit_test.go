// Audit-mode test: the parallel legacy-unmasked sketch used by
// -sketch-audit must count polluted even-cell writes, uint8 wraps, and
// estimate divergences exactly.
package main

import "testing"

func TestSketchAuditCountsPollutedWritesAndEstimateDiffs(t *testing.T) {
	var a sketchAudit
	s := newSketch(4, 1<<20, &a)
	for r := range s.rows {
		for i := range s.rows[r] {
			s.rows[r][i] = 0x50
			s.buggy[r][i] = 0x50
		}
	}
	// h=0 with width 4 hits even cells in rows 0/2 (odd neighbor nibble
	// 5 => polluted) and odd cells in rows 1/3 (no pollution).
	s.add(0, 1)
	if a.writes != 4 || a.evenWrites != 2 || a.polluted != 2 || a.wraps != 0 {
		t.Fatalf("write audit = %+v, want writes=4 even=2 polluted=2 wraps=0", a)
	}
	// Masked sketch: even rows low nibble 1, odd rows high nibble 6;
	// estimate min = 1. Legacy sketch saturated the polluted cells to 15,
	// so its estimate min = 6 => one over-counting difference of 5.
	if est := s.estimate(0); est != 1 {
		t.Fatalf("masked estimate = %d, want 1", est)
	}
	if a.checks != 1 || a.diffs != 1 || a.over != 1 || a.under != 0 || a.maxDiff != 5 {
		t.Fatalf("estimate audit = %+v, want checks=1 diffs=1 over=1 under=0 maxDiff=5", a)
	}

	// uint8 wrap in the legacy add: 0xF1 + 0x0F wraps to 0x00 instead of
	// saturating to 15, proving the under-count path is counted.
	var w sketchAudit
	b := byte(0xF1)
	w.recordWrite(&b, 0, 0x0F)
	if w.writes != 1 || w.evenWrites != 1 || w.polluted != 1 || w.wraps != 1 {
		t.Fatalf("wrap audit = %+v, want writes=1 even=1 polluted=1 wraps=1", w)
	}
	if b != 0xF0 {
		t.Fatalf("wrapped legacy byte = %#x, want 0xF0 (low nibble 0, odd nibble preserved)", b)
	}
}
