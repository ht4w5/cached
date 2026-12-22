// sweep.go is the cache's periodic self-audit (ticket 10, GLOSSARY:
// Reconcile): two sweeps the runtime schedules on their own cadences,
// both built on the same lock discipline — one brief lock hold per
// shard, never a cross-shard lock, so serving never stalls behind an
// audit. Reconcile recomputes each shard's accounted bytes from the
// entries actually stored and reports every disagreement with the
// accounting counters; VerifyIntegrity re-checks each stored entry's
// bytes against the checksum computed at admission, evicting whatever
// no longer matches. Findings increment the cache's own Stats
// counters (ReconcileDrifts, IntegrityFailures) — the metrics slice
// reads them from the same snapshot as everything else.

package memorycache

import (
	"hash/crc32"

	"github.com/ht4w5/cached/internal/domain"
)

// crc32cTable is the Castagnoli-polynomial CRC table: hardware-backed
// (SSE4.2 and the ARM equivalent) on the deployment targets, stdlib
// everywhere else.
var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

// Reconcile is the accounting drift sweep: for each shard, recompute
// the accounted bytes implied by the entries actually stored and
// compare against the shard's accounting counter, one brief lock hold
// per shard. Every accounting transition happens under the same lock,
// so the map-and-counter pair a sweep reads is consistent — a
// disagreement is real drift, never a serving race. The sweep reports;
// it never corrects: silently rewriting the counter would hide exactly
// the bug it exists to expose.
func (c *Cache) Reconcile() []domain.DriftFinding {
	var findings []domain.DriftFinding
	for i, s := range c.shards {
		s.mu.Lock()
		var actual int64
		for _, e := range s.entries {
			actual += accountedBytes(e.Key, int64(len(e.Bytes)))
		}
		counted := s.acc.accounted.Load()
		s.mu.Unlock()
		if actual != counted {
			c.reconcileDrifts.Add(1)
			findings = append(findings, domain.DriftFinding{
				Shard:   i,
				Counted: counted,
				Actual:  actual,
			})
		}
	}
	return findings
}

// VerifyIntegrity is the opt-in checksum sweep: re-check each stored
// entry's bytes against the CRC32C computed at admission and evict
// every corrupted entry. Hashing runs outside the shard locks (entries
// are immutable after admission, so unlocked reads are safe; hashing
// multi-GiB under a lock is exactly the stall this sweep must not
// cause) — the locks are held only to snapshot the candidates and to
// evict, with the eviction re-checking identity so a concurrent
// replacement of the same key can never throw away fresh bytes. A
// cache built without integrity mode reports nothing.
func (c *Cache) VerifyIntegrity() []domain.IntegrityFinding {
	if !c.integrity {
		return nil
	}
	var findings []domain.IntegrityFinding
	for _, s := range c.shards {
		// Snapshot under the brief hold: the candidates are hashed
		// without the lock.
		s.mu.Lock()
		cands := make([]*domain.Entry, 0, len(s.entries))
		for _, e := range s.entries {
			cands = append(cands, e)
		}
		s.mu.Unlock()

		var corrupted []*domain.Entry
		for _, e := range cands {
			if crc32.Checksum(e.Bytes, crc32cTable) != e.Checksum {
				corrupted = append(corrupted, e)
			}
		}
		if len(corrupted) == 0 {
			continue
		}

		// Evict under the next brief hold: only entries that are still
		// the ones that were hashed — a replacement or invalidation in
		// between already removed the corrupted bytes. Like every
		// invalidation, this releases the accounted bytes without
		// counting a retention eviction.
		s.mu.Lock()
		for _, e := range corrupted {
			if s.entries[e.Key] != e {
				continue
			}
			s.remove(e)
			c.integrityFailures.Add(1)
			findings = append(findings, domain.IntegrityFinding{
				Key:  e.Key,
				Size: e.Size,
			})
		}
		s.mu.Unlock()
	}
	return findings
}
