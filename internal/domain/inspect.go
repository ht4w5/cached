// inspect.go holds the read-side vocabulary the admin API (ticket 09)
// observes the cache through: which segment retention holds one entry
// in, one entry's inspection record, and one shard's byte accounting
// for the per-shard gauges. Pure types only; memorycache implements the
// snapshot methods on its concrete cache.

package domain

import "time"

// Segment names the ordered list one stored entry lives in (GLOSSARY:
// Window, Probation, Protected): where retention currently holds it.
type Segment string

const (
	// SegmentWindow: the small new-entries LRU that absorbs bursts
	// before admission decides.
	SegmentWindow Segment = "window"
	// SegmentProbation: the main space's entry segment; a second hit
	// promotes into protected.
	SegmentProbation Segment = "probation"
	// SegmentProtected: the main space's proven segment, evicted last.
	SegmentProtected Segment = "protected"
)

// EntryDump is one stored entry as the admin API reports it
// (/api/entries, ticket 09): identity, size, the entry's own hit-path
// stats, where retention holds it, and the freshness times. A snapshot
// for analysis, not a live handle — the entry itself never leaves the
// cache.
type EntryDump struct {
	// Key is the cache key: the root-relative origin name.
	Key string
	// Size is the origin size at admission (== the stored byte count).
	Size int64
	// Hits is how many completed HIT responses the entry served.
	Hits int64
	// BytesServed is the body bytes those responses delivered.
	BytesServed int64
	// Segment is where retention currently holds the entry.
	Segment Segment
	// ModTime is the origin modification time at admission.
	ModTime time.Time
	// LastAccess is the entry's last completed HIT response (or its
	// admission): the recency the dump sorts by.
	LastAccess time.Time
}

// ShardUsage is one shard's byte accounting (GLOSSARY: Shard) for the
// per-shard gauges: stored (accounted) bytes plus in-flight reservation
// bytes against the shard's quota. Path-hash skew — one shard pinned at
// its quota while others idle — is exactly what these surface.
type ShardUsage struct {
	Accounted int64
	Reserved  int64
}
