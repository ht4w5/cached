// bench_test.go is the verification slice's rules evidence (ticket
// 11, PLAN "Verification"): the matcher scan's cost over a realistic
// 20-rule list, pinned by an allocation assertion — the scan runs on
// every request, so it must stay allocation-free, and its time must
// stay a linear-check nuisance rather than a per-request tax. The
// negligibility-versus-hit comparison lives in the httpapi package's
// bench_test.go, where the serving stack is available; the numbers
// from both are recorded in docs/verification.md.

package rules

import (
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

// realisticRules builds a 20-rule list shaped like a production
// mirror's: a pinned exact exception first (first-match-wins order),
// metadata prefixes, archive suffix classification, globs for the
// odd layouts, two regexes, and size bounds. The probed path matches
// none of them — the full 20-rule scan, the worst case every request
// can pay.
func realisticRules() []domain.Rule {
	above := func(n int64) *int64 { return &n }
	below := func(n int64) *int64 { return &n }
	return []domain.Rule{
		{Match: domain.MatchSpec{PathExact: "/dists/stable/Release"}, Aspects: domain.Aspects{Cache: domain.CacheAlways}},
		{Match: domain.MatchSpec{PathPrefix: "/dists/"}},
		{Match: domain.MatchSpec{PathPrefix: "/pool/", PathType: domain.PathTypeDir}, Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Window: time.Minute}}},
		{Match: domain.MatchSpec{PathSuffix: ".iso", SizeAbove: above(2 << 30)}, Aspects: domain.Aspects{Cache: domain.CacheNever}},
		{Match: domain.MatchSpec{PathSuffix: ".iso", SizeBelow: below(2 << 30)}},
		{Match: domain.MatchSpec{PathSuffix: ".deb"}},
		{Match: domain.MatchSpec{PathSuffix: ".rpm"}},
		{Match: domain.MatchSpec{PathSuffix: ".tmp"}, Aspects: domain.Aspects{Cache: domain.CacheNever}},
		{Match: domain.MatchSpec{PathGlob: "/pool/*/*.deb"}},
		{Match: domain.MatchSpec{PathGlob: "/dists/*/Release"}},
		{Match: domain.MatchSpec{PathGlob: "/iso/*.iso"}, Aspects: domain.Aspects{Fill: domain.FillSync}},
		{Match: domain.MatchSpec{PathRegex: `^/mirror-(eu|us)/`}},
		{Match: domain.MatchSpec{PathRegex: `^/snapshot-[0-9]{4}/`}, Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Never: true}}},
		{Match: domain.MatchSpec{PathPrefix: "/iso/"}},
		{Match: domain.MatchSpec{PathExact: "/favicon.ico"}, Aspects: domain.Aspects{Cache: domain.CacheNever}},
		{Match: domain.MatchSpec{PathExact: "/robots.txt"}},
		{Match: domain.MatchSpec{PathSuffix: ".sha256"}},
		{Match: domain.MatchSpec{SizeAbove: above(1 << 30)}, Aspects: domain.Aspects{Fill: domain.FillAsync}},
		{Match: domain.MatchSpec{SizeBelow: below(4096), PathSuffix: ".json"}},
		{Match: domain.MatchSpec{PathPrefix: "/logs/"}},
	}
}

// mustRealisticSet compiles the realistic list, failing on the same
// invalid patterns startup would reject.
func mustRealisticSet(tb testing.TB) *Set {
	tb.Helper()
	set, err := Compile(realisticRules())
	if err != nil {
		tb.Fatalf("Compile: %v", err)
	}
	return set
}

// BenchmarkMatch20Rules is the full-scan cost: a path no rule
// matches, so all twenty conditions evaluate — exact/prefix/suffix
// string checks, two globs, two compiled regexes, and the size
// bounds' short-circuit ordering.
func BenchmarkMatch20Rules(b *testing.B) {
	set := mustRealisticSet(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		set.Match("/definitely/not/covered/by/any/rule/file.bin", 12345, domain.PathTypeFile)
	}
}

// BenchmarkMatchFirstRule is the other end: the exact match at the
// head of the list, the cheapest possible resolution.
func BenchmarkMatchFirstRule(b *testing.B) {
	set := mustRealisticSet(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		set.Match("/dists/stable/Release", 18, domain.PathTypeFile)
	}
}

// TestMatchScanAllocs pins the scan's allocation budget at zero: the
// matcher evaluates precompiled conditions against borrowed strings
// and must not allocate per request — a matcher that allocates taxes
// every request twice (allocation plus GC pressure on the hot path).
func TestMatchScanAllocs(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts are inflated under -race")
	}
	set := mustRealisticSet(t)
	noMatch := "/definitely/not/covered/by/any/rule/file.bin"
	allocs := testing.AllocsPerRun(1000, func() {
		set.Match(noMatch, 12345, domain.PathTypeFile)
	})
	if allocs > 0 {
		t.Fatalf("20-rule scan allocates %.0f/op, want 0", allocs)
	}
}
