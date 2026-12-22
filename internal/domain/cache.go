package domain

// Decision values for the Cached-Status response header, exactly as the
// GLOSSARY fixes them. STALE arrives with the freshness slice.
const (
	DecisionHit    Decision = "HIT"    // served from cache without touching the origin
	DecisionMiss   Decision = "MISS"   // was uncached; this request filled it
	DecisionBypass Decision = "BYPASS" // streamed from origin, not cached this request
)

// Decision is how one response was produced.
type Decision string

// Stats is a point-in-time snapshot of the cache's counters: serving
// decisions, bytes served, and the memory accounting behind the hard
// cap. The retention slice (04) and the admin/metrics slice (09) read it
// for their work.
type Stats struct {
	// Serving decisions, one per completed response.
	Hits     int64
	Misses   int64
	Bypasses int64

	// Body bytes delivered from RAM (HIT and MISS responses) and from
	// the origin disk (BYPASS responses).
	BytesServedFromCache int64
	BytesServedFromDisk  int64

	// Memory: entries held, accounted bytes (stored entries), reserved
	// bytes (in-flight fills), and entries evicted to make room.
	Entries        int64
	AccountedBytes int64
	ReservedBytes  int64
	Evictions      int64
}

// Cache stores whole-file entries under string keys with a hard byte
// cap: total accounted+reserved bytes stay within the configured cap at
// all times, under any concurrency (ADR-0002, reserve-before-read).
// Sharding and accounting belong to the implementation; retention is a
// swappable seam (Policy).
type Cache interface {
	// Lookup returns the entry stored under key, recording the access
	// for retention ordering. The entry's value must be treated as
	// read-only by every caller.
	Lookup(key string) (*Entry, bool)

	// Fill reads the whole content of f into the cache under key using
	// the reserve-before-read protocol: stat, atomically reserve the
	// accounted bytes, read at most the reserved size, only then store.
	// It reports:
	//
	//	entry, true,  nil — stored; serve the response from RAM
	//	nil,   false, nil — not stored (not admitted, cannot fit under
	//	                     the cap, or the file grew mid-read); stream
	//	                     from the origin instead (BYPASS)
	//	nil,   false, err  — the origin read failed and the reservation
	//	                     was released; stream from the origin instead
	//
	// Concurrent non-coalesced fills of the same key are allowed: the
	// last committer's entry wins, earlier bytes are released.
	Fill(key string, f File) (*Entry, bool, error)

	// RecordHit counts one completed HIT response of bodyBytes served
	// from e; it also accumulates the entry's own hit-path stats.
	RecordHit(e *Entry, bodyBytes int64)

	// RecordMiss counts one completed MISS response: the filling request,
	// delivered from the freshly stored entry.
	RecordMiss(bodyBytes int64)

	// RecordBypass counts one completed BYPASS response of bodyBytes
	// streamed from the origin.
	RecordBypass(bodyBytes int64)

	// Stats snapshots the counters.
	Stats() Stats
}
