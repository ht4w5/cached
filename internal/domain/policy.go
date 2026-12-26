package domain

// AdmissionWeight selects how much one access adds to the retention
// policy's frequency sketch (ADR-0001): ranking purely by request
// count starves hot multi-GiB ISOs, so the increment can approximate
// the traffic an access generated instead. Sketch increments are
// saturating 4-bit additions; large increments simply saturate a hot
// key faster.
type AdmissionWeight string

const (
	// WeightRequests counts accesses: +1 each, the classic W-TinyLFU.
	WeightRequests AdmissionWeight = "requests"
	// WeightBytes counts traffic: +1 per 64KiB of entry size, at
	// least 1 per access. The default under the greedy byte-density
	// admission policy (replay-validated on two 24h windows).
	WeightBytes AdmissionWeight = "bytes"
	// WeightHybrid mixes both: 1 + log2(size/64KiB), at least 1 per
	// access. A fallback weighting for request-heavy or mixed regimes.
	WeightHybrid AdmissionWeight = "hybrid"
)

// AdmissionPolicy decides which candidates may enter the cache: it is
// called before any byte is reserved, so a rejected candidate never
// costs accounting work. The W-TinyLFU retention policy (ticket 04)
// implements it with a greedy byte-density frequency test against the
// full eviction set the fill would displace.
type AdmissionPolicy interface {
	// Admit reports whether a candidate (key, accounted bytes) may be
	// stored. It is called exactly once per fill attempt, under the
	// owning shard's lock, and must record the access in its frequency
	// bookkeeping even when rejecting — rejected candidates stream
	// (BYPASS) and still count, so their next request ranks higher.
	// Rejected candidates are not cached; the caller streams the
	// origin instead.
	Admit(key string, accounted int64) bool
}

// Evictor orders the entries of one shard and yields eviction
// victims. Implementations keep their own bookkeeping; the shard owns
// the key map and the byte accounting, so the eviction seam stays
// independent of both.
type Evictor interface {
	// Insert adds a newly stored entry to the retention order.
	Insert(e *Entry, accounted int64)

	// Touch records one access of e (recency or frequency bookkeeping;
	// the LRU moves it to the front, the W-TinyLFU bumps the sketch and
	// may promote it).
	Touch(e *Entry)

	// Remove forgets e: it was evicted, replaced, or invalidated.
	Remove(e *Entry)

	// Victim returns the next entry to evict — the tail of the
	// retention order — or nil when nothing is held.
	Victim() *Entry

	// Segment reports which ordered list e currently lives in — the
	// retention segment (window, probation, protected) the admin dump
	// shows. Must be called under the owning shard's lock.
	Segment(e *Entry) Segment

	// KeysInEvictionOrder returns the tracked entry keys in the order
	// Victim would yield them, least valuable first (window tail→front,
	// then probation, then protected). Used by the entry-list snapshot
	// so a restart prefills in retention priority order. Must be called
	// under the owning shard's lock.
	KeysInEvictionOrder() []string
}

// Policy is one shard's retention brain: admission plus the eviction
// order, implemented by a single object so an admission test can see
// the current victims. Ticket 03 shipped an always-admit LRU here;
// ticket 04 replaced it with the W-TinyLFU policy (ADR-0001) at this
// same seam — accounting and sharding untouched.
//
// All methods are called under the owning shard's lock; implementations
// must not call back into the cache.
type Policy interface {
	AdmissionPolicy
	Evictor
}
