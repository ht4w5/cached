package memorycache

import (
	"testing"

	"github.com/ht4w5/cached/internal/domain"
)

// TestGreedyDensityAdmissionUsesFullEvictionSet proves the production
// admission test compares the candidate against the whole eviction set,
// not only the single segment-tail victim: the tail has a much hotter
// estimate, but the second victim is large and cold, so the candidate
// wins on estimated byte value per accounted byte.
func TestGreedyDensityAdmissionUsesFullEvictionSet(t *testing.T) {
	p := newWTinyLFU(2000, retentionOptions{
		windowRatio:     0.01,
		protectedRatio:  0.80,
		sketchWidthBits: 22,
		weight:          domain.WeightRequests,
	})

	hotSmall := &domain.Entry{Key: "a", Size: 1}
	coldLarge := &domain.Entry{Key: "b", Size: 1400}
	// List front -> back; the tail (hotSmall) is the legacy single victim.
	hotEl := p.probation.PushFront(hotSmall)
	coldEl := p.probation.PushFront(coldLarge)
	p.nodes[hotSmall] = &wtnode{seg: segProbation, el: hotEl, accounted: 300}
	p.nodes[coldLarge] = &wtnode{seg: segProbation, el: coldEl, accounted: 1700}
	p.probationBytes = 2000

	p.sketch.add(hotSmall.Key, 9)
	p.sketch.add(coldLarge.Key, 1)
	p.sketch.add("c", 2) // Admit adds one more request (requests weight)

	if got := p.sketch.estimate(hotSmall.Key); got != 9 {
		t.Fatalf("hotSmall estimate = %d, want 9", got)
	}
	if got := p.sketch.estimate(coldLarge.Key); got != 1 {
		t.Fatalf("coldLarge estimate = %d, want 1", got)
	}
	if got := p.sketch.estimate("c"); got != 2 {
		t.Fatalf("candidate estimate = %d, want 2", got)
	}
	if p.Victim() != hotSmall {
		t.Fatalf("legacy victim = %v, want hotSmall", p.Victim())
	}

	// Both entries must be evicted to fit 1500 accounted bytes (quota
	// 2000). Old single-victim compare (3 > 9) rejects; greedy density
	// vs the full set admits.
	if !p.Admit("c", 1500) {
		t.Fatal("Admit rejected a candidate that beats the full eviction set")
	}
}
