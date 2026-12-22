// Sweep tests at the domain.Cache seam (ticket 10, GLOSSARY:
// Reconcile): the periodic self-audits observed through the cache's
// public surface — Reconcile for accounting drift, VerifyIntegrity for
// the opt-in checksum verification. The injections go through exported
// fields on entries the tests legitimately hold (a byte flip simulates
// corruption, a truncated value simulates an accounting bug); no
// private internals are touched.
package memorycache_test

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// newIntegrityCache builds one cache with the opt-in integrity mode on:
// entries carry a CRC32C checksum of their value bytes from admission.
func newIntegrityCache(t *testing.T, capBytes, shards int64) *memorycache.Cache {
	t.Helper()
	c, err := memorycache.New(memorycache.Options{
		Cap:            capBytes,
		Shards:         int(shards),
		IntegrityCheck: true,
	})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	return c
}

// corruptEntry flips one value byte of a stored entry: the observable
// stand-in for memory corruption — the bytes an immutable-after-admission
// entry can never legitimately change into.
func corruptEntry(e *domain.Entry) { e.Bytes[0] ^= 0xff }

func TestReconcileFindsNoDriftOnHealthyCache(t *testing.T) {
	// The reconcile sweep recomputes each shard's accounted bytes from
	// the entries actually stored and compares against the accounting
	// counters. On a healthy cache — after fills, hits, invalidations,
	// and a replacement commit — every shard agrees: no findings, and
	// the drift counter stays zero.
	cache := newCache(t, 1<<20, 4)
	for _, key := range []string{"Release", "repomd.xml", "Packages.xz"} {
		if _, stored, err := cacheFill(t, cache, key, 300); err != nil || !stored {
			t.Fatalf("fill %s: stored=%t err=%v", key, stored, err)
		}
	}
	if _, ok := cache.Lookup("Release"); !ok {
		t.Fatal("lookup Release: miss, want hit")
	}
	if !cache.Evict("repomd.xml") {
		t.Fatal("evict repomd.xml: false, want true")
	}
	// A replacement commit: the second fill of the same key frees the
	// earlier entry's bytes and charges the new one.
	if _, stored, err := cacheFill(t, cache, "Release", 500); err != nil || !stored {
		t.Fatalf("re-fill Release: stored=%t err=%v", stored, err)
	}

	if findings := cache.Reconcile(); len(findings) != 0 {
		t.Errorf("Reconcile on a healthy cache = %+v, want no findings", findings)
	}
	if st := cache.Stats(); st.ReconcileDrifts != 0 {
		t.Errorf("reconcile drifts = %d, want 0", st.ReconcileDrifts)
	}
}

func TestReconcileReportsArtificiallyDesyncedCounter(t *testing.T) {
	// The drift-detection contract: a shard whose accounting counter
	// disagrees with the bytes actually stored surfaces through the
	// sweep as a finding — shard index, the counter's claim, and the
	// recomputed truth — and the disagreement counts in the drift
	// metric counter. The sweep reports; it never rewrites the counter
	// itself (detection is its whole job).
	const key = "dists/Release"
	const origLen = 300
	cache := newCache(t, 1<<20, 1) // one shard: findings are deterministic
	entry, stored, err := cacheFill(t, cache, key, origLen)
	if err != nil || !stored {
		t.Fatalf("fill: stored=%t err=%v", stored, err)
	}

	// Desync: the stored value shrinks without the accounting counter
	// ever hearing about it (the observable stand-in for an accounting
	// bug — the counter now over-reports).
	entry.Bytes = entry.Bytes[:50]

	findings := cache.Reconcile()
	if len(findings) != 1 {
		t.Fatalf("Reconcile findings = %+v, want exactly one", findings)
	}
	f := findings[0]
	if f.Shard != 0 {
		t.Errorf("finding shard = %d, want 0 (the only shard)", f.Shard)
	}
	if want := accountedBytes(key, origLen); f.Counted != want {
		t.Errorf("finding counted = %d, want the counter's %d", f.Counted, want)
	}
	if want := accountedBytes(key, 50); f.Actual != want {
		t.Errorf("finding actual = %d, want the recomputed %d", f.Actual, want)
	}
	st := cache.Stats()
	if st.ReconcileDrifts != 1 {
		t.Errorf("reconcile drifts = %d, want 1 (one finding)", st.ReconcileDrifts)
	}
	// Report-only: the counter is the operator's alert, not something a
	// sweep silently corrects.
	if st.AccountedBytes != f.Counted {
		t.Errorf("accounted bytes after Reconcile = %d, want the untouched %d",
			st.AccountedBytes, f.Counted)
	}

	// The drift persists until the entries change, so a second sweep
	// keeps counting it — the metric must trend, not blip.
	if findings := cache.Reconcile(); len(findings) != 1 {
		t.Fatalf("second Reconcile findings = %+v, want the persisting drift", findings)
	}
	if st := cache.Stats(); st.ReconcileDrifts != 2 {
		t.Errorf("reconcile drifts after two sweeps = %d, want 2", st.ReconcileDrifts)
	}
}

func TestReconcileStaysQuietUnderConcurrentTraffic(t *testing.T) {
	// Serving never stalls during sweeps, and sweeps never cry wolf: a
	// reconcile cycle racing real traffic (fills, hits, invalidations)
	// must see consistent lock-held pairs of map and counter — zero
	// false drift findings while the cache churns.
	const (
		cap    = 8192
		shards = 4
		rounds = 200
	)
	cache := newCache(t, cap, shards)
	keys := []string{"repomd.xml", "Release", "Packages.xz", "file.iso"}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() { // sweep cyclist
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if findings := cache.Reconcile(); len(findings) != 0 {
				t.Errorf("Reconcile during traffic = %+v, want none (no false drift)", findings)
				return
			}
		}
	}()
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				key := keys[(w+i)%len(keys)]
				switch i % 3 {
				case 0:
					_, _, _ = cache.Fill(key, newFakeFile(strings.Repeat("x", 100)))
				case 1:
					cache.Evict(key)
				case 2:
					cache.Lookup(key)
				}
			}
		}(w)
	}
	// Let the workers finish, then stop the cyclist and settle.
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(stop)
	}()
	wg.Wait()
	if findings := cache.Reconcile(); len(findings) != 0 {
		t.Errorf("Reconcile after the churn = %+v, want none (accounting is exact)", findings)
	}
	if st := cache.Stats(); st.ReconcileDrifts != 0 {
		t.Errorf("reconcile drifts = %d, want 0", st.ReconcileDrifts)
	}
}

func TestIntegrityChecksumComputedAtAdmission(t *testing.T) {
	// Opt-in integrity mode: every stored entry carries the CRC32C
	// (Castagnoli) of its value bytes from the moment of admission.
	// The expectation is a published check value, not a recomputation:
	// CRC32C("123456789") = 0xE3069283 (RFC 3720's standard vector).
	cache := newIntegrityCache(t, 1<<20, 32)
	entry, stored, err := cache.Fill("check.bin", newFakeFile("123456789"))
	if err != nil || !stored {
		t.Fatalf("fill: stored=%t err=%v", stored, err)
	}
	if entry.Checksum != 0xE3069283 {
		t.Errorf("entry checksum = %#x, want the Castagnoli check value 0xE3069283", entry.Checksum)
	}

	// A healthy entry verifies: no findings, nothing evicted, nothing
	// counted.
	if findings := cache.VerifyIntegrity(); len(findings) != 0 {
		t.Errorf("VerifyIntegrity on a healthy cache = %+v, want no findings", findings)
	}
	if _, ok := cache.Lookup("check.bin"); !ok {
		t.Error("lookup after VerifyIntegrity: miss, want the healthy entry kept")
	}
	if st := cache.Stats(); st.IntegrityFailures != 0 {
		t.Errorf("integrity failures = %d, want 0", st.IntegrityFailures)
	}
}

func TestIntegrityModeOffLeavesEntriesUnchecked(t *testing.T) {
	// Integrity mode is opt-in: a cache built without it stores no
	// checksums (zero, documented) and its verification sweep reports
	// nothing — even for bytes that would fail a check.
	cache := newCache(t, 1<<20, 1)
	entry, stored, err := cacheFill(t, cache, "plain.bin", 100)
	if err != nil || !stored {
		t.Fatalf("fill: stored=%t err=%v", stored, err)
	}
	if entry.Checksum != 0 {
		t.Errorf("entry checksum = %#x, want 0 (integrity mode off)", entry.Checksum)
	}
	corruptEntry(entry)

	if findings := cache.VerifyIntegrity(); findings != nil {
		t.Errorf("VerifyIntegrity with integrity mode off = %+v, want nil", findings)
	}
	if _, ok := cache.Lookup("plain.bin"); !ok {
		t.Error("lookup after the off-mode sweep: miss, want the entry left alone")
	}
	if st := cache.Stats(); st.IntegrityFailures != 0 {
		t.Errorf("integrity failures = %d, want 0 (the mode is off)", st.IntegrityFailures)
	}
}

func TestVerifyIntegrityEvictsCorruptedEntry(t *testing.T) {
	// The injected-corruption contract: an entry mutated after
	// admission is detected by the sweep, evicted, and counted — with
	// its bytes released and the eviction counter untouched (an
	// integrity failure is not retention pressure).
	const key = "dists/Release"
	const size = 300
	cache := newIntegrityCache(t, 1<<20, 1)
	entry, stored, err := cacheFill(t, cache, key, size)
	if err != nil || !stored {
		t.Fatalf("fill: stored=%t err=%v", stored, err)
	}

	corruptEntry(entry)

	findings := cache.VerifyIntegrity()
	if len(findings) != 1 {
		t.Fatalf("VerifyIntegrity findings = %+v, want exactly one", findings)
	}
	f := findings[0]
	if f.Key != key {
		t.Errorf("finding key = %q, want %q", f.Key, key)
	}
	if f.Size != size {
		t.Errorf("finding size = %d, want the entry's %d", f.Size, size)
	}
	if _, ok := cache.Lookup(key); ok {
		t.Error("lookup after the sweep: hit, want the corrupted entry evicted")
	}
	st := cache.Stats()
	if st.IntegrityFailures != 1 {
		t.Errorf("integrity failures = %d, want 1", st.IntegrityFailures)
	}
	if st.Entries != 0 || st.AccountedBytes != 0 {
		t.Errorf("after the sweep entries=%d accounted=%d, want 0/0 (bytes released)",
			st.Entries, st.AccountedBytes)
	}
	if st.Evictions != 0 {
		t.Errorf("evictions = %d, want 0 (an integrity eviction is not retention pressure)", st.Evictions)
	}
}

func TestVerifyIntegrityEvictsOnlyTheCorruptedEntry(t *testing.T) {
	// Collateral check: the sweep evicts exactly the corrupted entry —
	// a healthy entry in the same shard survives with its bytes intact
	// and its accounting unchanged.
	cache := newIntegrityCache(t, 1<<20, 1)
	if _, stored, err := cacheFill(t, cache, "healthy.bin", 100); err != nil || !stored {
		t.Fatalf("fill healthy: stored=%t err=%v", stored, err)
	}
	bad, stored, err := cacheFill(t, cache, "corrupt.bin", 100)
	if err != nil || !stored {
		t.Fatalf("fill corrupt: stored=%t err=%v", stored, err)
	}
	corruptEntry(bad)

	findings := cache.VerifyIntegrity()
	if len(findings) != 1 || findings[0].Key != "corrupt.bin" {
		t.Fatalf("VerifyIntegrity findings = %+v, want only corrupt.bin", findings)
	}
	good, ok := cache.Lookup("healthy.bin")
	if !ok {
		t.Fatal("lookup healthy.bin after the sweep: miss, want the healthy entry kept")
	}
	if want := string(value(100)); string(good.Bytes) != want {
		t.Error("healthy entry bytes changed by the sweep, want them untouched")
	}
	st := cache.Stats()
	if st.Entries != 1 {
		t.Errorf("entries = %d, want 1 (the healthy one)", st.Entries)
	}
	if want := accountedBytes("healthy.bin", 100); st.AccountedBytes != want {
		t.Errorf("accounted bytes = %d, want %d (only the healthy entry)", st.AccountedBytes, want)
	}
	if st.IntegrityFailures != 1 {
		t.Errorf("integrity failures = %d, want 1", st.IntegrityFailures)
	}
}

func TestVerifyIntegrityConcurrentWithTrafficFindsNothing(t *testing.T) {
	// The integrity sweep's lock discipline under concurrency: snapshot
	// under the brief shard hold, hash outside it, evict under another
	// brief hold. Racing real fills and hits must produce zero findings
	// and exact accounting once the dust settles.
	const (
		cap    = 8192
		shards = 4
		rounds = 150
	)
	cache := newIntegrityCache(t, cap, shards)
	keys := []string{"repomd.xml", "Release", "Packages.xz", "file.iso"}

	var failures atomic.Int64
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() { // sweep cyclist
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if findings := cache.VerifyIntegrity(); len(findings) != 0 {
				failures.Add(int64(len(findings)))
				return
			}
		}
	}()
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				key := keys[(w+i)%len(keys)]
				switch i % 3 {
				case 0:
					_, _, _ = cache.Fill(key, newFakeFile(strings.Repeat("x", 100)))
				case 1:
					cache.Evict(key)
				case 2:
					cache.Lookup(key)
				}
			}
		}(w)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(stop)
	}()
	wg.Wait()

	if got := failures.Load(); got != 0 {
		t.Errorf("VerifyIntegrity during traffic found %d corruptions, want 0", got)
	}
	st := cache.Stats()
	if st.ReservedBytes != 0 {
		t.Errorf("reserved bytes after the churn = %d, want 0", st.ReservedBytes)
	}
	var actual int64
	for _, key := range keys {
		if e, ok := cache.Lookup(key); ok {
			actual += accountedBytes(e.Key, int64(len(e.Bytes)))
		}
	}
	if st.AccountedBytes != actual {
		t.Errorf("accounted bytes = %d, want the recomputed %d (zero drift)", st.AccountedBytes, actual)
	}
	if st.IntegrityFailures != 0 {
		t.Errorf("integrity failures = %d, want 0", st.IntegrityFailures)
	}
}
