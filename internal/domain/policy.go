package domain

// Policy is one shard's retention brain, swappable at a single seam: it
// decides admissions and orders entries for eviction. The cache core
// (ticket 03) ships a temporary always-admit LRU policy; the W-TinyLFU
// retention policy (ticket 04) replaces it at this seam without touching
// accounting or sharding.
//
// All methods are called under the owning shard's lock; implementations
// must not call back into the cache.
type Policy interface {
	// Admit reports whether a candidate (key, accounted bytes) may enter
	// the shard. Called before any byte is reserved; rejected candidates
	// are not cached (the caller streams the origin instead).
	Admit(key string, accounted int64) bool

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
