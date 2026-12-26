package domain

import "errors"

// ErrCapRefused reports a forced fill (a `cache: always` rule won the
// path, ticket 07) that cannot fit under the hard cap: the entry was
// not stored and the caller must stream instead (BYPASS) and count the
// warn — the cap is never overridable by anything (PLAN, two limits).
var ErrCapRefused = errors.New("cannot fit under the hard cap")

// ErrReservationRefused reports a forced fill refused by the optional
// per-shard reservation-budget safety net: adding the fill's accounted
// bytes to the in-flight reservations would exceed the shard's
// reservation budget, so the entry was not stored and the caller must
// stream instead (BYPASS). It is distinct from ErrCapRefused: the hard
// cap was not the binding constraint, so hard-cap refusal counters must
// not move.
var ErrReservationRefused = errors.New("reservation budget refused")

// Decision values for the Cached-Status response header, exactly as the
// GLOSSARY fixes them: HIT, MISS, BYPASS, and (since the freshness
// slice) STALE.
const (
	DecisionHit    Decision = "HIT"    // served from cache without touching the origin
	DecisionMiss   Decision = "MISS"   // was uncached; this request filled it
	DecisionBypass Decision = "BYPASS" // streamed from origin, not cached this request
	DecisionStale  Decision = "STALE"  // was cached; revalidation found the origin changed; this request re-filled and served fresh bytes
)

// Decision is how one response was produced.
type Decision string

// FillMode is how one fill was executed (GLOSSARY: Fill): sync fills
// make the request wait and then serve from RAM; async fills stream
// the request immediately while one background loader fills the entry
// (GLOSSARY: Loader). The rules slice (ticket 07) reuses these values
// for its fill-aspect overrides, and the metrics slice (09) labels the
// fill counters with them.
type FillMode string

const (
	FillSync  FillMode = "sync"  // the request waited for the fill
	FillAsync FillMode = "async" // streamed while a loader filled
)

// Stats is a point-in-time snapshot of the cache's counters: serving
// decisions, bytes served, and the memory accounting behind the hard
// cap. The retention slice (04) and the admin/metrics slice (09) read it
// for their work.
type Stats struct {
	// Serving decisions, one per completed response. STALE is its own
	// value: a revalidation mismatch that this request re-filled.
	Hits     int64
	Misses   int64
	Bypasses int64
	Stales   int64

	// Body bytes delivered from RAM (HIT, MISS, and STALE responses)
	// and from the origin disk (BYPASS responses).
	BytesServedFromCache int64
	BytesServedFromDisk  int64

	// Memory: entries held, accounted bytes (stored entries), reserved
	// bytes (in-flight fills), and entries evicted to make room.
	Entries        int64
	AccountedBytes int64
	ReservedBytes  int64
	Evictions      int64

	// Fills by mode, one per executed fill (coalesced groups count
	// once — singleflight dedupes the execution, not the requests).
	SyncFills  int64
	AsyncFills int64

	// Rule-forced decisions (ticket 07, ADR-0003), one counter per
	// kind: never-bypasses accumulate per streamed `cache: never`
	// response; forced admissions, forced fills, and the hard-cap
	// refusals of `cache: always` per executed fill.
	RuleNeverBypasses     int64
	RuleForcedAdmissions  int64
	RuleForcedFills       int64
	RuleAlwaysCapRefusals int64

	// AdmissionGated counts completed BYPASS responses withheld by the
	// fixed-window minimum-access gate: the path had not yet reached
	// cache.min_accesses requests in the current access window.
	AdmissionGated int64

	// ReservationRefusals counts fills whose reservation was refused by
	// the optional per-shard reservation-budget safety net before any
	// committed entry was evicted. Hard-cap refusals (need > shard
	// quota), policy rejections, and gate rejections do not count here.
	ReservationRefusals int64

	// Sweep findings (ticket 10): shards the reconcile sweep found
	// drifted, and entries the integrity sweep found corrupted and
	// evicted. Both count every occurrence — a persistent drift trends
	// in the metric instead of blipping — and both stay zero until a
	// sweep actually finds something.
	ReconcileDrifts   int64
	IntegrityFailures int64

	// Restart prefill observation (recorded by the background entry-list
	// prefiller, never mixed with serving counters): active/total/remaining
	// gauges and loaded/bytes/skipped/failed counters.
	PrefillActive    bool
	PrefillTotal     int64
	PrefillRemaining int64
	PrefillLoaded    int64
	PrefillBytes     int64
	PrefillSkipped   int64
	PrefillFailed    int64

	// EntryListSaveErrors counts failed atomic entry-list snapshot saves.
	EntryListSaveErrors int64
}

// PrefillResult labels one prefilled key's outcome for the observation
// counters: stored, skipped (policy/missing/non-file/already stored/not
// stored), or failed (origin open/read error).
type PrefillResult string

const (
	PrefillLoadedResult  PrefillResult = "loaded"
	PrefillSkippedResult PrefillResult = "skipped"
	PrefillFailedResult  PrefillResult = "failed"
)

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
	//	                     the cap, the reservation budget was reached,
	//	                     or the file grew mid-read); stream from the
	//	                     origin instead (BYPASS)
	//	nil,   false, err  — the origin read failed and the reservation
	//	                     was released; stream from the origin instead
	//
	// Concurrent non-coalesced fills of the same key are allowed: the
	// last committer's entry wins, earlier bytes are released.
	Fill(key string, f File) (*Entry, bool, error)

	// FillAlways is Fill with the retention admission test waived: a
	// `cache: always` rule forced the candidate (ticket 07), so the
	// admission verdict is not honored — the frequency bookkeeping
	// still records the access. The hard cap still binds (ADR-0002):
	// a candidate that cannot fit under it reports ErrCapRefused and
	// is not stored; the caller streams instead (BYPASS) and counts
	// the warn. The optional reservation-budget safety net also binds:
	// a candidate refused by it reports ErrReservationRefused and the
	// caller likewise streams instead (BYPASS), without counting a
	// hard-cap refusal.
	FillAlways(key string, f File) (*Entry, bool, error)

	// RecordHit counts one completed HIT response of bodyBytes served
	// from e; it also accumulates the entry's own hit-path stats.
	RecordHit(e *Entry, bodyBytes int64)

	// RecordMiss counts one completed MISS response: the filling request,
	// delivered from the freshly stored entry.
	RecordMiss(bodyBytes int64)

	// RecordBypass counts one completed BYPASS response of bodyBytes
	// streamed from the origin.
	RecordBypass(bodyBytes int64)

	// RecordStale counts one completed STALE response of bodyBytes:
	// revalidation found the origin changed and this request re-filled
	// (GLOSSARY: STALE — a STALE response never serves old content).
	RecordStale(bodyBytes int64)

	// RecordFill counts one executed fill of mode (GLOSSARY: Fill).
	// The serving use case reports each singleflight-executed fill — a
	// coalesced group reports once — so the fill counters double as the
	// coalescing observable for tests and metrics.
	RecordFill(mode FillMode)

	// RecordRuleDecision counts one rule-forced decision (ticket 07):
	// never-bypasses per streamed `cache: never` response; forced
	// admissions, forced fills, and hard-cap refusals per executed
	// `cache: always` fill. The metrics slice (09) reads the counters
	// from Stats.
	RecordRuleDecision(kind RuleDecisionKind)

	// RecordAccess records one serving request against key's
	// fixed-window access count and reports whether the minimum-access
	// gate allows a fill. It returns true when the gate is disabled
	// (cache.min_accesses 0 or 1) or the current window's count has
	// reached the threshold. Callers record exactly one access per
	// serving request (hits and misses), never from internal fill or
	// loader work.
	RecordAccess(key string) bool

	// RecordAdmissionGated counts one BYPASS response withheld by the
	// minimum-access gate (the path was below threshold for its
	// current access window, so no fill, reservation, or loader ran).
	RecordAdmissionGated()

	// Evict removes the entry stored under key, reporting whether one
	// was present. Freshness invalidates a changed entry this way
	// (revalidate mismatch); the admin API reuses it for forced
	// evictions. An invalidation is not a pressure eviction and does
	// not count as one.
	Evict(key string) bool

	// EntryListKeys snapshots the stored origin-file keys in retention
	// eviction order (least valuable first), omitting synthetic listing
	// keys. The entry list persists this order so a restart prefills
	// the most valuable entries first when the cap is smaller.
	EntryListKeys() []string

	// Prefill loads one origin file into the cache without counting
	// as user traffic: it bypasses admission (no sketch access) and the
	// min-access gate, skips a key that is already stored, and otherwise
	// uses the same reserve-before-read pipeline as Fill — the hard cap
	// and (when enabled) the per-shard reservation-budget safety net
	// still bind. A prefill that cannot store reports (nil, false, nil)
	// and does not increment serving fill, rule-decision, gate, or
	// reservation-refusal counters.
	Prefill(key string, f File) (*Entry, bool, error)

	// RecordPrefillStart begins a prefill pass: active becomes true,
	// total is the loaded key count, and remaining starts at total.
	RecordPrefillStart(total int)

	// RecordPrefillResult records one processed key's outcome and
	// decrements remaining (floored at zero); kind loaded adds bytes to
	// the prefill-bytes counter.
	RecordPrefillResult(kind PrefillResult, bytes int64)

	// RecordPrefillStop ends the active pass (active=false); an
	// interrupted pass leaves remaining non-zero so it stays visible.
	RecordPrefillStop()

	// RecordEntryListSaveError counts one failed entry-list snapshot save.
	RecordEntryListSaveError()

	// Stats snapshots the counters.
	Stats() Stats
}
