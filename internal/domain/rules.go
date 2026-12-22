// rules.go holds the pure types of the per-path policy (ADR-0003,
// GLOSSARY: Rule, Aspect): one Rule is a match spec plus aspect
// overrides, and the RuleSet interface resolves a request path to its
// effective aspects. The infra/rules package compiles configured rules
// into the ordered matcher array that implements RuleSet.

package domain

import "time"

// PathType selects which request kinds one rule's matchers apply to:
// regular file requests, synthetic listing entries (ticket 08 —
// listings are matched as dir), or both.
type PathType string

const (
	// PathTypeFile targets regular file requests.
	PathTypeFile PathType = "file"
	// PathTypeDir targets synthetic listing entries.
	PathTypeDir PathType = "dir"
	// PathTypeAny targets both; the default when path_type is unset.
	PathTypeAny PathType = "any"
)

// CacheAspect is the `cache:` aspect override (GLOSSARY: Aspect). The
// zero value means unset: the global admission policy applies.
type CacheAspect string

const (
	// CacheAlways forces admission: it waives the retention admission
	// test and overrides cache.max_entry_size — but never the hard
	// cache.max_size (PLAN, two limits): a file that cannot fit under
	// the cap streams BYPASS and bumps the warn counter.
	CacheAlways CacheAspect = "always"
	// CacheNever streams always: no cache lookup, no store, no fill
	// task — pure BYPASS.
	CacheNever CacheAspect = "never"
)

// RevalidateOverride carries the `revalidate:` aspect: an explicit
// freshness window, or never — assume fresh and skip all freshness
// work. Set distinguishes an explicit override from inheriting the
// global cache.revalidate_ttl.
type RevalidateOverride struct {
	Set    bool
	Never  bool
	Window time.Duration // meaningful when Set && !Never
}

// Aspects is one path's effective rule overrides (GLOSSARY: Aspect):
// the first matching rule's values, with every unset field inheriting
// the global policy, which the caller owns and applies.
type Aspects struct {
	// Cache: "" unset (the global admission policy), CacheAlways, or
	// CacheNever.
	Cache CacheAspect

	// Revalidate: unset (the global cache.revalidate_ttl), an explicit
	// window, or never.
	Revalidate RevalidateOverride

	// Fill is the `fill:` aspect override, reusing the FillMode values
	// (GLOSSARY: Fill): forced sync waits for the read regardless of
	// size, forced async streams immediately while one background
	// loader fills. "" means unset: the size-based default applies
	// (≤ cache.sync_fill_max → sync, larger → async).
	Fill FillMode
}

// MatchSpec is one rule's conditions: every set field must hold for
// the rule to match (ADR-0003 — conditions AND together). The path
// matchers evaluate against the request URL path (leading slash
// included). Size bounds compare the size the request already knows —
// the entry size on hits, the stat size on misses; no extra IO.
type MatchSpec struct {
	PathExact  string   // path_exact: exact request path
	PathPrefix string   // path_prefix: raw prefix (write "/debian/" with the slash)
	PathSuffix string   // path_suffix: e.g. ".iso"
	PathRegex  string   // path_regex: user-anchored, compiled at startup
	PathGlob   string   // path_glob: stdlib path.Match semantics (* does not cross /)
	SizeAbove  *int64   // size_above: the size must strictly exceed
	SizeBelow  *int64   // size_below: the size must be strictly under
	PathType   PathType // path_type: file | dir | any ("" and any target both)
}

// Rule is one ordered config line (GLOSSARY: Rule): a match spec plus
// aspect overrides. The first matching rule wins (ADR-0003); no match
// means the global defaults.
type Rule struct {
	Match   MatchSpec
	Aspects Aspects
}

// RuleSet resolves the per-path policy (ADR-0003): rules compile once
// at startup into an ordered matcher array, and evaluation is a linear
// scan in config order — first match wins, nginx-location style;
// exceptions are expressed by ordering a more specific rule first.
type RuleSet interface {
	// Match resolves the effective aspects for one request path: the
	// first rule whose conditions all hold wins; no match reports
	// unset aspects — the caller applies the global policy. size is
	// what the size bounds evaluate against: the entry size on hits,
	// the stat size on misses. typ targets file requests or synthetic
	// listings.
	Match(path string, size int64, typ PathType) Aspects

	// Never reports whether the rules force `cache: never` for path,
	// decidable before the size is known: the first rule matching on
	// path and type alone — carrying no size bounds — must say never.
	// A size-conditioned rule cannot decide without the size and
	// reports false; the serving flow then decides after its stat.
	Never(path string, typ PathType) bool
}

// NoRules is the RuleSet of an empty rules list: every Match reports
// unset aspects — the global policy everywhere — and Never is always
// false.
var NoRules RuleSet = noRules{}

type noRules struct{}

func (noRules) Match(string, int64, PathType) Aspects { return Aspects{} }
func (noRules) Never(string, PathType) bool           { return false }

// RuleDecisionKind labels one rule-forced serving or fill decision
// (ticket 07), accumulated for the metrics slice (09).
type RuleDecisionKind string

const (
	// RuleNeverBypass: a `cache: never` rule streamed the response —
	// no lookup, no store, no fill.
	RuleNeverBypass RuleDecisionKind = "never_bypass"
	// RuleForcedAdmission: a `cache: always` rule forced a fill past
	// the retention admission test and the entry-size cutoff, and the
	// entry was stored.
	RuleForcedAdmission RuleDecisionKind = "forced_admission"
	// RuleForcedFill: a `fill:` aspect forced the fill mode against
	// the size-based default.
	RuleForcedFill RuleDecisionKind = "forced_fill"
	// RuleAlwaysCapRefusal: a `cache: always` rule could not hold the
	// file under the hard cap — it streamed (BYPASS) instead. The warn
	// counter of the never-overridable cap (PLAN, two limits).
	RuleAlwaysCapRefusal RuleDecisionKind = "always_cap_refusal"
)
