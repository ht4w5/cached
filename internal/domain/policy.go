package domain

// AdmissionPolicy decides which candidates may enter the cache: it is
// called before any byte is reserved, so a rejected candidate never
// costs accounting work. The cache-core slice (ticket 03) ships an
// always-admit implementation; the W-TinyLFU retention policy
// (ticket 04) swaps it at this seam — comparing candidates against
// eviction victims — without touching accounting or sharding.
type AdmissionPolicy interface {
	// Admit reports whether a candidate (key, accounted bytes) may be
	// stored. Rejected candidates are not cached; the caller streams the
	// origin instead (BYPASS).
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
}

// Policy is one shard's retention brain: admission plus the eviction
// order, implemented by a single object so an admission test can see
// the current victims. Ticket 03 ships an always-admit LRU here;
// ticket 04 replaces the implementation at this seam.
//
// All methods are called under the owning shard's lock; implementations
// must not call back into the cache.
type Policy interface {
	AdmissionPolicy
	Evictor
}
