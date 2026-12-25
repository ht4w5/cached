package memorycache

import (
	"hash/crc32"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

// reserveResult reports why a reservation succeeded or was refused.
type reserveResult uint8

const (
	reserveOK reserveResult = iota
	// reserveHardCapRefused: the entry is larger than the shard's whole
	// quota or cannot fit even after evicting every victim.
	reserveHardCapRefused
	// reserveBudgetRefused: the optional reservation-budget safety net
	// refused before any eviction; committed entries were untouched.
	reserveBudgetRefused
)

// shard is one fixed partition of the cache: its own lock, its own
// retention policy, and its own byte quota (GLOSSARY: Shard). There is
// no cross-shard eviction machinery — path-hash skew can strand at most
// one shard's quota, a trade-off fixed by ADR-0002.
type shard struct {
	mu      sync.Mutex
	entries map[string]*domain.Entry
	policy  domain.Policy
	acc     account

	// gate is the shard's fixed-window minimum-access counter, nil when
	// the gate is disabled. Access runs under mu alongside policy work.
	gate *accessGate

	// integrity reports whether admission checksums are computed
	// (ticket 10's opt-in mode): commit stamps each entry's CRC32C
	// when it is on. Fixed at construction, read-only afterwards.
	integrity bool

	// reserveBudget bounds in-flight reserved bytes for this shard when
	// the reservation safety net is enabled. Fixed at construction,
	// read-only afterwards.
	reserveBudget reservationBudget

	evictions atomic.Int64
}

// reservationBudget is a shard's optional in-flight reservation cap.
// enabled false preserves the disabled default without a magic value.
type reservationBudget struct {
	enabled bool
	bytes   int64
}

// wouldExceed reports whether adding need to the shard's current
// reservations would exceed an enabled budget. The comparison is
// strict: reserved+need must be <= budget to allow the reservation.
func (b reservationBudget) wouldExceed(reserved, need int64) bool {
	return b.enabled && reserved+need > b.bytes
}

func newShard(quota int64, policy domain.Policy, integrity bool, gate *accessGate, reserveBudget reservationBudget) *shard {
	return &shard{
		entries:       make(map[string]*domain.Entry),
		policy:        policy,
		acc:           account{quota: quota},
		gate:          gate,
		integrity:     integrity,
		reserveBudget: reserveBudget,
	}
}

// reserve holds need bytes against the shard quota, evicting from the
// retention order just enough to make room. A refusal reports whether
// the shard's whole quota (hard cap) or the optional in-flight
// reservation budget bound. The budget is checked before eviction so a
// reservation storm cannot displace committed entries.
func (s *shard) reserve(need int64) reserveResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	// An entry larger than the shard's whole quota can never fit;
	// evicting to discover that would throw away hot data for nothing.
	if need > s.acc.quota {
		return reserveHardCapRefused
	}
	if s.reserveBudget.wouldExceed(s.acc.reserved.Load(), need) {
		return reserveBudgetRefused
	}
	if s.acc.total()+need <= s.acc.quota {
		s.acc.reserved.Add(need)
		return reserveOK
	}
	for s.acc.total()+need > s.acc.quota {
		victim := s.policy.Victim()
		if victim == nil {
			return reserveHardCapRefused // nothing left to evict and it still does not fit
		}
		s.evict(victim)
	}
	s.acc.reserved.Add(need)
	return reserveOK
}

// evict removes one stored entry and counts it as a pressure eviction.
// Caller holds s.mu.
func (s *shard) evict(e *domain.Entry) {
	s.remove(e)
	s.evictions.Add(1)
}

// remove deletes one stored entry — map, policy, accounted bytes —
// without counting it. Pressure evictions count (evict); replacements
// (commit) and revalidation invalidations (Evict) do not: the eviction
// counter stays a retention signal. Caller holds s.mu.
func (s *shard) remove(e *domain.Entry) {
	delete(s.entries, e.Key)
	s.policy.Remove(e)
	s.acc.accounted.Add(-accountedBytes(e.Key, int64(len(e.Bytes))))
}

// release returns a reservation the fill could not complete. The total
// only decreases, so the cap invariant holds without the lock; the lock
// keeps every accounting transition uniform.
func (s *shard) release(need int64) {
	s.mu.Lock()
	s.acc.reserved.Add(-need)
	s.mu.Unlock()
}

// flush drops every stored entry — map, policy, accounted bytes —
// without counting anything: an admin flush is maintenance, not
// retention pressure. Caller takes nothing; flush holds the lock
// itself. The frequency sketch is request history, not entry state,
// and survives a flush.
func (s *shard) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		s.policy.Remove(e)
		s.acc.accounted.Add(-accountedBytes(e.Key, int64(len(e.Bytes))))
	}
	clear(s.entries)
}

// commit stores the read bytes as the shard's entry for key, turning
// the reservation into accounted bytes. A concurrent fill of the same
// key may have committed first; the last committer wins and the earlier
// entry's bytes are released.
func (s *shard) commit(key string, value []byte, st domain.FileStat, need int64) *domain.Entry {
	e := &domain.Entry{
		Key:     key,
		Bytes:   value,
		Size:    st.Size,
		ModTime: st.ModTime,
		ETag:    domain.ETag(st.ModTime, st.Size),
	}
	if s.integrity {
		// Admission is the one moment the entry's identity and content
		// are established together: stamp the checksum the integrity
		// sweep will re-verify on its cadence (ticket 10).
		e.Checksum = crc32.Checksum(value, crc32cTable)
	}
	// Admission is a validation: the bytes were just read from a file
	// whose stat reported exactly this size and mtime, so the freshness
	// window (ticket 05) starts here — and it is the entry's first
	// access as far as the admin dump's recency is concerned, and the
	// one moment the admission timestamp (the dump's age_seconds,
	// spec story 30) is set.
	now := time.Now()
	e.MarkValidated(now)
	e.MarkAccessed(now)
	e.MarkAdmitted(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.entries[key]; ok {
		// A replaced entry is not an eviction: no counter, bytes freed.
		delete(s.entries, key)
		s.policy.Remove(old)
		s.acc.accounted.Add(-accountedBytes(old.Key, int64(len(old.Bytes))))
	}
	s.entries[key] = e
	s.policy.Insert(e, need)
	// Reservation → accounted. The reservation is dropped first, so a
	// lock-free observer sees at most a transient under-count mid-commit
	// — the total never reads above the quota.
	s.acc.reserved.Add(-need)
	s.acc.accounted.Add(need)
	return e
}
