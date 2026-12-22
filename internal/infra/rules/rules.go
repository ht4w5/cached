// Package rules compiles the configured path rules (ADR-0003) into one
// ordered matcher array implementing domain.RuleSet. Evaluation is a
// linear scan in config order — the first matching rule wins, like
// nginx locations and nftables; exceptions are expressed by ordering a
// more specific rule first. No match means the global defaults.
// Compilation is fail-fast: an invalid pattern or value aborts startup
// with an error naming the offending rule and key (user story 17 —
// invalid rules must never silently deploy as "no rules matched").
package rules

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/ht4w5/cached/internal/domain"
)

// compiled is one rule with its expensive parts precomputed at
// startup: the compiled regular expression (path_regex is
// user-anchored, so no anchors are added here).
type compiled struct {
	spec domain.Rule
	re   *regexp.Regexp // nil unless PathRegex is set
}

// Set is a compiled, ordered rule list.
type Set struct {
	rules []compiled
}

// compile-time interface check.
var _ domain.RuleSet = (*Set)(nil)

// Compile validates the rules and precompiles their matchers. It fails
// fast on malformed conditions, invalid regex or glob patterns,
// unknown aspect values, and negative bounds — each error names the
// offending rule index and key.
func Compile(specs []domain.Rule) (*Set, error) {
	set := &Set{rules: make([]compiled, len(specs))}
	for i, spec := range specs {
		c, err := compileRule(i, spec)
		if err != nil {
			return nil, err
		}
		set.rules[i] = c
	}
	return set, nil
}

// compileRule validates one rule and precompiles its matchers. Errors
// name the rule by its config index and the offending key.
func compileRule(i int, spec domain.Rule) (compiled, error) {
	at := fmt.Sprintf("rules[%d].match", i)
	m := spec.Match

	if m.PathExact == "" && m.PathPrefix == "" && m.PathSuffix == "" &&
		m.PathRegex == "" && m.PathGlob == "" &&
		m.SizeAbove == nil && m.SizeBelow == nil && m.PathType == "" {
		return compiled{}, fmt.Errorf("%s: no conditions given (a rule must match something)", at)
	}
	var re *regexp.Regexp
	if m.PathRegex != "" {
		r, err := regexp.Compile(m.PathRegex)
		if err != nil {
			return compiled{}, fmt.Errorf("%s.path_regex: invalid pattern %q: %w", at, m.PathRegex, err)
		}
		re = r
	}
	if m.PathGlob != "" {
		// Validate the pattern once here; matching can then treat an
		// error as no-match without re-reporting it.
		if _, err := path.Match(m.PathGlob, ""); err != nil {
			return compiled{}, fmt.Errorf("%s.path_glob: invalid pattern %q", at, m.PathGlob)
		}
	}
	if m.SizeAbove != nil && *m.SizeAbove < 0 {
		return compiled{}, fmt.Errorf("%s.size_above: must not be negative (got %d)", at, *m.SizeAbove)
	}
	if m.SizeBelow != nil && *m.SizeBelow < 0 {
		return compiled{}, fmt.Errorf("%s.size_below: must not be negative (got %d)", at, *m.SizeBelow)
	}
	switch m.PathType {
	case "", domain.PathTypeAny, domain.PathTypeFile, domain.PathTypeDir:
	default:
		return compiled{}, fmt.Errorf("%s.path_type: invalid value %q (want file, dir, or any)", at, m.PathType)
	}

	switch spec.Aspects.Cache {
	case "", domain.CacheAlways, domain.CacheNever:
	default:
		return compiled{}, fmt.Errorf("rules[%d].cache: invalid value %q (want always or never)", i, spec.Aspects.Cache)
	}
	switch spec.Aspects.Fill {
	case "", domain.FillSync, domain.FillAsync:
	default:
		return compiled{}, fmt.Errorf("rules[%d].fill: invalid value %q (want sync or async)", i, spec.Aspects.Fill)
	}
	if rv := spec.Aspects.Revalidate; rv.Set && !rv.Never && rv.Window < 0 {
		return compiled{}, fmt.Errorf("rules[%d].revalidate: must not be negative (got %v)", i, rv.Window)
	}
	if rv := spec.Aspects.Revalidate; rv.Set && rv.Never && rv.Window != 0 {
		return compiled{}, fmt.Errorf("rules[%d].revalidate: never carries no window", i)
	}
	return compiled{spec: spec, re: re}, nil
}

// Match resolves the effective aspects for one request path: a linear
// scan in config order; the first rule whose conditions all hold wins
// (ADR-0003). No match reports unset aspects — the global policy.
func (s *Set) Match(urlPath string, size int64, typ domain.PathType) domain.Aspects {
	for _, r := range s.rules {
		if r.matches(urlPath, size, typ) {
			return r.spec.Aspects
		}
	}
	return domain.Aspects{}
}

// Never reports whether the rules force `cache: never` for urlPath
// before the size is known: the first rule matching on path and type
// alone — carrying no size bounds — must say never. A size-conditioned
// rule cannot decide without the size and reports false; the serving
// flow decides after its stat. The returned-true case lets the flow
// stream with no cache lookup, no origin stat, no store, and no fill.
func (s *Set) Never(urlPath string, typ domain.PathType) bool {
	for _, r := range s.rules {
		if !r.matchPath(urlPath, typ) {
			continue
		}
		if r.spec.Match.SizeAbove == nil && r.spec.Match.SizeBelow == nil {
			return r.spec.Aspects.Cache == domain.CacheNever
		}
		return false // size-conditioned: the stat-sized flow decides
	}
	return false
}

// matches evaluates all of one rule's conditions (AND).
func (r *compiled) matches(urlPath string, size int64, typ domain.PathType) bool {
	m := r.spec.Match
	if m.SizeAbove != nil && size <= *m.SizeAbove {
		return false
	}
	if m.SizeBelow != nil && size >= *m.SizeBelow {
		return false
	}
	return r.matchPath(urlPath, typ)
}

// matchPath evaluates the path and type conditions.
func (r *compiled) matchPath(urlPath string, typ domain.PathType) bool {
	m := r.spec.Match
	if m.PathType != "" && m.PathType != domain.PathTypeAny && m.PathType != typ {
		return false
	}
	if m.PathExact != "" && urlPath != m.PathExact {
		return false
	}
	if m.PathPrefix != "" && !strings.HasPrefix(urlPath, m.PathPrefix) {
		return false
	}
	if m.PathSuffix != "" && !strings.HasSuffix(urlPath, m.PathSuffix) {
		return false
	}
	if r.re != nil && !r.re.MatchString(urlPath) {
		return false
	}
	if m.PathGlob != "" {
		if ok, err := path.Match(m.PathGlob, urlPath); err != nil || !ok {
			return false // the pattern was validated at compile; err is unreachable
		}
	}
	return true
}
