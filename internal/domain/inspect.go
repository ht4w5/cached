// inspect.go holds the read-side vocabulary the runtime observes the
// cache through: which segment retention holds one entry in, one
// entry's inspection record, one shard's byte accounting for the
// per-shard gauges (all ticket 09, the admin API), and the ticket 10
// self-audit seam — the sweep findings and the Auditor interface the
// periodic reconcile and integrity sweeps run through. Pure types
// and interfaces only; memorycache implements the snapshot and sweep
// methods on its concrete cache.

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
// stats, where retention holds it, and the freshness and admission
// times. A snapshot for analysis, not a live handle — the entry itself
// never leaves the cache.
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
	// Admitted is when the entry was committed — the one moment its
	// admission was recorded. The dump's age_seconds counts from it
	// (spec story 30's "age").
	Admitted time.Time
}

// ShardUsage is one shard's byte accounting (GLOSSARY: Shard) for the
// per-shard gauges: stored (accounted) bytes plus in-flight reservation
// bytes against the shard's quota. Path-hash skew — one shard pinned at
// its quota while others idle — is exactly what these surface.
type ShardUsage struct {
	Accounted int64
	Reserved  int64
}

// DriftFinding is one shard the reconcile sweep found drifted (ticket
// 10, GLOSSARY: Reconcile): the shard's accounting counter and the
// bytes recomputed from the entries actually stored disagree. A
// snapshot for the caller to log and count — the sweep detects, it
// never rewrites the counter itself.
type DriftFinding struct {
	// Shard is the drifted shard's index, in Usage order.
	Shard int
	// Counted is what the shard's accounted-bytes counter claims.
	Counted int64
	// Actual is the accounted bytes recomputed from the entries
	// actually stored under the shard's lock.
	Actual int64
}

// IntegrityFinding is one entry the integrity sweep found corrupted
// (ticket 10): its stored bytes no longer match the checksum computed
// at admission, so the sweep evicted it. The finding is a snapshot for
// the caller to log and count — the entry itself is already gone.
type IntegrityFinding struct {
	// Key is the evicted entry's cache key: the root-relative origin
	// name.
	Key string
	// Size is the entry's admission size.
	Size int64
}

// Auditor is the cache's self-audit seam (ticket 10): the two sweeps
// the runtime schedules on their own cadences — the accounting drift
// sweep, and the opt-in checksum verification sweep. Both hold each
// shard's lock only briefly, so serving never stalls behind a sweep;
// both increment the cache's own Stats counters (ReconcileDrifts,
// IntegrityFailures) for the metrics slice to surface. memorycache's
// Cache implements it; the composition root drives it.
type Auditor interface {
	// Reconcile recomputes each shard's accounted bytes from the
	// entries actually stored, one brief lock hold per shard, and
	// reports every shard whose accounting counter disagrees with the
	// recomputation. It never mutates: detection is the sweep's whole
	// job — silently correcting the counter would hide the bug it
	// exists to expose.
	Reconcile() []DriftFinding

	// VerifyIntegrity re-checks each stored entry's bytes against the
	// CRC32C checksum computed at admission, hashing outside the shard
	// locks, and evicts every corrupted entry before reporting it. A
	// cache built without integrity mode reports nothing.
	VerifyIntegrity() []IntegrityFinding
}
