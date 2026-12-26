package memorycache

import (
	"container/list"
	"fmt"
	"math/bits"

	"github.com/ht4w5/cached/internal/domain"
)

// Retention defaults and bounds (ADR-0001). The defaults match the
// spec's YAML prototype; the bounds keep typos from building absurd
// structures at startup.
const (
	// DefaultWindowRatio is the window's share of the shard quota: the
	// small burst absorber that receives all new entries.
	DefaultWindowRatio = 0.01
	// DefaultProtectedRatio is the protected share of the main space;
	// probation gets the rest.
	DefaultProtectedRatio = 0.80
	// DefaultSketchWidthBits sizes the cache-wide sketch: 4 rows ×
	// 2^bits 4-bit counters packed two per byte, so the total footprint
	// is ~2^(bits+1) bytes regardless of the shard count (each shard's
	// sketch is given width_bits - ceil(log2(shards))): ~16MiB at 23.
	// Width is collision accuracy only: the halving pace is the
	// separate SketchAgingAdds knob, so widening does not slow aging.
	DefaultSketchWidthBits = 23
	// DefaultSketchAgingAdds is the explicit per-shard weighted-addition
	// threshold between halvings (1 << 20 = 1,048,576). Chosen by the
	// 64 GiB replay sweep: decoupled from sketch width so width is a
	// pure collision-accuracy knob; zero keeps the legacy width-derived
	// cells/2 pace for callers that explicitly opt into it.
	DefaultSketchAgingAdds uint64 = 1 << 20
	// MaxSketchAgingAdds bounds the knob so a typo cannot disable aging
	// for practical purposes.
	MaxSketchAgingAdds uint64 = 1 << 62

	// MinSketchWidthBits keeps the sketch wide enough to be a sketch at
	// all; MaxSketchWidthBits keeps a typo from allocating gibibytes.
	MinSketchWidthBits = 4
	MaxSketchWidthBits = 30
)

// WeightUnit is the traffic unit of the byte-weighted sketch
// increments (ADR-0001): 64KiB per unit. Exported so the offline
// replay simulator (scripts/replay) single-sources the policy
// contract instead of copying the constant.
const WeightUnit = 1 << 16

// retentionOptions is one cache's resolved retention configuration.
type retentionOptions struct {
	windowRatio     float64
	protectedRatio  float64
	sketchWidthBits int    // effective, per-shard width
	sketchAgingAdds uint64 // 0 = legacy cells/2; explicit threshold otherwise
	weight          domain.AdmissionWeight
}

// resolveRetention validates Options' retention fields, filling in the
// defaults for zero values so the cache-core callers (Options{Cap,
// Shards}) keep building unchanged.
func resolveRetention(o Options) (retentionOptions, error) {
	ro := retentionOptions{
		windowRatio:     o.WindowRatio,
		protectedRatio:  o.ProtectedRatio,
		sketchWidthBits: o.SketchWidthBits,
		sketchAgingAdds: o.SketchAgingAdds,
		weight:          o.AdmissionWeight,
	}
	if ro.windowRatio == 0 {
		ro.windowRatio = DefaultWindowRatio
	} else if ro.windowRatio < 0 || ro.windowRatio >= 1 {
		return ro, fmt.Errorf("cache window_ratio must be between 0 and 1 exclusive (got %g)", o.WindowRatio)
	}
	if ro.protectedRatio == 0 {
		ro.protectedRatio = DefaultProtectedRatio
	} else if ro.protectedRatio < 0 || ro.protectedRatio > 1 {
		return ro, fmt.Errorf("cache protected_ratio must be between 0 and 1 inclusive (got %g)", o.ProtectedRatio)
	}
	if ro.sketchWidthBits == 0 {
		ro.sketchWidthBits = DefaultSketchWidthBits
	} else if ro.sketchWidthBits < MinSketchWidthBits || ro.sketchWidthBits > MaxSketchWidthBits {
		return ro, fmt.Errorf("cache sketch_width_bits must be %d..%d (got %d)",
			MinSketchWidthBits, MaxSketchWidthBits, o.SketchWidthBits)
	}
	if o.SketchAgingAdds > MaxSketchAgingAdds {
		return ro, fmt.Errorf("cache.sketch_aging_adds: invalid threshold %d (want 0..%d; 0 = legacy width-derived cells/2)",
			o.SketchAgingAdds, MaxSketchAgingAdds)
	}
	switch ro.weight {
	case "":
		ro.weight = domain.WeightBytes
	case domain.WeightRequests, domain.WeightBytes, domain.WeightHybrid:
	default:
		return ro, fmt.Errorf("cache admission_weight must be requests, bytes, or hybrid (got %q)", o.AdmissionWeight)
	}
	// The configured width sizes the cache-wide sketch; the per-shard
	// sketches share it (each shard sees about 1/shards of the keys).
	ro.sketchWidthBits = sketchWidthFor(ro.sketchWidthBits, o.Shards)
	return ro, nil
}

// segment identifies which ordered list one entry lives in.
type segment uint8

const (
	segWindow segment = iota
	segProbation
	segProtected
)

// wtnode is one entry's policy bookkeeping.
type wtnode struct {
	seg       segment
	el        *list.Element
	accounted int64
}

// wtinylfu is one shard's W-TinyLFU retention policy (ADR-0001): a
// small window LRU receives all new entries and absorbs bursts; the
// main space is a segmented LRU (probation/protected) a hit in
// probation promotes out of; eviction yields the window tail, then the
// probation tail, then the protected tail; and a candidate for a full
// shard must beat the victim's sketch estimate to be stored at all —
// the one-hit tail streams BYPASS while ultra-hot metadata stays
// permanently resident.
//
// Segment budgets are soft: the window hands its tail to main and
// protected demotes its tail to probation when over budget, but
// nothing is evicted for budget reasons alone — eviction stays
// demand-driven by the shard's reservation, in segment order.
type wtinylfu struct {
	quota  int64
	weight domain.AdmissionWeight
	sketch countMinSketch

	window    *list.List // front = most recent
	probation *list.List
	protected *list.List
	nodes     map[*domain.Entry]*wtnode

	windowBytes, probationBytes, protectedBytes int64
	windowBudget, protectedBudget               int64
}

// compile-time interface check.
var _ domain.Policy = (*wtinylfu)(nil)

func newWTinyLFU(quota int64, ro retentionOptions) *wtinylfu {
	p := &wtinylfu{
		quota:     quota,
		weight:    ro.weight,
		sketch:    newCountMinSketch(ro.sketchWidthBits, ro.sketchAgingAdds),
		window:    list.New(),
		probation: list.New(),
		protected: list.New(),
		nodes:     make(map[*domain.Entry]*wtnode),
	}
	p.windowBudget = int64(float64(quota) * ro.windowRatio)
	p.protectedBudget = int64(float64(quota-p.windowBudget) * ro.protectedRatio)
	return p
}

// Admit records the access — rejected candidates still count, so their
// next request ranks higher — then decides. Storing is free while the
// shard can hold the candidate without evicting anyone: the window
// absorbs it. Otherwise the greedy byte-density test compares the
// candidate's estimated byte value per accounted cache byte against
// the average of the full eviction set it would displace (estimated
// bytes = sketch estimate × origin size); each fill is judged against
// everything it evicts, not just the first victim. Reservations in
// flight are invisible here; the shard's reserve-before-read accounting
// stays the authority and refuses what this test let through.
func (p *wtinylfu) Admit(key string, accounted int64) bool {
	p.sketch.add(key, p.accessWeight(accounted))
	if p.held()+accounted <= p.quota {
		return true
	}
	return p.greedyDensityAdmit(key, accounted)
}

// greedyDensityAdmit walks the eviction order exactly as reserve would
// until the candidate fits, summing the estimated byte value and
// accounted bytes of every victim, and admits when the candidate's
// value density beats the eviction set's weighted average.
func (p *wtinylfu) greedyDensityAdmit(key string, accounted int64) bool {
	candSize := accounted - int64(len(key)) - domain.EntryOverhead
	if candSize < 0 {
		candSize = 0
	}
	candVal := float64(p.sketch.estimate(key)) * float64(candSize)

	var victimVal, victimBytes float64
	evicted := int64(0)
	anyVictim := false
	done := false
	visit := func(l *list.List) {
		for el := l.Back(); el != nil && !done; el = el.Prev() {
			if p.held()-evicted+accounted <= p.quota {
				done = true
				return
			}
			e := el.Value.(*domain.Entry)
			n := p.nodes[e]
			if n == nil {
				continue
			}
			anyVictim = true
			evicted += n.accounted
			victimVal += float64(p.sketch.estimate(e.Key)) * float64(e.Size)
			victimBytes += float64(n.accounted)
		}
	}
	visit(p.window)
	if !done {
		visit(p.probation)
	}
	if !done {
		visit(p.protected)
	}
	if !anyVictim {
		return true // nothing stored to evict; reserve will cap-refuse
	}
	if victimBytes <= 0 || accounted <= 0 {
		return true
	}
	return candVal/float64(accounted) > victimVal/victimBytes
}

// Insert adds a newly stored entry to the window — every new entry
// starts there (GLOSSARY: Window) — then hands the window's tail to
// the main space while the window is over budget.
func (p *wtinylfu) Insert(e *domain.Entry, accounted int64) {
	n := &wtnode{seg: segWindow, el: p.window.PushFront(e), accounted: accounted}
	p.nodes[e] = n
	p.windowBytes += accounted
	p.spill()
}

// spill graduates window-tail entries into probation while the window
// exceeds its budget. A tail at least as hot as main's own tail moves;
// a colder tail stays put and is the next eviction victim — the window
// keeps the junk a storm pushed into it, and main stays clean.
func (p *wtinylfu) spill() {
	for p.windowBytes > p.windowBudget && p.window.Len() > 0 {
		el := p.window.Back()
		cand := el.Value.(*domain.Entry)
		mainTail := p.mainTail()
		if mainTail != nil && p.sketch.estimate(cand.Key) < p.sketch.estimate(mainTail.Key) {
			return
		}
		n := p.nodes[cand]
		p.window.Remove(el)
		p.windowBytes -= n.accounted
		n.el = p.probation.PushFront(cand)
		n.seg = segProbation
		p.probationBytes += n.accounted
	}
}

// Touch records one access. A hit in probation is the promotion into
// protected (GLOSSARY: Probation/Protected); protected over budget
// demotes its tail back to probation.
func (p *wtinylfu) Touch(e *domain.Entry) {
	n, ok := p.nodes[e]
	if !ok {
		return
	}
	p.sketch.add(e.Key, p.accessWeight(n.accounted))
	switch n.seg {
	case segWindow:
		p.window.MoveToFront(n.el)
	case segProtected:
		p.protected.MoveToFront(n.el)
	case segProbation:
		p.probation.Remove(n.el)
		p.probationBytes -= n.accounted
		n.el = p.protected.PushFront(e)
		n.seg = segProtected
		p.protectedBytes += n.accounted
		// Keep protected within its budget: the tail demotes. The
		// just-promoted entry stays — it is at the front.
		for p.protectedBytes > p.protectedBudget && p.protected.Len() > 1 {
			el := p.protected.Back()
			demoted := el.Value.(*domain.Entry)
			dn := p.nodes[demoted]
			p.protected.Remove(el)
			p.protectedBytes -= dn.accounted
			dn.el = p.probation.PushFront(demoted)
			dn.seg = segProbation
			p.probationBytes += dn.accounted
		}
	}
}

// Remove forgets e: it was evicted, replaced, or invalidated.
func (p *wtinylfu) Remove(e *domain.Entry) {
	n, ok := p.nodes[e]
	if !ok {
		return
	}
	switch n.seg {
	case segWindow:
		p.window.Remove(n.el)
		p.windowBytes -= n.accounted
	case segProbation:
		p.probation.Remove(n.el)
		p.probationBytes -= n.accounted
	case segProtected:
		p.protected.Remove(n.el)
		p.protectedBytes -= n.accounted
	}
	delete(p.nodes, e)
}

// Victim returns the next entry to evict: the window tail, then the
// probation tail, then the protected tail — the freshest entries die
// first, the proven ones last.
func (p *wtinylfu) Victim() *domain.Entry {
	for _, l := range []*list.List{p.window, p.probation, p.protected} {
		if el := l.Back(); el != nil {
			return el.Value.(*domain.Entry)
		}
	}
	return nil
}

// Segment reports which ordered list e lives in. An untracked entry
// cannot occur through the shard's own flows (Insert tracks every
// stored entry, Remove forgets every removed one); the window answer
// keeps the report total for a caller that raced a removal.
func (p *wtinylfu) Segment(e *domain.Entry) domain.Segment {
	n, ok := p.nodes[e]
	if !ok {
		return domain.SegmentWindow
	}
	switch n.seg {
	case segProbation:
		return domain.SegmentProbation
	case segProtected:
		return domain.SegmentProtected
	default:
		return domain.SegmentWindow
	}
}

// KeysInEvictionOrder returns every tracked key in the order Victim
// would yield them, least valuable first: window tail→front, then
// probation tail→front, then protected tail→front. It is a snapshot
// for the entry-list persistence order.
func (p *wtinylfu) KeysInEvictionOrder() []string {
	keys := make([]string, 0, len(p.nodes))
	appendList := func(l *list.List) {
		for el := l.Back(); el != nil; el = el.Prev() {
			keys = append(keys, el.Value.(*domain.Entry).Key)
		}
	}
	appendList(p.window)
	appendList(p.probation)
	appendList(p.protected)
	return keys
}

// mainTail is the main space's own eviction candidate: the probation
// tail, or the protected tail when probation is empty.
func (p *wtinylfu) mainTail() *domain.Entry {
	if el := p.probation.Back(); el != nil {
		return el.Value.(*domain.Entry)
	}
	if el := p.protected.Back(); el != nil {
		return el.Value.(*domain.Entry)
	}
	return nil
}

// held is the accounted bytes of everything this policy tracks; it
// mirrors the shard's accounted counter, which mutates only under the
// same lock.
func (p *wtinylfu) held() int64 {
	return p.windowBytes + p.probationBytes + p.protectedBytes
}

// accessWeight is one access's sketch increment (ADR-0001). The
// accounted size stands in for the access's byte volume; increments
// are at least 1 so small files still rank, and the sketch saturates
// anything larger.
func (p *wtinylfu) accessWeight(accounted int64) uint8 {
	units := uint64(accounted / WeightUnit)
	switch p.weight {
	case domain.WeightBytes:
		if units == 0 {
			return 1
		}
		if units > 15 {
			units = 15
		}
		return uint8(units)
	case domain.WeightHybrid:
		if units == 0 {
			return 1
		}
		return uint8(min(uint64(bits.Len64(units)), 15)) // 1 + floor(log2)
	default: // domain.WeightRequests
		return 1
	}
}

// sketchWidthFor resolves the cache-wide sketch width into one
// per-shard width: each shard sees about 1/shards of the keys, so the
// per-shard sketches share the configured cell budget — the cache-wide
// footprint stays ~4 rows × 2^widthBits × 4 bits (~2^(widthBits+1)
// bytes, 8MiB at 22, 16MiB at 23 and 32MiB at 24) whatever the shard count, instead
// of multiplying it out.
//
// The resulting per-shard width (widthBits - ceil(log2(shards)), at
// least MinSketchWidthBits) is collision accuracy only when
// sketch_aging_adds is explicit; with the legacy zero value, width also
// moves the aging pace (cells/2 weighted additions). Prefer an explicit
// aging threshold when replaying width changes.
func sketchWidthFor(widthBits, shards int) int {
	if shards <= 1 {
		return widthBits
	}
	shift := uint(bits.Len(uint(shards - 1))) // ceil(log2(shards))
	w := widthBits - int(shift)
	if w < MinSketchWidthBits {
		w = MinSketchWidthBits
	}
	return w
}
