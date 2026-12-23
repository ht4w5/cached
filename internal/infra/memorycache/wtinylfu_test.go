// Behavior tests for the W-TinyLFU retention policy (ticket 04,
// ADR-0001), spoken through the pre-agreed domain.Cache seam only:
// fills, lookups, and Stats. No test reaches into the policy, the
// segments, or the sketch — every assertion is an admission decision,
// a promotion observed through who gets evicted, the cap counters, or
// the aging of old popularity.
package memorycache_test

import (
	"fmt"
	"testing"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// newRetentionCache builds a single-shard cache with explicit
// retention options, so every budget below is the whole quota and the
// sequence of admissions is deterministic.
func newRetentionCache(t *testing.T, capBytes int64, widthBits int, weight domain.AdmissionWeight) *memorycache.Cache {
	t.Helper()
	c, err := memorycache.New(memorycache.Options{
		Cap:             capBytes,
		Shards:          1,
		SketchWidthBits: widthBits,
		AdmissionWeight: weight,
	})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	return c
}

// lookupTimes touches key n times, warming its frequency estimate the
// way real traffic does: every hit counts as an access again.
func lookupTimes(t *testing.T, c *memorycache.Cache, key string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, ok := c.Lookup(key); !ok {
			t.Fatalf("lookup %s: miss, want the stored entry", key)
		}
	}
}

// warmFill attempts one fill until it is stored or attempts run out,
// reporting how many attempts it took. Rejected attempts are the
// BYPASS path — they stream, store nothing, and still count the
// access toward the candidate's frequency estimate.
func warmFill(t *testing.T, c *memorycache.Cache, key string, valueLen, attempts int) (stored bool, took int) {
	t.Helper()
	for i := 1; i <= attempts; i++ {
		_, stored, err := cacheFill(t, c, key, valueLen)
		if err != nil {
			t.Fatalf("fill %s (attempt %d): %v", key, i, err)
		}
		if stored {
			return true, i
		}
	}
	return false, attempts
}

func TestOneHitCandidateUnderPressureStreamsBypass(t *testing.T) {
	// The one-hit tail's fate (user story 5): with the cache at
	// capacity, a first-time file loses the admission test against the
	// eviction victim's own estimate, streams (BYPASS), and evicts
	// nothing. Its access still counted — a second request ranks above
	// the victim and stores the entry.
	const (
		valueLen = 100
		entry    = int64(1 + valueLen + domain.EntryOverhead) // one-char keys
	)
	cache := newRetentionCache(t, 2*entry, 22, domain.WeightHybrid)
	cacheFill(t, cache, "a", valueLen)
	cacheFill(t, cache, "b", valueLen)
	lookupTimes(t, cache, "a", 1) // est 2; promoted by the second access

	if _, stored, err := cacheFill(t, cache, "c", valueLen); err != nil || stored {
		t.Fatalf("first-time fill under pressure: stored=%t err=%v, want rejection", stored, err)
	}
	st := cache.Stats()
	if st.Entries != 2 || st.Evictions != 0 {
		t.Errorf("after the rejected fill: entries=%d evictions=%d, want 2/0 (a rejected fill evicts nothing)", st.Entries, st.Evictions)
	}

	// The rejected access counted: the retry now outranks the victim.
	if _, stored, err := cacheFill(t, cache, "c", valueLen); err != nil || !stored {
		t.Fatalf("second fill of the once-rejected key: stored=%t err=%v, want stored", stored, err)
	}
	if _, ok := cache.Lookup("b"); ok {
		t.Error("victim b still cached after c's admission, want evicted")
	}
	for _, key := range []string{"a", "c"} {
		if _, ok := cache.Lookup(key); !ok {
			t.Errorf("lookup %s after its admission: miss, want hit", key)
		}
	}
	if st := cache.Stats(); st.Evictions != 1 {
		t.Errorf("evictions after c's admission = %d, want 1", st.Evictions)
	}
}

func TestAdmissionWeightModesRankHotLargeEntriesDifferently(t *testing.T) {
	// ADR-0001's reason for weightable sketch increments: rank by
	// request count alone and a hot large entry loses to small files
	// with a handful of hits. Byte and hybrid weighting admit the same
	// large entry at the same serving count that request-count ranking
	// rejects.
	//
	// Deterministic sizing (single shard): each small entry accounts
	// for 5+4096+256 = 4357 bytes; 211 of them hold 919,327 of the
	// 1MiB quota. The large entry (128KiB) accounts for 11+131072+256
	// = 131,339, so its fill needs an eviction. Each small carries 4
	// hits (1 fill + 3 lookups), which request ranking can never beat
	// in three served requests; the large one's weight is 2 units per
	// access, which beats 4 on the third.
	const (
		smallLen   = 4096
		smallCount = 211
		largeLen   = 131072 // 128KiB = 2 weight units per access
		largeKey   = "iso/big.iso"
		capBytes   = 1 << 20
	)
	for _, tt := range []struct {
		weight domain.AdmissionWeight
		stored bool
	}{
		{domain.WeightRequests, false},
		{domain.WeightBytes, true},
		{domain.WeightHybrid, true},
	} {
		t.Run(string(tt.weight), func(t *testing.T) {
			cache := newRetentionCache(t, capBytes, 22, tt.weight)
			for i := 0; i < smallCount; i++ {
				if _, stored, err := cacheFill(t, cache, fmt.Sprintf("s/%03d", i), smallLen); err != nil || !stored {
					t.Fatalf("fill s/%03d: stored=%t err=%v", i, stored, err)
				}
			}
			for i := 0; i < smallCount; i++ {
				lookupTimes(t, cache, fmt.Sprintf("s/%03d", i), 3)
			}

			// Two streamed rejections, then the deciding fill: three
			// served requests of the large entry in every mode.
			stored, took := warmFill(t, cache, largeKey, largeLen, 3)
			if stored != tt.stored {
				t.Fatalf("large entry after 3 served requests: stored=%t (attempt %d), want %t",
					stored, took, tt.stored)
			}
			if _, ok := cache.Lookup(largeKey); ok != tt.stored {
				t.Errorf("lookup large entry = %t, want %t", ok, tt.stored)
			}
			st := cache.Stats()
			if tt.stored {
				if st.Evictions != 1 {
					t.Errorf("evictions = %d, want 1 (one small made room)", st.Evictions)
				}
				if st.Entries != smallCount {
					t.Errorf("entries = %d, want %d (smallCount - 1 evicted + the large one)", st.Entries, smallCount)
				}
				if st.AccountedBytes > capBytes {
					t.Errorf("accounted bytes = %d exceeds the cap %d", st.AccountedBytes, capBytes)
				}
			} else if st.Evictions != 0 {
				t.Errorf("rejected fills evicted %d entries, want 0", st.Evictions)
			}
		})
	}
}

func TestEvictionOrderProbationThenProtected(t *testing.T) {
	// The segmented order (GLOSSARY: Probation/Protected): a second
	// hit promotes, and eviction yields the window tail first, then the
	// probation tail, and only then the protected tail. The segment —
	// not raw frequency — decides: below, the promoted entry survives
	// six admissions while entries with the same and higher estimates
	// are the ones evicted.
	const (
		valueLen = 100
		capBytes = 3 * 357 // exactly three one-char-key entries
	)
	cache := newRetentionCache(t, capBytes, 22, domain.WeightHybrid)

	// a's second access promotes it; it must outlive everything below.
	cacheFill(t, cache, "a", valueLen)
	cacheFill(t, cache, "b", valueLen)
	cacheFill(t, cache, "c", valueLen)
	lookupTimes(t, cache, "a", 1) // est 2

	// Each warm newcomer displaces the probation tail it beats. a
	// (protected, est 2) survives them all — including d and e at
	// est 2 (equal estimate, non-protected loses) and h and i at
	// est 4 (higher estimate, still a main-space tail before a).
	for _, tt := range []struct {
		key      string
		victim   string
		attempts int
	}{
		{"d", "b", 2}, // victim est 1
		{"e", "c", 2}, // victim est 1
		{"f", "d", 3}, // victim est 2 == a's
		{"g", "e", 3}, // victim est 2
		{"h", "f", 4}, // victim est 3
		{"i", "g", 4}, // victim est 3
	} {
		stored, took := warmFill(t, cache, tt.key, valueLen, tt.attempts)
		if !stored {
			t.Fatalf("warm fill %s never stored (attempts %d)", tt.key, took)
		}
		if took != tt.attempts {
			t.Errorf("warm fill %s stored on attempt %d, want %d", tt.key, took, tt.attempts)
		}
		if _, ok := cache.Lookup(tt.victim); ok {
			t.Errorf("victim %s still cached after %s's admission", tt.victim, tt.key)
		}
		if _, ok := cache.Lookup("a"); !ok {
			t.Fatalf("protected a was evicted by %s, want it surviving every admission", tt.key)
		}
	}
	for _, key := range []string{"h", "i"} {
		if _, ok := cache.Lookup(key); !ok {
			t.Errorf("lookup %s after its admission: miss, want hit", key)
		}
	}
	st := cache.Stats()
	if st.Entries != 3 {
		t.Errorf("entries = %d, want 3 (a protected; h, i in main)", st.Entries)
	}
	if st.Evictions != 6 {
		t.Errorf("evictions = %d, want 6", st.Evictions)
	}
}

func TestOneHitStormDoesNotEvictHotMetadata(t *testing.T) {
	// Scan resistance — the workload's defining property (PLAN, "Long
	// one-hit tail"): a nightly storm of mostly-disjoint one-hit files
	// must not displace the ultra-hot metadata. Storm candidates lose
	// the admission test against their own kind and evict nothing;
	// when a new hot entry arrives, its victim is storm junk, never
	// the metadata.
	const capBytes = 4096
	cache := newRetentionCache(t, capBytes, 22, domain.WeightHybrid)

	// Metadata: 4 entries (accounted 369+373+374+378 = 1494), each
	// carrying 21 hits.
	meta := []string{
		"dists/Release",
		"dists/repomd.xml",
		"dists/Packages.xz",
		"dists/filelists.xml.gz",
	}
	for _, key := range meta {
		if _, stored, err := cacheFill(t, cache, key, 100); err != nil || !stored {
			t.Fatalf("fill %s: stored=%t err=%v", key, stored, err)
		}
		lookupTimes(t, cache, key, 20)
	}

	// The storm: 200 distinct files, each requested exactly once
	// (accounted 370 each). Seven fit the remaining slack; the rest
	// must be rejected without evicting anything.
	for i := 0; i < 200; i++ {
		warmFill(t, cache, fmt.Sprintf("pool/pkg%03d.deb", i), 100, 1)
	}
	st := cache.Stats()
	if st.Entries != 11 {
		t.Errorf("entries after the storm = %d, want 11 (4 metadata + 7 storm files in slack)", st.Entries)
	}
	if st.Evictions != 0 {
		t.Errorf("evictions after the storm = %d, want 0 (one-hit files evict nothing)", st.Evictions)
	}
	for _, key := range meta {
		if _, ok := cache.Lookup(key); !ok {
			t.Errorf("lookup %s after the storm: miss, want hit (scan resistance)", key)
		}
	}

	// A new hot entry arrives mid-storm: its victim is storm junk.
	const newcomer = "iso/hot-v1.iso"
	stored, took := warmFill(t, cache, newcomer, 100, 2)
	if !stored {
		t.Fatalf("hot newcomer never stored (attempts %d)", took)
	}
	if _, ok := cache.Lookup("pool/pkg000.deb"); ok {
		t.Error("oldest storm junk still cached after the newcomer's admission, want it the victim")
	}
	for _, key := range []string{"pool/pkg006.deb", newcomer} {
		if _, ok := cache.Lookup(key); !ok {
			t.Errorf("lookup %s: miss, want hit", key)
		}
	}
	for _, key := range meta {
		if _, ok := cache.Lookup(key); !ok {
			t.Errorf("lookup %s after the newcomer: miss, want hit (never the victim)", key)
		}
	}
	st = cache.Stats()
	if st.Evictions != 1 || st.Entries != 11 {
		t.Errorf("after the newcomer: evictions=%d entries=%d, want 1/11", st.Evictions, st.Entries)
	}
}

func TestSketchHalvingAgesOutOldPopularity(t *testing.T) {
	// User story 9: yesterday's popularity ages out. A sketch that
	// never forgot would keep a dead entry undislodgeable forever;
	// periodic halving decays its estimate until a fresh candidate can
	// displace it.
	const (
		capBytes  = 357 // exactly one entry of 100 bytes (one-char key)
		widthBits = 4   // 64 counters: halving fires every 32 additions
	)
	cache := newRetentionCache(t, capBytes, widthBits, domain.WeightHybrid)

	const hot = "h"
	if _, stored, err := cacheFill(t, cache, hot, 100); err != nil || !stored {
		t.Fatalf("fill %s: stored=%t err=%v", hot, stored, err)
	}
	lookupTimes(t, cache, hot, 15) // estimate saturated at 15

	// The fresh candidate cannot touch the saturated entry.
	const fresh = "c"
	if _, stored, err := cacheFill(t, cache, fresh, 100); err != nil || stored {
		t.Fatalf("fresh candidate vs the saturated entry: stored=%t err=%v, want rejection", stored, err)
	}
	if _, ok := cache.Lookup(hot); !ok {
		t.Fatal("saturated entry was evicted by a first-time candidate")
	}

	// Time passes: a storm of other paths keeps the sketch counting,
	// and every halving halves the idle entry's estimate with it.
	for cycle := 0; cycle < 6; cycle++ {
		for i := 0; i < 32; i++ {
			cacheFill(t, cache, fmt.Sprintf("j/%d", i%40), 90) // rejected; still counted
		}
	}

	// Old popularity has aged out: the fresh entry gets in and the
	// dead one goes.
	stored, took := warmFill(t, cache, fresh, 100, 40)
	if !stored {
		t.Fatalf("fresh entry never displaced the aged one (attempts %d)", took)
	}
	if _, ok := cache.Lookup(hot); ok {
		t.Error("aged-out entry still cached after displacement, want evicted")
	}
	if _, ok := cache.Lookup(fresh); !ok {
		t.Error("lookup fresh entry after its admission: miss, want hit")
	}
}

func TestNewRejectsInvalidRetentionOptions(t *testing.T) {
	for _, tt := range []struct {
		name   string
		opts   memorycache.Options
		wantIn string
	}{
		{"negative window ratio", memorycache.Options{Cap: 1 << 20, Shards: 1, WindowRatio: -0.1}, "window_ratio"},
		{"window ratio of one", memorycache.Options{Cap: 1 << 20, Shards: 1, WindowRatio: 1}, "window_ratio"},
		{"negative protected ratio", memorycache.Options{Cap: 1 << 20, Shards: 1, ProtectedRatio: -1}, "protected_ratio"},
		{"protected ratio above one", memorycache.Options{Cap: 1 << 20, Shards: 1, ProtectedRatio: 1.5}, "protected_ratio"},
		{"sketch width too small", memorycache.Options{Cap: 1 << 20, Shards: 1, SketchWidthBits: 3}, "sketch_width_bits"},
		{"sketch width too large", memorycache.Options{Cap: 1 << 20, Shards: 1, SketchWidthBits: 31}, "sketch_width_bits"},
		{"sketch aging too large", memorycache.Options{Cap: 1 << 20, Shards: 1, SketchAgingAdds: memorycache.MaxSketchAgingAdds + 1}, "sketch_aging_adds"},
		{"unknown weight", memorycache.Options{Cap: 1 << 20, Shards: 1, AdmissionWeight: "tonnes"}, "admission_weight"},
	} {
		_, err := memorycache.New(tt.opts)
		if err == nil {
			t.Fatalf("%s: New succeeded, want error", tt.name)
		}
		if !contains(err.Error(), tt.wantIn) {
			t.Errorf("%s: error = %q, want mentioning %q", tt.name, err, tt.wantIn)
		}
	}

	// Zero values select the defaults, so the cache-core callers
	// (Options{Cap, Shards}) keep building unchanged.
	if _, err := memorycache.New(memorycache.Options{Cap: 1 << 20, Shards: 1}); err != nil {
		t.Errorf("New with default retention options: %v, want success", err)
	}
}

func contains(s, substr string) bool {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
