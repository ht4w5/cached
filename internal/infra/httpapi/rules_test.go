// Path-rule tests (ticket 07) at the pre-agreed HTTP boundary: the
// real handler over a fixture repo, with rules compiled from typed
// domain specs and every aspect observable through Cached-Status, the
// origin-read counting source, and the rule-decision counters — never
// through private internals.
package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/rules"
)

// newRulesServer starts the real handler over a fixture repository
// with compiled path rules, a counting source, and the global
// revalidation TTL the freshness tests default (0 = stat every hit).
func newRulesServer(t *testing.T, o cacheOptions, specs []domain.Rule) (*httptest.Server, *countingSource, *memorycache.Cache) {
	t.Helper()
	return newRulesServerRoot(t, o, specs, newFixtureRepo(t), 0)
}

// newRulesServerRoot is newRulesServer over a chosen repository root
// and global revalidation TTL.
func newRulesServerRoot(t *testing.T, o cacheOptions, specs []domain.Rule, root string, revalidateTTL time.Duration) (*httptest.Server, *countingSource, *memorycache.Cache) {
	t.Helper()
	if o.syncFillMax == 0 {
		o.syncFillMax = 1 << 30 // every fixture miss stays in sync territory
	}
	origin, err := fsorigin.New(root)
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	src := &countingSource{FileSource: origin}
	ruleSet, err := rules.Compile(specs)
	if err != nil {
		t.Fatalf("rules.Compile: %v", err)
	}
	cache, err := memorycache.New(memorycache.Options{
		Cap:          o.cap,
		Shards:       o.shards,
		MinAccesses:  o.minAccesses,
		AccessWindow: o.accessWindow,
	})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	files := app.NewFileServer(src, cache, o.maxEntrySize, o.syncFillMax, revalidateTTL, ruleSet)
	srv := httptest.NewServer(NewHandler(files))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { stopLoaders(files) })
	return srv, src, cache
}

func TestCacheNeverRuleStreamsBypassWithoutCacheWork(t *testing.T) {
	// `cache: never` banishes a path from the cache: every request
	// streams (BYPASS), the origin is read once per response, and no
	// cache work happens at all — no lookup means no origin stat either
	// (the stream stats its own open handle), nothing is ever stored.
	srv, src, cache := newRulesServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 1 << 30,
		shards:       32,
	}, []domain.Rule{{
		Match:   domain.MatchSpec{PathSuffix: ".txt"},
		Aspects: domain.Aspects{Cache: domain.CacheNever},
	}})

	for i := 0; i < 2; i++ {
		resp, body := get(t, srv, "/file.txt")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %d: status = %d, want 200", i+1, resp.StatusCode)
		}
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Errorf("GET %d Cached-Status = %q, want BYPASS", i+1, got)
		}
		if string(body) != fileContent() {
			t.Errorf("GET %d body differs from the origin bytes", i+1)
		}
	}

	if got := src.opens.Load(); got != 2 {
		t.Errorf("origin opens = %d, want 2 (one read per bypass)", got)
	}
	if got := src.stats.Load(); got != 0 {
		t.Errorf("origin stats = %d, want 0 (no lookup, no mode-decision stat)", got)
	}
	st := cache.Stats()
	if st.Entries != 0 || st.AccountedBytes != 0 {
		t.Errorf("cache holds entries=%d accounted=%d, want nothing stored", st.Entries, st.AccountedBytes)
	}
	if st.Bypasses != 2 {
		t.Errorf("bypasses = %d, want 2", st.Bypasses)
	}
	if st.RuleNeverBypasses != 2 {
		t.Errorf("never-bypasses = %d, want 2 (one per streamed response)", st.RuleNeverBypasses)
	}
	if st.Hits != 0 || st.Misses != 0 || st.SyncFills != 0 || st.AsyncFills != 0 {
		t.Errorf("decisions/fills ran on a never path: %+v", st)
	}

	// Other paths keep their normal flow: the .bin file caches.
	resp, _ := get(t, srv, "/file.bin")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Errorf("unmatched path Cached-Status = %q, want MISS", got)
	}
}

func TestCacheNeverRuleOnMissingPathIsStill404(t *testing.T) {
	// A never path still resolves against the origin: a missing file
	// 404s exactly like the global policy would answer it.
	srv, _, _ := newRulesServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 1 << 30,
		shards:       32,
	}, []domain.Rule{{
		Match:   domain.MatchSpec{PathPrefix: "/"},
		Aspects: domain.Aspects{Cache: domain.CacheNever},
	}})

	resp, _ := get(t, srv, "/no-such-file")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusNotFound)
	}
}

func TestRevalidateNeverSkipsAllFreshnessWork(t *testing.T) {
	// `revalidate: never` marks a path immutable: hits skip the
	// per-hit origin stat entirely — even after the origin file
	// changed, the entry is trusted until memory pressure evicts it
	// (GLOSSARY: assume fresh; the operator vowed the content never
	// changes, and the stat is the price they opted out of).
	srv, src, cache, root := newRulesServerTTL(t, 0, []domain.Rule{{
		Match:   domain.MatchSpec{PathExact: "/file.txt"},
		Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Never: true}},
	}})

	resp, _ := get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("warm-up GET Cached-Status = %q, want MISS", got)
	}
	if got := src.stats.Load(); got != 1 {
		t.Fatalf("origin stats after the fill = %d, want 1 (the miss's mode-decision stat)", got)
	}

	// Hits serve from RAM without any stat.
	for i := 0; i < 2; i++ {
		resp, body := get(t, srv, "/file.txt")
		if got := resp.Header.Get("Cached-Status"); got != "HIT" {
			t.Fatalf("GET %d Cached-Status = %q, want HIT", i+1, got)
		}
		if string(body) != fileContent() {
			t.Error("HIT served bytes that differ from the cached content")
		}
		if got := src.stats.Load(); got != 1 {
			t.Fatalf("GET %d origin stats = %d, want 1 (never revalidates)", i+1, got)
		}
	}

	// The origin changes; the immutable path never notices — that is
	// the documented contract the operator opted into.
	refile(t, root, "file.txt", "mutated under an immutable rule, new length", fileModTime().Add(time.Hour))
	resp, body := get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("GET after mutation Cached-Status = %q, want HIT (freshness work skipped)", got)
	}
	if string(body) != fileContent() {
		t.Error("immutable-path HIT served bytes that differ from the pinned entry")
	}
	if got := src.stats.Load(); got != 1 {
		t.Fatalf("origin stats after mutation = %d, want 1 (no stat ever ran)", got)
	}

	// Other paths keep revalidating every hit (the global TTL is 0).
	resp, _ = get(t, srv, "/sub/nested.txt") // MISS
	statsAfterMiss := src.stats.Load()
	resp, _ = get(t, srv, "/sub/nested.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("other-path GET Cached-Status = %q, want HIT", got)
	}
	if got := src.stats.Load(); got != statsAfterMiss+1 {
		t.Errorf("other-path origin stats = %d, want %d (global policy still revalidates)", got, statsAfterMiss+1)
	}
	st := cache.Stats()
	if st.Hits != 4 {
		t.Errorf("hits = %d, want 4 (three on the immutable path, one on the global path)", st.Hits)
	}
}

// newRulesServerTTL is newRulesServer with an explicit global
// revalidation TTL and the standard fixture repo.
func newRulesServerTTL(t *testing.T, revalidateTTL time.Duration, specs []domain.Rule) (*httptest.Server, *countingSource, *memorycache.Cache, string) {
	t.Helper()
	root := newFixtureRepo(t)
	srv, src, cache := newRulesServerRoot(t, cacheOptions{
		cap:          32 << 20, // per-shard quota 1MiB: big.bin fits
		maxEntrySize: 1 << 30,
		syncFillMax:  4096, // big.bin is async territory
		shards:       32,
	}, specs, root, revalidateTTL)
	return srv, src, cache, root
}

func TestRevalidateWindowOverridesGlobalTTL(t *testing.T) {
	// A per-rule window beats the global TTL in both directions: a
	// long rule window batches the stats a 0s global would do every
	// hit, and a 0s rule window stats every hit inside a batching
	// global window.
	t.Run("rule window longer than the global every-hit default", func(t *testing.T) {
		srv, src, _, _ := newRulesServerTTL(t, 0, []domain.Rule{{
			Match: domain.MatchSpec{PathPrefix: "/sub/"},
			Aspects: domain.Aspects{
				Revalidate: domain.RevalidateOverride{Set: true, Window: time.Hour},
			},
		}})

		resp, _ := get(t, srv, "/sub/nested.txt")
		if got := resp.Header.Get("Cached-Status"); got != "MISS" {
			t.Fatalf("warm-up GET Cached-Status = %q, want MISS", got)
		}
		statsAfterMiss := src.stats.Load()
		for i := 0; i < 2; i++ {
			resp, _ := get(t, srv, "/sub/nested.txt")
			if got := resp.Header.Get("Cached-Status"); got != "HIT" {
				t.Fatalf("GET %d Cached-Status = %q, want HIT", i+1, got)
			}
			if got := src.stats.Load(); got != statsAfterMiss {
				t.Errorf("GET %d origin stats = %d, want %d (the rule window batches them)", i+1, got, statsAfterMiss)
			}
		}

		// Unmatched paths keep the global 0s: every hit stats.
		resp, _ = get(t, srv, "/file.txt") // MISS
		statsAfterMiss = src.stats.Load()
		resp, _ = get(t, srv, "/file.txt")
		if got := resp.Header.Get("Cached-Status"); got != "HIT" {
			t.Fatalf("unmatched GET Cached-Status = %q, want HIT", got)
		}
		if got := src.stats.Load(); got != statsAfterMiss+1 {
			t.Errorf("unmatched GET origin stats = %d, want %d (the global default stats every hit)", got, statsAfterMiss+1)
		}
	})

	t.Run("rule window tighter than a batching global", func(t *testing.T) {
		srv, src, _, _ := newRulesServerTTL(t, time.Hour, []domain.Rule{{
			Match: domain.MatchSpec{PathPrefix: "/sub/"},
			Aspects: domain.Aspects{
				Revalidate: domain.RevalidateOverride{Set: true, Window: 0},
			},
		}})

		resp, _ := get(t, srv, "/sub/nested.txt")
		if got := resp.Header.Get("Cached-Status"); got != "MISS" {
			t.Fatalf("warm-up GET Cached-Status = %q, want MISS", got)
		}
		statsAfterMiss := src.stats.Load()
		resp, _ = get(t, srv, "/sub/nested.txt")
		if got := resp.Header.Get("Cached-Status"); got != "HIT" {
			t.Fatalf("GET Cached-Status = %q, want HIT", got)
		}
		if got := src.stats.Load(); got != statsAfterMiss+1 {
			t.Errorf("origin stats = %d, want %d (the rule's 0s window stats every hit)", got, statsAfterMiss+1)
		}
	})
}

func TestFillAsyncRuleStreamsSmallFileThenHits(t *testing.T) {
	// `fill: async` forces the async mode regardless of size: a small
	// file (sync territory by the global cutoff) streams immediately
	// (BYPASS) while one background loader fills it; the next GET
	// hits RAM. First-byte latency never waits for the read.
	srv, src, cache := newRulesServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 1 << 30,
		syncFillMax:  1 << 30, // everything is sync territory by size
		shards:       32,
	}, []domain.Rule{{
		Match:   domain.MatchSpec{PathExact: "/file.txt"},
		Aspects: domain.Aspects{Fill: domain.FillAsync},
	}})

	resp, body := get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("forced-async GET Cached-Status = %q, want BYPASS (the request streams)", got)
	}
	if string(body) != fileContent() {
		t.Error("forced-async body differs from the origin bytes")
	}

	pollUntil(t, 5*time.Second, "the forced background fill did not complete", func() bool {
		return cache.Stats().Entries == 1
	})
	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("GET after the forced fill Cached-Status = %q, want HIT", got)
	}
	if string(body) != fileContent() {
		t.Error("HIT body differs from the origin bytes")
	}

	st := cache.Stats()
	if st.SyncFills != 0 || st.AsyncFills != 1 {
		t.Errorf("fills sync/async = %d/%d, want 0/1 (the rule forced async)", st.SyncFills, st.AsyncFills)
	}
	if st.RuleForcedFills != 1 {
		t.Errorf("forced fills = %d, want 1 (the aspect overrode the size default)", st.RuleForcedFills)
	}
	// The miss's mode-decision stat plus the HIT's revalidation stat
	// (the global TTL is 0 — every hit revalidates).
	if got := src.stats.Load(); got != 2 {
		t.Errorf("origin stats = %d, want 2 (the miss stat plus the hit's revalidation)", got)
	}
}

func TestFillSyncRuleServesLargeFileFromRam(t *testing.T) {
	// `fill: sync` forces the sync mode regardless of size: a large
	// file (async territory by the global cutoff) is read in full
	// while the request waits, then served from RAM (MISS); the next
	// GET hits. The operator pinned this path's latency to the read.
	srv, src, cache := newRulesServer(t, cacheOptions{
		cap:          32 << 20, // per-shard quota 1MiB: big.bin fits
		maxEntrySize: 1 << 30,
		syncFillMax:  4096, // big.bin is async territory by size
		shards:       32,
	}, []domain.Rule{{
		Match:   domain.MatchSpec{PathExact: "/big.bin"},
		Aspects: domain.Aspects{Fill: domain.FillSync},
	}})

	resp, body := get(t, srv, "/big.bin")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("forced-sync GET Cached-Status = %q, want MISS (the request waited for the fill)", got)
	}
	if string(body) != bigContent() {
		t.Error("forced-sync body differs from the origin bytes")
	}
	resp, body = get(t, srv, "/big.bin")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("second GET Cached-Status = %q, want HIT", got)
	}
	if string(body) != bigContent() {
		t.Error("HIT body differs from the origin bytes")
	}

	st := cache.Stats()
	if st.SyncFills != 1 || st.AsyncFills != 0 {
		t.Errorf("fills sync/async = %d/%d, want 1/0 (the rule forced sync)", st.SyncFills, st.AsyncFills)
	}
	if st.RuleForcedFills != 1 {
		t.Errorf("forced fills = %d, want 1 (the aspect overrode the size default)", st.RuleForcedFills)
	}
	if got := src.opens.Load(); got != 1 {
		t.Errorf("origin opens = %d, want 1 (the sync fill read once; hits never read)", got)
	}
}

func TestCacheAlwaysOverridesEntrySizeCutoff(t *testing.T) {
	// `cache: always` overrides cache.max_entry_size: a file over the
	// admission cutoff — normally streamed BYPASS, never stored — is
	// admitted anyway and serves MISS then HIT. The forced admission
	// counter accumulates per executed fill.
	srv, _, cache := newRulesServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 10, // every fixture file is over the cutoff
		shards:       32,
	}, []domain.Rule{{
		Match:   domain.MatchSpec{PathExact: "/file.txt"},
		Aspects: domain.Aspects{Cache: domain.CacheAlways},
	}})

	resp, body := get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("forced GET Cached-Status = %q, want MISS (admitted despite the cutoff)", got)
	}
	if string(body) != fileContent() {
		t.Error("forced GET body differs from the origin bytes")
	}
	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("second GET Cached-Status = %q, want HIT", got)
	}
	if string(body) != fileContent() {
		t.Error("HIT body differs from the origin bytes")
	}

	st := cache.Stats()
	if st.Entries != 1 {
		t.Errorf("entries = %d, want 1 (the cutoff was overridden)", st.Entries)
	}
	if st.RuleForcedAdmissions != 1 {
		t.Errorf("forced admissions = %d, want 1", st.RuleForcedAdmissions)
	}

	// Unmatched paths keep the cutoff: they stream and never store.
	resp, _ = get(t, srv, "/file.bin")
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Errorf("unmatched GET Cached-Status = %q, want BYPASS (the cutoff still binds)", got)
	}
	if st := cache.Stats(); st.Entries != 1 {
		t.Errorf("entries after unmatched GET = %d, want 1 (only the forced one)", st.Entries)
	}
}

func TestCacheAlwaysWaivesTheRetentionAdmissionTest(t *testing.T) {
	// `cache: always` skips the W-TinyLFU admission test itself, not
	// just the entry-size cutoff: a one-hit candidate that would lose
	// the sketch victim test under pressure (streamed BYPASS under the
	// global policy) is stored anyway.
	//
	// Deterministic sizing (single shard, sequential requests):
	// file.txt accounts for 8+1000+256 = 1264, file.bin for 8+15+256
	// = 279, sub/nested.txt for 14+14+256 = 284; a cap of 1543 holds
	// exactly the first two, so the nested fill faces victims.
	srv, _, cache := newRulesServer(t, cacheOptions{
		cap:          1543,
		maxEntrySize: 1 << 30,
		shards:       1,
	}, []domain.Rule{{
		Match:   domain.MatchSpec{PathPrefix: "/sub/"},
		Aspects: domain.Aspects{Cache: domain.CacheAlways},
	}})

	for _, p := range []string{"/file.txt", "/file.txt", "/file.bin"} {
		resp, _ := get(t, srv, p)
		if got := resp.Header.Get("Cached-Status"); got == "BYPASS" {
			t.Fatalf("warm-up GET %s was BYPASS; the fixture sizing is off", p)
		}
	}

	// The one-hit nested file loses the admission test under the
	// global policy — but its rule forces admission: MISS, stored.
	resp, body := get(t, srv, "/sub/nested.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("forced one-hit GET Cached-Status = %q, want MISS (admission waived)", got)
	}
	if string(body) != "nested content" {
		t.Error("forced one-hit body differs from the origin bytes")
	}
	if st := cache.Stats(); st.RuleForcedAdmissions != 1 {
		t.Errorf("forced admissions = %d, want 1", st.RuleForcedAdmissions)
	}
	resp, body = get(t, srv, "/sub/nested.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("second forced GET Cached-Status = %q, want HIT", got)
	}
	if string(body) != "nested content" {
		t.Error("HIT body differs from the origin bytes")
	}
}

func TestCacheAlwaysNeverOverridesTheHardCap(t *testing.T) {
	// `cache: always` can force a file past the admission test and the
	// entry-size cutoff — but NEVER past cache.max_size: a file that
	// cannot fit under the hard cap streams BYPASS and bumps the warn
	// counter (the OOM guard; PLAN, two limits). A cap of 300 bytes
	// cannot hold any fixture file once overhead is charged.
	t.Run("sync forced fill", func(t *testing.T) {
		srv, src, cache := newRulesServer(t, cacheOptions{
			cap:          300,
			maxEntrySize: 1 << 30,
			shards:       32,
		}, []domain.Rule{{
			Match:   domain.MatchSpec{PathPrefix: "/"},
			Aspects: domain.Aspects{Cache: domain.CacheAlways},
		}})

		for i := 0; i < 2; i++ {
			resp, body := get(t, srv, "/big.bin")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %d: status = %d, want 200", i+1, resp.StatusCode)
			}
			if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
				t.Errorf("GET %d Cached-Status = %q, want BYPASS (the cap refused the forced fill)", i+1, got)
			}
			if string(body) != bigContent() {
				t.Errorf("GET %d body differs from the origin bytes", i+1)
			}
		}

		st := cache.Stats()
		if st.Entries != 0 || st.AccountedBytes != 0 || st.ReservedBytes != 0 {
			t.Errorf("cache after refused forced fills: entries=%d accounted=%d reserved=%d, want all 0",
				st.Entries, st.AccountedBytes, st.ReservedBytes)
		}
		if st.RuleAlwaysCapRefusals != 2 {
			t.Errorf("always-cap refusals = %d, want 2 (one per executed forced fill)", st.RuleAlwaysCapRefusals)
		}
		if st.RuleForcedAdmissions != 0 {
			t.Errorf("forced admissions = %d, want 0 (nothing was stored)", st.RuleForcedAdmissions)
		}
		// Each refused forced fill opened one handle for the read attempt
		// and fell back to a second handle for the streamed copy.
		if got := src.opens.Load(); got != 4 {
			t.Errorf("origin opens = %d, want 4 (a fill attempt plus a streamed copy per GET)", got)
		}
	})

	t.Run("async forced fill", func(t *testing.T) {
		// The same refusal inside the background loader: the request
		// already streamed, so the refused fill is silent — except for
		// the warn counter, which is exactly how operators see a rule
		// that can never be satisfied.
		srv, _, cache := newRulesServer(t, cacheOptions{
			cap:          300,
			maxEntrySize: 1 << 30,
			syncFillMax:  4096, // big.bin is async territory
			shards:       32,
		}, []domain.Rule{{
			Match:   domain.MatchSpec{PathPrefix: "/big"},
			Aspects: domain.Aspects{Cache: domain.CacheAlways},
		}})

		resp, body := get(t, srv, "/big.bin")
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Fatalf("forced-async GET Cached-Status = %q, want BYPASS", got)
		}
		if string(body) != bigContent() {
			t.Error("forced-async body differs from the origin bytes")
		}
		pollUntil(t, 5*time.Second, "the refused loader attempt did not run", func() bool {
			return cache.Stats().RuleAlwaysCapRefusals == 1
		})

		st := cache.Stats()
		if st.Entries != 0 || st.ReservedBytes != 0 {
			t.Errorf("cache after the refused loader: entries=%d reserved=%d, want 0/0", st.Entries, st.ReservedBytes)
		}
		if st.RuleForcedAdmissions != 0 {
			t.Errorf("forced admissions = %d, want 0", st.RuleForcedAdmissions)
		}
		if st.AsyncFills != 1 {
			t.Errorf("async fills = %d, want 1 (the loader ran once)", st.AsyncFills)
		}
	})
}

func TestExceptionRuleOrderedFirstWins(t *testing.T) {
	// The ticket's ordering scenario, end to end: "cache /debian/
	// except .iso" — the .iso exception sits BEFORE the broader
	// /debian/ rule, so an ISO under /debian/ streams while its
	// neighbors are force-admitted (ADR-0003: first match wins, and
	// exceptions are expressed by ordering).
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("debian/hot.deb", "a hot package body")
	write("debian/huge.iso", "an ISO body")

	srv, _, cache := newRulesServerRoot(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 10, // the always rule must beat this cutoff
		shards:       32,
	}, []domain.Rule{
		{
			Match:   domain.MatchSpec{PathSuffix: ".iso"},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		},
		{
			Match:   domain.MatchSpec{PathPrefix: "/debian/"},
			Aspects: domain.Aspects{Cache: domain.CacheAlways},
		},
	}, root, 0)

	// The exception wins for the ISO: streamed, never stored.
	for i := 0; i < 2; i++ {
		resp, body := get(t, srv, "/debian/huge.iso")
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Errorf("ISO GET %d Cached-Status = %q, want BYPASS (the exception rule was placed first)", i+1, got)
		}
		if string(body) != "an ISO body" {
			t.Errorf("ISO GET %d body differs from the origin bytes", i+1)
		}
	}

	// The broader rule wins for the package: admitted despite the
	// entry-size cutoff, MISS then HIT.
	resp, body := get(t, srv, "/debian/hot.deb")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("deb GET Cached-Status = %q, want MISS (the broader rule force-admitted it)", got)
	}
	if string(body) != "a hot package body" {
		t.Error("deb GET body differs from the origin bytes")
	}
	resp, body = get(t, srv, "/debian/hot.deb")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("second deb GET Cached-Status = %q, want HIT", got)
	}
	if string(body) != "a hot package body" {
		t.Error("second deb GET body differs from the origin bytes")
	}

	st := cache.Stats()
	if st.Entries != 1 {
		t.Errorf("entries = %d, want 1 (the ISO never stored)", st.Entries)
	}
	if st.RuleNeverBypasses != 2 {
		t.Errorf("never-bypasses = %d, want 2 (the ISO streamed twice)", st.RuleNeverBypasses)
	}
	if st.RuleForcedAdmissions != 1 {
		t.Errorf("forced admissions = %d, want 1 (the deb)", st.RuleForcedAdmissions)
	}
}

func TestStaleRefillInAsyncTerritoryAnswersBypass(t *testing.T) {
	// The deliberate reconciliation of ticket 06's post-merge note:
	// a cached file whose refill is async-territory answers BYPASS,
	// not STALE. GLOSSARY BYPASS covers exactly this response —
	// "streamed from origin without being cached for this request
	// (... async fill in flight)" — while STALE means "this request
	// re-filled and served fresh bytes", which a streaming request did
	// not do; and the decision-labeled latency histogram (user story
	// 24) stays honest: streamed responses carry disk latency, so
	// they are BYPASS. This test pins that choice.
	srv, src, cache, root := newRulesServerTTL(t, 0, nil)
	// No rules: the size default makes big.bin async territory and
	// the revalidate TTL 0 stats every hit.

	// Warm the entry through the normal async fill.
	resp, body := get(t, srv, "/big.bin")
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("cold large GET Cached-Status = %q, want BYPASS", got)
	}
	if string(body) != bigContent() {
		t.Error("cold large GET body differs from the origin bytes")
	}
	pollUntil(t, 5*time.Second, "the background fill did not complete", func() bool {
		return cache.Stats().Entries == 1
	})

	// The repo sync mutates the file in place — with new content
	// still in async territory, so the refill streams.
	newContent := bigContent() + "post-sync tail of a new length"
	newMod := fileModTime().Add(4 * time.Hour)
	wantETag := fmt.Sprintf(`"%x-%x"`, newMod.Unix(), int64(len(newContent)))
	refile(t, root, "big.bin", newContent, newMod)

	statsBefore, opensBefore := src.stats.Load(), src.opens.Load()
	resp, body = get(t, srv, "/big.bin")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET after change: status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Fatalf("GET after change Cached-Status = %q, want BYPASS (the streamed stale refill)", got)
	}
	if string(body) != newContent {
		t.Error("GET after change served bytes that are not the new origin content")
	}
	if got := resp.Header.Get("ETag"); got != wantETag {
		t.Errorf("ETag = %q, want the streamed state's %q", got, wantETag)
	}
	// The stale flow ran one revalidation stat, found the mismatch,
	// and the request streamed its own fresh copy.
	if got := src.stats.Load(); got != statsBefore+2 {
		t.Errorf("origin stats = %d, want %d (one revalidation plus the refill's mode stat)", got, statsBefore+2)
	}
	if got := src.opens.Load(); got != opensBefore+2 {
		t.Errorf("origin opens = %d, want %d more (the request's streamed copy and the loader's read)", got-opensBefore, 2)
	}

	st := cache.Stats()
	if st.Stales != 0 {
		t.Errorf("stales = %d, want 0 (the change was answered BYPASS, not STALE)", st.Stales)
	}
	if st.Bypasses != 2 {
		t.Errorf("bypasses = %d, want 2 (the cold miss and the streamed refill)", st.Bypasses)
	}

	// The background refill lands; the next GET serves the new bytes
	// from RAM.
	pollUntil(t, 5*time.Second, "the background refill did not complete", func() bool {
		return cache.Stats().Entries == 1
	})
	resp, body = get(t, srv, "/big.bin")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("GET after the refill Cached-Status = %q, want HIT", got)
	}
	if string(body) != newContent {
		t.Error("HIT after the refill served bytes that are not the new origin content")
	}

	// And a sync-territory stale refill still answers STALE: the
	// decision describes how the request was served.
	refile(t, root, "file.txt", "post-sync small file with a new length", newMod)
	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("small warm-up Cached-Status = %q, want MISS", got)
	}
	refile(t, root, "file.txt", "post-sync small file with another new length", newMod.Add(time.Hour))
	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Fatalf("small stale GET Cached-Status = %q, want STALE (re-filled and served from RAM)", got)
	}
	if string(body) != "post-sync small file with another new length" {
		t.Error("STALE body differs from the fresh origin content")
	}
	if st := cache.Stats(); st.Stales != 1 {
		t.Errorf("stales = %d, want 1 (the sync refill)", st.Stales)
	}
}

func TestRuleDecisionsAccumulateAcrossAspects(t *testing.T) {
	// The rule-decision counters accumulate in-domain for the metrics
	// slice (09): one serving pass exercising never, always, and a
	// forced fill leaves one count per decision, while the global
	// policy counts nothing.
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.iso", "an ISO body")
	write("big.bin", bigContent())
	write("plain.txt", fileContent())

	srv, _, cache := newRulesServerRoot(t, cacheOptions{
		cap:          32 << 20, // per-shard quota 1MiB: big.bin fits
		maxEntrySize: 1 << 30,
		syncFillMax:  4096, // big.bin is async territory by size
		shards:       32,
	}, []domain.Rule{
		{
			Match:   domain.MatchSpec{PathSuffix: ".iso"},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		},
		{
			Match:   domain.MatchSpec{PathPrefix: "/big"},
			Aspects: domain.Aspects{Cache: domain.CacheAlways, Fill: domain.FillSync},
		},
	}, root, 0)

	// The global policy path counts no rule decision.
	resp, _ := get(t, srv, "/plain.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("global-policy GET Cached-Status = %q, want MISS", got)
	}

	// never: two streamed responses.
	for i := 0; i < 2; i++ {
		resp, body := get(t, srv, "/a.iso")
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Errorf("never GET %d Cached-Status = %q, want BYPASS", i+1, got)
		}
		if string(body) != "an ISO body" {
			t.Errorf("never GET %d body differs from the origin bytes", i+1)
		}
	}

	// always + forced sync on the large file: one forced fill, stored.
	resp, _ = get(t, srv, "/big.bin")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("forced GET Cached-Status = %q, want MISS", got)
	}

	st := cache.Stats()
	if st.RuleNeverBypasses != 2 {
		t.Errorf("never-bypasses = %d, want 2", st.RuleNeverBypasses)
	}
	if st.RuleForcedAdmissions != 1 {
		t.Errorf("forced admissions = %d, want 1", st.RuleForcedAdmissions)
	}
	if st.RuleForcedFills != 1 {
		t.Errorf("forced fills = %d, want 1 (sync forced on async territory)", st.RuleForcedFills)
	}
	if st.RuleAlwaysCapRefusals != 0 {
		t.Errorf("always-cap refusals = %d, want 0 (the forced fill fit)", st.RuleAlwaysCapRefusals)
	}
	if st.Entries != 2 {
		t.Errorf("entries = %d, want 2 (the global-policy file plus the forced one)", st.Entries)
	}
}
