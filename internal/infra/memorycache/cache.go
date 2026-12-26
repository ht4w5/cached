// Package memorycache implements domain.Cache: whole-file entries in
// fixed shards, each with its own lock, retention policy, and byte
// quota (GLOSSARY: Shard). The hard cap is enforced by reserve-before-
// read accounting (ADR-0002): fills stat, atomically reserve, then read
// at most the reserved size; reservations are released on failure and
// entries dropped when the file grew mid-read, so total accounted plus
// reserved bytes never exceed the cap — not transiently, not under
// concurrent fills.
package memorycache

import (
	"errors"
	"fmt"
	"io"
	"math"
	"sync/atomic"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

// Options configures one cache.
type Options struct {
	// Cap is the hard byte cap on accounted+reserved bytes, never
	// overridable by anything. Must be positive.
	Cap int64

	// Shards is the shard count; the per-shard quota is Cap/Shards.
	// Must be at least 1.
	Shards int

	// Retention (ADR-0001, ticket 04). Zero values select the
	// defaults; explicit out-of-range values fail New with an error
	// naming the option.
	//
	// WindowRatio is the window's share of each shard's quota
	// (default 0.01); ProtectedRatio is the protected share of the
	// main space (default 0.80); AdmissionWeight selects the sketch
	// increment per access (default bytes). SketchWidthBits sizes the
	// cache-wide frequency sketch (default 23: 4 rows × 2^23 4-bit
	// counters, ~16MiB total). Each shard gets widthBits -
	// ceil(log2(shards)) (minimum 4). SketchAgingAdds sets the weighted
	// additions between sketch halvings explicitly (default 1<<20);
	// zero preserves the legacy width-derived cells/2 pace.
	WindowRatio     float64
	ProtectedRatio  float64
	SketchWidthBits int
	SketchAgingAdds uint64
	AdmissionWeight domain.AdmissionWeight

	// IntegrityCheck turns on the opt-in integrity mode (ticket 10):
	// every stored entry carries a CRC32C checksum of its value bytes
	// computed at admission, and the VerifyIntegrity sweep re-checks
	// those checksums on its own cadence, evicting corrupted entries.
	// Off by design: the mode costs a hash per fill, and verification
	// hashes the whole cache on its cadence.
	IntegrityCheck bool

	// MinAccesses and AccessWindow configure the fixed-window
	// minimum-access admission gate. MinAccesses defaults to 0
	// (disabled; 0 or 1 disable, 2..15 require that many accesses per
	// tumbling epoch-aligned window). AccessWindow defaults to 5m and
	// must not be negative. Now optionally injects the gate's clock for
	// deterministic tests (nil uses time.Now).
	MinAccesses  int
	AccessWindow time.Duration
	Now          func() time.Time

	// MaxReservedRatio caps each shard's in-flight reservations as a
	// fraction of its quota (floor(quota * ratio)); zero disables the
	// safety net (default behavior). Otherwise it must be strictly
	// between 0 and 1 (NaN/Inf/negative/out of range fail New with an
	// error naming max_reserved_ratio). A fill whose reservation would
	// exceed the budget is refused before any committed entry is
	// evicted; committed entries keep serving hits.
	MaxReservedRatio float64
}

const (
	// DefaultMaxReservedRatio is the reservation-budget safety net
	// default: 0 disables it, preserving historical behavior.
	DefaultMaxReservedRatio = 0.0
)

// ShardQuota returns the per-shard byte quota cap/shards, or 0 for
// invalid inputs. The cache and the config coupling warnings share this
// integer division so their budget math stays aligned.
func ShardQuota(capBytes int64, shards int) int64 {
	if capBytes <= 0 || shards < 1 {
		return 0
	}
	return capBytes / int64(shards)
}

// ValidMaxReservedRatio reports whether ratio is a valid
// cache.max_reserved_ratio: 0 (disabled) or strictly 0 < ratio < 1.
// NaN, Inf, negative, and >= 1 are invalid; non-numeric input is a
// parse error handled by the config loader.
func ValidMaxReservedRatio(ratio float64) bool {
	return !math.IsNaN(ratio) && !math.IsInf(ratio, 0) && ratio >= 0 && ratio < 1
}

// ReservationBudget returns floor(quota * ratio), the per-shard
// in-flight reservation budget. Callers validate ratio first.
func ReservationBudget(quota int64, ratio float64) int64 {
	return int64(float64(quota) * ratio)
}

// Cache is a sharded, hard-capped domain.Cache.
type Cache struct {
	shards []*shard

	// integrity reports whether the opt-in integrity mode is on: the
	// shards compute admission checksums and VerifyIntegrity verifies
	// them. Fixed at construction, read-only afterwards.
	integrity bool

	// Serving counters (decisions, bytes delivered, fills by mode, and
	// the rule-forced decisions of ticket 07) for the later admin/metrics
	// slice; the memory counters live on the shards.
	hits, misses, bypasses, stales atomic.Int64
	bytesFromCache, bytesFromDisk  atomic.Int64
	syncFills, asyncFills          atomic.Int64

	ruleNeverBypasses    atomic.Int64
	ruleForcedAdmissions atomic.Int64
	ruleForcedFills      atomic.Int64
	ruleCapRefusals      atomic.Int64

	// Fixed-window minimum-access gate: BYPASS responses withheld
	// below threshold.
	admissionGated atomic.Int64

	// Reservation-budget refusals: fills refused before any eviction
	// because the per-shard in-flight reservation budget was reached.
	reservationRefusals atomic.Int64

	// Sweep findings (ticket 10), one per drifted shard the reconcile
	// sweep reports and one per corrupted entry the integrity sweep
	// evicts; surfaced through Stats for the metrics slice.
	reconcileDrifts   atomic.Int64
	integrityFailures atomic.Int64

	// Restart prefill observation and entry-list save failures.
	prefillActive       atomic.Bool
	prefillTotal        atomic.Int64
	prefillRemaining    atomic.Int64
	prefillLoaded       atomic.Int64
	prefillBytes        atomic.Int64
	prefillSkipped      atomic.Int64
	prefillFailed       atomic.Int64
	entryListSaveErrors atomic.Int64
}

// compile-time interface check.
var _ domain.Cache = (*Cache)(nil)

// The self-audit seam (ticket 10): the sweeps the runtime schedules.
var _ domain.Auditor = (*Cache)(nil)

// New builds a cache of the configured shards under a hard cap. Each
// shard owns a Cap/Shards byte quota and its own W-TinyLFU retention
// policy (window, segmented main space, frequency sketch): no
// cross-shard eviction machinery, at the documented cost that
// path-hash skew can strand up to one shard's quota.
func New(opts Options) (*Cache, error) {
	if opts.Cap <= 0 {
		return nil, fmt.Errorf("cache cap must be positive (got %d)", opts.Cap)
	}
	if opts.Shards < 1 {
		return nil, fmt.Errorf("cache shards must be at least 1 (got %d)", opts.Shards)
	}
	ro, err := resolveRetention(opts)
	if err != nil {
		return nil, err
	}
	gate, err := resolveAdmissionGate(opts)
	if err != nil {
		return nil, err
	}
	c := &Cache{shards: make([]*shard, opts.Shards), integrity: opts.IntegrityCheck}
	quota := ShardQuota(opts.Cap, opts.Shards)
	budget, err := resolveReservationBudget(opts.MaxReservedRatio, quota)
	if err != nil {
		return nil, err
	}
	for i := range c.shards {
		c.shards[i] = newShard(quota, newWTinyLFU(quota, ro), opts.IntegrityCheck, gate.newGate(), budget)
	}
	return c, nil
}

// resolveReservationBudget validates max_reserved_ratio and resolves the
// per-shard in-flight reservation budget. Ratio 0 leaves the budget
// disabled; a positive ratio floors quota*ratio and may legitimately
// resolve to 0 (all fills refused by budget).
func resolveReservationBudget(ratio float64, quota int64) (reservationBudget, error) {
	if !ValidMaxReservedRatio(ratio) {
		return reservationBudget{}, fmt.Errorf("cache.max_reserved_ratio must be 0 (disabled) or between 0 and 1 exclusive (got %g)", ratio)
	}
	if ratio == 0 {
		return reservationBudget{}, nil
	}
	return reservationBudget{enabled: true, bytes: ReservationBudget(quota, ratio)}, nil
}

// Lookup returns the entry stored under key and records the access
// with the shard's retention policy.
func (c *Cache) Lookup(key string) (*domain.Entry, bool) {
	s := c.shard(key)
	s.mu.Lock()
	e, ok := s.entries[key]
	if ok {
		s.policy.Touch(e)
	}
	s.mu.Unlock()
	return e, ok
}

// Evict removes the entry stored under key, reporting whether one was
// present. Revalidation calls this to invalidate an entry whose origin
// changed: the removal releases its bytes but is not a pressure
// eviction, so the eviction counter stays a retention signal.
func (c *Cache) Evict(key string) bool {
	s := c.shard(key)
	s.mu.Lock()
	e, ok := s.entries[key]
	if ok {
		s.remove(e)
	}
	s.mu.Unlock()
	return ok
}

// Fill reads the whole content of f into the cache under key,
// reserve-before-read: stat, atomically reserve the accounted bytes,
// read at most the reserved size, and only then store.
func (c *Cache) Fill(key string, f domain.File) (*domain.Entry, bool, error) {
	return c.fill(key, f, fillNormal)
}

// FillAlways is Fill with the retention admission test waived: a
// `cache: always` rule forced the candidate (ticket 07). The sketch
// still records the access — only the admission verdict is not
// honored. The hard cap still binds (ADR-0002): a candidate that
// cannot fit under it reports domain.ErrCapRefused and is not stored.
// The optional reservation-budget safety net also binds: a candidate
// it refuses reports domain.ErrReservationRefused and is not stored.
func (c *Cache) FillAlways(key string, f domain.File) (*domain.Entry, bool, error) {
	return c.fill(key, f, fillForced)
}

// Prefill loads one origin file without counting as user traffic:
// admission/sketch and the min-access gate are bypassed, an existing
// key is left untouched without reading f, and a refused reservation
// reports not stored without incrementing serving refusal counters.
// The reserve-before-read pipeline, hard cap, reservation budget, and
// commit path are unchanged.
func (c *Cache) Prefill(key string, f domain.File) (*domain.Entry, bool, error) {
	return c.fill(key, f, fillPrefill)
}

// fillAdmission selects how fill interacts with the retention admission
// test and serving counters.
type fillAdmission uint8

const (
	fillNormal  fillAdmission = iota // normal miss fill
	fillForced                       // cache: always forced admission
	fillPrefill                      // restart prefill: not user traffic
)

// fill is the shared reserve-before-read pipeline. With fillForced, the
// admission verdict is waived but the access is still recorded, and a
// reservation that cannot fit reports the cap refusal for the caller
// to stream and warn (the cap is never overridable). With fillPrefill,
// admission is skipped entirely (no sketch access), an already stored
// key is left alone before reading, and refusals are silent not-stored
// results that do not move serving counters. A reservation refused by
// the optional reservation budget reports domain.ErrReservationRefused
// when forced, and is a silent not-stored result otherwise.
func (c *Cache) fill(key string, f domain.File, mode fillAdmission) (*domain.Entry, bool, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat origin for fill %s: %w", key, err)
	}
	s := c.shard(key)
	need := accountedBytes(key, st.Size)
	if mode == fillPrefill {
		s.mu.Lock()
		_, exists := s.entries[key]
		s.mu.Unlock()
		if exists {
			return nil, false, nil // already filled (e.g. by a concurrent request): leave untouched
		}
	} else {
		s.mu.Lock()
		admitted := s.policy.Admit(key, need) // records the access; the verdict binds only on the normal path
		s.mu.Unlock()
		if !admitted && mode != fillForced {
			return nil, false, nil // retention policy rejected the candidate
		}
	}
	if res := s.reserve(need); res != reserveOK {
		if mode != fillPrefill && res == reserveBudgetRefused {
			c.reservationRefusals.Add(1)
		}
		if mode == fillForced {
			if res == reserveBudgetRefused {
				return nil, false, fmt.Errorf("%w: forced fill of %s needs %d accounted bytes against the reservation budget", domain.ErrReservationRefused, key, need)
			}
			return nil, false, fmt.Errorf("%w: forced fill of %s needs %d accounted bytes", domain.ErrCapRefused, key, need)
		}
		return nil, false, nil // cannot fit under the cap or budget: not cached
	}

	// The read is bounded by the reservation: even a file that grows
	// mid-read can never read more bytes than were held against the cap.
	buf := make([]byte, st.Size)
	if _, err := io.ReadFull(f, buf); err != nil {
		s.release(need)
		return nil, false, fmt.Errorf("read origin for fill %s: %w", key, err)
	}
	grewMore, err := grew(f) // one probe byte beyond the reserved size
	if err != nil {
		s.release(need)
		return nil, false, fmt.Errorf("probe origin for fill %s: %w", key, err)
	}
	if grewMore {
		s.release(need)
		return nil, false, nil // grew mid-read: drop, do not cache wrong bytes
	}
	return s.commit(key, buf, st, need), true, nil
}

// grew reports whether f holds more bytes than were reserved — the file
// grew between stat and read, so an entry would describe bytes that are
// no longer the file's. A non-EOF probe error (for example a canceled
// prefill read) is reported to the caller so the reservation is released
// instead of committing after the failed probe.
func grew(f domain.File) (bool, error) {
	var probe [1]byte
	n, err := f.Read(probe[:])
	if n > 0 {
		return true, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	return false, nil
}

// RecordHit counts one completed HIT response served from e.
func (c *Cache) RecordHit(e *domain.Entry, bodyBytes int64) {
	c.hits.Add(1)
	c.bytesFromCache.Add(bodyBytes)
	e.RecordHit(bodyBytes)
	e.MarkAccessed(time.Now())
}

// RecordMiss counts one completed MISS response: the filling request,
// delivered from the freshly stored entry.
func (c *Cache) RecordMiss(bodyBytes int64) {
	c.misses.Add(1)
	c.bytesFromCache.Add(bodyBytes)
}

// RecordBypass counts one completed BYPASS response streamed from the
// origin.
func (c *Cache) RecordBypass(bodyBytes int64) {
	c.bypasses.Add(1)
	c.bytesFromDisk.Add(bodyBytes)
}

// RecordStale counts one completed STALE response: revalidation found
// the origin changed and this request re-filled, serving the fresh
// bytes from RAM.
func (c *Cache) RecordStale(bodyBytes int64) {
	c.stales.Add(1)
	c.bytesFromCache.Add(bodyBytes)
}

// RecordFill counts one executed fill of mode (GLOSSARY: Fill).
func (c *Cache) RecordFill(mode domain.FillMode) {
	switch mode {
	case domain.FillSync:
		c.syncFills.Add(1)
	case domain.FillAsync:
		c.asyncFills.Add(1)
	}
}

// RecordRuleDecision counts one rule-forced decision (ticket 07).
func (c *Cache) RecordRuleDecision(kind domain.RuleDecisionKind) {
	switch kind {
	case domain.RuleNeverBypass:
		c.ruleNeverBypasses.Add(1)
	case domain.RuleForcedAdmission:
		c.ruleForcedAdmissions.Add(1)
	case domain.RuleForcedFill:
		c.ruleForcedFills.Add(1)
	case domain.RuleAlwaysCapRefusal:
		c.ruleCapRefusals.Add(1)
	}
}

// RecordAccess records one serving request in key's shard and reports
// whether the fixed-window minimum-access gate allows a fill. A
// disabled gate returns true without touching a sketch.
func (c *Cache) RecordAccess(key string) bool {
	s := c.shard(key)
	if s.gate == nil {
		return true
	}
	s.mu.Lock()
	ok := s.gate.allow(key)
	s.mu.Unlock()
	return ok
}

// RecordAdmissionGated counts one BYPASS response withheld by the
// minimum-access gate (no fill, reservation, or loader ran).
func (c *Cache) RecordAdmissionGated() {
	c.admissionGated.Add(1)
}

// RecordPrefillStart begins one prefill pass with total keys.
func (c *Cache) RecordPrefillStart(total int) {
	if total < 0 {
		total = 0
	}
	c.prefillActive.Store(true)
	c.prefillTotal.Store(int64(total))
	c.prefillRemaining.Store(int64(total))
}

// RecordPrefillResult records one processed key's outcome and
// decrements remaining (never below zero).
func (c *Cache) RecordPrefillResult(kind domain.PrefillResult, bytes int64) {
	for {
		cur := c.prefillRemaining.Load()
		if cur <= 0 || c.prefillRemaining.CompareAndSwap(cur, cur-1) {
			break
		}
	}
	switch kind {
	case domain.PrefillLoadedResult:
		c.prefillLoaded.Add(1)
		if bytes > 0 {
			c.prefillBytes.Add(bytes)
		}
	case domain.PrefillSkippedResult:
		c.prefillSkipped.Add(1)
	case domain.PrefillFailedResult:
		c.prefillFailed.Add(1)
	}
}

// RecordPrefillStop marks the prefill pass inactive, leaving remaining
// as-is so an interrupted pass stays visible (remaining > 0).
func (c *Cache) RecordPrefillStop() {
	c.prefillActive.Store(false)
}

// RecordEntryListSaveError counts one failed entry-list snapshot save.
func (c *Cache) RecordEntryListSaveError() {
	c.entryListSaveErrors.Add(1)
}

// Stats snapshots the counters.
func (c *Cache) Stats() domain.Stats {
	st := domain.Stats{
		Hits:                 c.hits.Load(),
		Misses:               c.misses.Load(),
		Bypasses:             c.bypasses.Load(),
		Stales:               c.stales.Load(),
		BytesServedFromCache: c.bytesFromCache.Load(),
		BytesServedFromDisk:  c.bytesFromDisk.Load(),
		SyncFills:            c.syncFills.Load(),
		AsyncFills:           c.asyncFills.Load(),

		RuleNeverBypasses:     c.ruleNeverBypasses.Load(),
		RuleForcedAdmissions:  c.ruleForcedAdmissions.Load(),
		RuleForcedFills:       c.ruleForcedFills.Load(),
		RuleAlwaysCapRefusals: c.ruleCapRefusals.Load(),

		AdmissionGated:      c.admissionGated.Load(),
		ReservationRefusals: c.reservationRefusals.Load(),

		ReconcileDrifts:   c.reconcileDrifts.Load(),
		IntegrityFailures: c.integrityFailures.Load(),

		PrefillActive:       c.prefillActive.Load(),
		PrefillTotal:        c.prefillTotal.Load(),
		PrefillRemaining:    c.prefillRemaining.Load(),
		PrefillLoaded:       c.prefillLoaded.Load(),
		PrefillBytes:        c.prefillBytes.Load(),
		PrefillSkipped:      c.prefillSkipped.Load(),
		PrefillFailed:       c.prefillFailed.Load(),
		EntryListSaveErrors: c.entryListSaveErrors.Load(),
	}
	for _, s := range c.shards {
		s.mu.Lock()
		st.Entries += int64(len(s.entries))
		s.mu.Unlock()
		st.AccountedBytes += s.acc.accounted.Load()
		st.ReservedBytes += s.acc.reserved.Load()
		st.Evictions += s.evictions.Load()
	}
	return st
}

// Entries snapshots every stored entry for the admin dump (/api/entries,
// ticket 09): key, size, hit-path stats, retention segment, and times
// (last access, admission — the dump's age_seconds counts from it).
// The order is unspecified — the caller sorts and limits. Each shard's
// lock is held only while its own entries are read.
func (c *Cache) Entries() []domain.EntryDump {
	var dumps []domain.EntryDump
	for _, s := range c.shards {
		s.mu.Lock()
		for _, e := range s.entries {
			dumps = append(dumps, domain.EntryDump{
				Key:         e.Key,
				Size:        e.Size,
				Hits:        e.Hits(),
				BytesServed: e.BytesServed(),
				Segment:     s.policy.Segment(e),
				ModTime:     e.ModTime,
				LastAccess:  e.AccessedAt(),
				Admitted:    e.AdmittedAt(),
			})
		}
		s.mu.Unlock()
	}
	return dumps
}

// Usage snapshots each shard's accounted+reserved bytes, in shard order,
// for the per-shard gauges (ticket 09): path-hash skew is what they
// surface (ADR-0002's per-shard quota trade-off).
func (c *Cache) Usage() []domain.ShardUsage {
	usage := make([]domain.ShardUsage, len(c.shards))
	for i, s := range c.shards {
		s.mu.Lock()
		usage[i] = domain.ShardUsage{
			Accounted: s.acc.accounted.Load(),
			Reserved:  s.acc.reserved.Load(),
		}
		s.mu.Unlock()
	}
	return usage
}

// EntryListKeys snapshots stored origin-file keys in retention eviction
// order, least valuable first. Synthetic listing keys are omitted —
// listings regenerate from their directory's mtime. Shard groups appear
// in shard order; shards evict independently, so relative priority across
// shards is irrelevant.
func (c *Cache) EntryListKeys() []string {
	var keys []string
	for _, s := range c.shards {
		s.mu.Lock()
		for _, key := range s.policy.KeysInEvictionOrder() {
			if !domain.IsListingKey(key) {
				keys = append(keys, key)
			}
		}
		s.mu.Unlock()
	}
	return keys
}

// Flush drops every stored entry (the admin API's /api/flush, ticket
// 09). In-flight reservations are untouched: a background loader whose
// fill commits afterwards re-adds its entry — flush clears what is
// stored now. A flush is maintenance, not pressure: nothing counts as
// an eviction, keeping that counter a retention signal.
func (c *Cache) Flush() {
	for _, s := range c.shards {
		s.flush()
	}
}

// shard maps a key to its fixed partition. FNV-1a: fast,
// allocation-free, and stable across restarts so shard skew stays
// comparable over time.
func (c *Cache) shard(key string) *shard {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return c.shards[h%uint32(len(c.shards))]
}

// accountedBytes is the per-entry charge against the cap: key plus
// value plus fixed struct overhead (ADR-0002).
func accountedBytes(key string, size int64) int64 {
	return int64(len(key)) + size + domain.EntryOverhead
}
