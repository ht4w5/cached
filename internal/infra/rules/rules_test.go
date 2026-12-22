// Path-rule tests (ticket 07) at the pre-agreed domain.RuleSet seam
// (spec seam 3): pure compile/match over typed domain rules — every
// matcher kind including path_type, AND-composition, first-match-wins
// ordering, fail-fast validation, and override inheritance. The rules
// compile once; evaluation is a linear scan (ADR-0003).
package rules

import (
	"strings"
	"testing"

	"github.com/ht4w5/cached/internal/domain"
)

// ptr is a shorthand for building size bounds.
func ptr(n int64) *int64 { return &n }

// CompileOrFail compiles specs or fails the test — the fail-fast
// behaviors get their own dedicated tests.
func CompileOrFail(t *testing.T, specs []domain.Rule) *Set {
	t.Helper()
	set, err := Compile(specs)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return set
}

func TestMatchEveryPathMatcherKind(t *testing.T) {
	kinds := []struct {
		name string
		spec domain.Rule
		hits []string
		miss []string
	}{
		{
			"path_exact",
			domain.Rule{Match: domain.MatchSpec{PathExact: "/debian/Release"}},
			[]string{"/debian/Release"},
			[]string{"/debian/Release.gpg", "/debian/", "/debian/dists/Release"},
		},
		{
			"path_prefix",
			domain.Rule{Match: domain.MatchSpec{PathPrefix: "/debian/"}},
			[]string{"/debian/", "/debian/pool/main/a/a.deb"},
			[]string{"/debian", "/ubuntu/pool/x.deb", "/debianissa/x"},
		},
		{
			"path_suffix",
			domain.Rule{Match: domain.MatchSpec{PathSuffix: ".iso"}},
			[]string{"/isos/rocky.iso", "/rocky-9.iso"},
			[]string{"/isos/rocky.iso.sha256", "/isos/rocky.ISO"},
		},
		{
			"path_regex",
			domain.Rule{Match: domain.MatchSpec{PathRegex: `^/pool/.*\.ddeb$`}},
			[]string{"/pool/main/a/a.ddeb", "/pool/x.ddeb"},
			[]string{"/pool/main/a/a.deb", "/pool/a.ddeb.bak", "/other/a.ddeb"},
		},
		{
			"path_glob",
			domain.Rule{Match: domain.MatchSpec{PathGlob: "/debian/pool/main/*"}},
			[]string{"/debian/pool/main/a.deb", "/debian/pool/main/"},
			[]string{"/debian/pool/main/a/a.deb", "/debian/pool/extra/x.deb"}, // * does not cross /
		},
	}
	for _, k := range kinds {
		t.Run(k.name, func(t *testing.T) {
			set := CompileOrFail(t, []domain.Rule{k.spec})
			for _, p := range k.hits {
				if got := set.Match(p, 0, domain.PathTypeAny); got != (domain.Aspects{}) {
					t.Errorf("Match(%q) = %+v, want a match (unset aspects)", p, got)
				}
			}
			for _, p := range k.miss {
				if got := set.Match(p, 0, domain.PathTypeAny); got != (domain.Aspects{}) {
					t.Errorf("Match(%q) = %+v, want no match", p, got)
				}
			}
		})
	}
}

func TestMatchSizeBoundsCompareRequestSize(t *testing.T) {
	// size_above and size_below compare the size the caller brings —
	// the entry size on hits, the stat size on misses; never extra IO.
	set := CompileOrFail(t, []domain.Rule{{
		Match: domain.MatchSpec{SizeAbove: ptr(2 << 30)},
	}})
	if got := set.Match("/any/path", 2<<30+1, domain.PathTypeAny); got != (domain.Aspects{}) {
		t.Errorf("size 2GiB+1 = %+v, want a match", got)
	}
	if got := set.Match("/any/path", 2<<30, domain.PathTypeAny); got != (domain.Aspects{}) {
		t.Errorf("size exactly 2GiB = %+v, want no match (above is strict)", got)
	}

	set = CompileOrFail(t, []domain.Rule{{
		Match: domain.MatchSpec{SizeBelow: ptr(64 << 10)},
	}})
	if got := set.Match("/any/path", 64<<10-1, domain.PathTypeAny); got != (domain.Aspects{}) {
		t.Errorf("size 64KiB-1 = %+v, want a match", got)
	}
	if got := set.Match("/any/path", 64<<10, domain.PathTypeAny); got != (domain.Aspects{}) {
		t.Errorf("size exactly 64KiB = %+v, want no match (below is strict)", got)
	}

	// Both bounds together express a range.
	set = CompileOrFail(t, []domain.Rule{{
		Match: domain.MatchSpec{SizeAbove: ptr(1 << 20), SizeBelow: ptr(1 << 30)},
	}})
	if got := set.Match("/any/path", 1<<20+1, domain.PathTypeAny); got != (domain.Aspects{}) {
		t.Errorf("size inside the range = %+v, want a match", got)
	}
	for _, size := range []int64{1 << 20, 1 << 30, 0} {
		if got := set.Match("/any/path", size, domain.PathTypeAny); got != (domain.Aspects{}) {
			t.Errorf("size %d = %+v, want no match (outside the range)", size, got)
		}
	}
}

func TestMatchPathTypeTargetsFilesDirsOrBoth(t *testing.T) {
	// path_type selects the rule's target: file requests, synthetic
	// listing entries (dir — ticket 08), or both (any, the default).
	spec := func(typ domain.PathType) domain.Rule {
		return domain.Rule{
			Match:   domain.MatchSpec{PathPrefix: "/debian/", PathType: typ},
			Aspects: domain.Aspects{Cache: domain.CacheAlways},
		}
	}
	tests := []struct {
		name    string
		typ     domain.PathType
		query   domain.PathType
		wantHit bool
	}{
		{"file rule matches files", domain.PathTypeFile, domain.PathTypeFile, true},
		{"file rule misses dirs", domain.PathTypeFile, domain.PathTypeDir, false},
		{"dir rule matches dirs", domain.PathTypeDir, domain.PathTypeDir, true},
		{"dir rule misses files", domain.PathTypeDir, domain.PathTypeFile, false},
		{"any rule matches files", domain.PathTypeAny, domain.PathTypeFile, true},
		{"any rule matches dirs", domain.PathTypeAny, domain.PathTypeDir, true},
		{"unset type matches files", "", domain.PathTypeFile, true},
		{"unset type matches dirs", "", domain.PathTypeDir, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := CompileOrFail(t, []domain.Rule{spec(tt.typ)})
			got := set.Match("/debian/pool/a.deb", 0, tt.query)
			if tt.wantHit && got.Cache != domain.CacheAlways {
				t.Errorf("Match = %+v, want the rule's aspects", got)
			}
			if !tt.wantHit && got != (domain.Aspects{}) {
				t.Errorf("Match = %+v, want no match", got)
			}
		})
	}
}

func TestConditionsAndTogether(t *testing.T) {
	// Every condition of one rule must hold (ADR-0003): a prefix AND a
	// suffix AND a size bound AND a path type.
	set := CompileOrFail(t, []domain.Rule{{
		Match: domain.MatchSpec{
			PathPrefix: "/debian/pool/",
			PathSuffix: ".deb",
			SizeAbove:  ptr(1 << 20),
			PathType:   domain.PathTypeFile,
		},
		Aspects: domain.Aspects{Cache: domain.CacheNever},
	}})
	tests := []struct {
		path string
		size int64
		typ  domain.PathType
		want bool
	}{
		{"/debian/pool/main/a/big.deb", 1<<20 + 1, domain.PathTypeFile, true},
		{"/debian/pool/main/a/big.deb", 1<<20 + 1, domain.PathTypeDir, false},   // wrong type
		{"/debian/pool/main/a/big.deb", 1 << 20, domain.PathTypeFile, false},    // size not above
		{"/debian/pool/main/a/big.ddeb", 1<<20 + 1, domain.PathTypeFile, false}, // wrong suffix
		{"/debian/dists/big.deb", 1<<20 + 1, domain.PathTypeFile, false},        // wrong prefix
	}
	for _, tt := range tests {
		got := set.Match(tt.path, tt.size, tt.typ)
		if tt.want && got.Cache != domain.CacheNever {
			t.Errorf("Match(%q, %d, %s) = %+v, want the rule", tt.path, tt.size, tt.typ, got)
		}
		if !tt.want && got != (domain.Aspects{}) {
			t.Errorf("Match(%q, %d, %s) = %+v, want no match", tt.path, tt.size, tt.typ, got)
		}
	}
}

func TestFirstMatchWinsExceptionBeforeBroaderRule(t *testing.T) {
	// The ticket's ordering contract (ADR-0003): rules evaluate linearly
	// in config order and the first match wins, so an exception is a
	// more specific rule placed BEFORE the broader one — "cache
	// /debian/ except .iso".
	set := CompileOrFail(t, []domain.Rule{
		{
			Match:   domain.MatchSpec{PathSuffix: ".iso"},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		},
		{
			Match:   domain.MatchSpec{PathPrefix: "/debian/"},
			Aspects: domain.Aspects{Cache: domain.CacheAlways},
		},
		{
			Match:   domain.MatchSpec{PathPrefix: "/debian/pool/"},
			Aspects: domain.Aspects{Cache: domain.CacheNever, Fill: domain.FillSync},
		},
	})
	tests := []struct {
		path     string
		want     domain.CacheAspect
		wantFill domain.FillMode
	}{
		{"/debian/isos/rocky.iso", domain.CacheNever, ""}, // exception rule wins over the prefix rule
		{"/debian/pool/a.deb", domain.CacheAlways, ""},    // prefix rule wins; the later pool rule never runs
		{"/ubuntu/x.iso", domain.CacheNever, ""},          // the exception applies outside /debian/ too
		{"/ubuntu/x.deb", "", ""},                         // no match: global defaults
	}
	for _, tt := range tests {
		got := set.Match(tt.path, 0, domain.PathTypeFile)
		if got.Cache != tt.want {
			t.Errorf("Match(%q).Cache = %q, want %q", tt.path, got.Cache, tt.want)
		}
		if got.Fill != tt.wantFill {
			t.Errorf("Match(%q).Fill = %q, want %q", tt.path, got.Fill, tt.wantFill)
		}
	}
}

func TestUnsetAspectsInheritGlobalDefaults(t *testing.T) {
	// A rule's aspects override only what they set; every unset aspect
	// reports the zero value and the caller applies the global policy.
	// A rule with NO aspects set still matches — a pure matcher rule
	// (e.g. a path_type-only rule) is legal.
	set := CompileOrFail(t, []domain.Rule{{
		Match:   domain.MatchSpec{PathSuffix: ".deb"},
		Aspects: domain.Aspects{Fill: domain.FillSync},
	}})
	got := set.Match("/pool/a.deb", 0, domain.PathTypeFile)
	if got.Fill != domain.FillSync {
		t.Errorf("Fill = %q, want sync (the set aspect)", got.Fill)
	}
	if got.Cache != "" {
		t.Errorf("Cache = %q, want unset (the global admission policy)", got.Cache)
	}
	if got.Revalidate.Set {
		t.Errorf("Revalidate = %+v, want unset (the global revalidate_ttl)", got.Revalidate)
	}

	// No rule matched: every aspect unset.
	got = set.Match("/pool/a.rpm", 0, domain.PathTypeFile)
	if got != (domain.Aspects{}) {
		t.Errorf("no-match aspects = %+v, want all unset", got)
	}
}

func TestRevalidateAspectCarriesWindowOrNever(t *testing.T) {
	set := CompileOrFail(t, []domain.Rule{
		{
			Match:   domain.MatchSpec{PathExact: "/immutable.tar.gz"},
			Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Never: true}},
		},
		{
			Match:   domain.MatchSpec{PathPrefix: "/debian/dists/"},
			Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Window: 5e9}}, // 5s
		},
	})
	if got := set.Match("/immutable.tar.gz", 0, domain.PathTypeFile); !got.Revalidate.Set || !got.Revalidate.Never {
		t.Errorf("revalidate:never = %+v, want Set+Never", got.Revalidate)
	}
	got := set.Match("/debian/dists/Release", 0, domain.PathTypeFile)
	if !got.Revalidate.Set || got.Revalidate.Never || got.Revalidate.Window != 5e9 {
		t.Errorf("revalidate:5s = %+v, want Set with a 5s window", got.Revalidate)
	}
	if got := set.Match("/debian/pool/a.deb", 0, domain.PathTypeFile); got.Revalidate.Set {
		t.Errorf("unmatched revalidate = %+v, want unset (the global ttl)", got.Revalidate)
	}
}

func TestNeverDecidesBeforeTheSizeIsKnown(t *testing.T) {
	// Never is the serving flow's pre-lookup fast path: it reports a
	// forced `cache: never` only when the decision needs no size — the
	// first rule matching on path and type alone must carry no size
	// bounds and say never.
	set := CompileOrFail(t, []domain.Rule{
		{ // size-free never: decidable without a stat
			Match:   domain.MatchSpec{PathPrefix: "/mirror/"},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		},
		{ // never, but size-conditioned: needs the stat first
			Match:   domain.MatchSpec{PathPrefix: "/pool/", SizeAbove: ptr(1 << 30)},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		},
		{
			Match:   domain.MatchSpec{PathPrefix: "/pool/"},
			Aspects: domain.Aspects{Cache: domain.CacheAlways},
		},
	})
	tests := []struct {
		path      string
		wantNever bool
		why       string
	}{
		{"/mirror/x.deb", true, "a size-free never rule matches"},
		{"/pool/huge.deb", false, "the never rule is size-conditioned: undecided without a stat"},
		{"/pool/small.deb", false, "the first path-matching rule is size-conditioned, even though a later rule says always"},
		{"/other/x.deb", false, "no rule matches"},
	}
	for _, tt := range tests {
		if got := set.Never(tt.path, domain.PathTypeFile); got != tt.wantNever {
			t.Errorf("Never(%q) = %v, want %v (%s)", tt.path, got, tt.wantNever, tt.why)
		}
	}

	// The size-conditioned rule decides once the size is known: huge
	// files take the never rule; small ones fall through to the later
	// always rule (first-match-wins with the size in hand).
	if got := set.Match("/pool/huge.deb", 1<<30+1, domain.PathTypeFile); got.Cache != domain.CacheNever {
		t.Errorf("Match(/pool/huge.deb, >1GiB).Cache = %q, want never", got.Cache)
	}
	if got := set.Match("/pool/huge.deb", 1<<20, domain.PathTypeFile); got.Cache != domain.CacheAlways {
		t.Errorf("Match(/pool/huge.deb, 1MiB).Cache = %q, want always (the size bound failed, the later rule won)", got.Cache)
	}
}

func TestEmptySetMatchesNothing(t *testing.T) {
	// No rules configured: every path takes the global policy, and
	// Never never fires — the composition root passes this set (or
	// domain.NoRules) when the rules list is empty.
	set := CompileOrFail(t, nil)
	if got := set.Match("/anything", 123, domain.PathTypeFile); got != (domain.Aspects{}) {
		t.Errorf("Match on an empty set = %+v, want unset aspects", got)
	}
	if set.Never("/anything", domain.PathTypeFile) {
		t.Error("Never on an empty set = true, want false")
	}
}

func TestCompileFailFastOnInvalidRules(t *testing.T) {
	// User story 17: invalid rules abort startup with a clear error
	// naming the offending rule and key — never silently deploying as
	// "no rules matched".
	tests := []struct {
		name string
		spec domain.Rule
		want string
	}{
		{
			"invalid regex",
			domain.Rule{Match: domain.MatchSpec{PathRegex: `^/pool/([a-`}},
			`rules[0].match.path_regex`,
		},
		{
			"invalid glob",
			domain.Rule{Match: domain.MatchSpec{PathGlob: `/debian/pool/[a-`}},
			`rules[0].match.path_glob`,
		},
		{
			"unknown cache aspect value",
			domain.Rule{Match: domain.MatchSpec{PathSuffix: ".iso"}, Aspects: domain.Aspects{Cache: "sometimes"}},
			`rules[0].cache: invalid value "sometimes"`,
		},
		{
			"unknown fill aspect value",
			domain.Rule{Match: domain.MatchSpec{PathSuffix: ".iso"}, Aspects: domain.Aspects{Fill: "fast"}},
			`rules[0].fill: invalid value "fast"`,
		},
		{
			"unknown path type",
			domain.Rule{Match: domain.MatchSpec{PathType: "symlink"}},
			`rules[0].match.path_type: invalid value "symlink"`,
		},
		{
			"no conditions at all",
			domain.Rule{},
			`rules[0].match: no conditions`,
		},
		{
			"negative size bound",
			domain.Rule{Match: domain.MatchSpec{SizeAbove: ptr(-1)}},
			`rules[0].match.size_above`,
		},
		{
			"negative revalidate window",
			domain.Rule{Match: domain.MatchSpec{PathSuffix: ".iso"}, Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Window: -1}}},
			`rules[0].revalidate`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Compile([]domain.Rule{tt.spec})
			if err == nil {
				t.Fatalf("Compile succeeded, want error naming %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want containing %q", err, tt.want)
			}
		})
	}

	// The error names the offending rule's index, not just the first.
	_, err := Compile([]domain.Rule{
		{Match: domain.MatchSpec{PathSuffix: ".ok"}},
		{Match: domain.MatchSpec{PathRegex: `(`}},
	})
	if err == nil || !strings.Contains(err.Error(), "rules[1]") {
		t.Errorf("error = %v, want naming rules[1]", err)
	}
}
