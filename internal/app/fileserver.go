// Package app holds the serving use cases and the runtime lifecycle of
// cached. fileserver.go depends only on the domain; the composition of
// concrete infra happens in cmd/cached.
package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/ratelimit"
)

// ErrNotFound reports a URL path that does not resolve to servable
// content: a missing origin file, a directory the current autoindex
// mode does not answer (off 404s them; html/json redirect the
// slash-less form and list the slash form, index.go), or a name
// rejected by origin confinement.
var ErrNotFound = errors.New("not found")

// errFillNotStored reports that a fill ran but produced no entry: the
// reservation was refused under the hard cap, admission rejected the
// candidate, or the file grew mid-read (ADR-0002). The caller streams
// the origin instead — silently, by design.
var errFillNotStored = errors.New("fill not stored")

// ServeFile is one resolved response, ready for http.ServeContent: the
// decision that produced it, the content to serve, and the metadata
// for headers and conditional requests.
type ServeFile struct {
	// Name drives Content-Type detection.
	Name string
	// ModTime drives Last-Modified and conditional requests.
	ModTime time.Time
	// Size is the origin size this response's state was observed at.
	Size int64
	// ETag is the strong validator for this response's state; the
	// handler must set it before ServeContent so If-None-Match and
	// If-Range evaluate against it.
	ETag string
	// Decision is how the response was produced — the Cached-Status
	// header value.
	Decision domain.Decision
	// RedirectTo, when non-empty, answers with a 301 to this location
	// instead of content: the slash-less form of a directory request
	// (ticket 08). The handler appends the request's query.
	RedirectTo string
	// Content serves the bytes: a read-only bytes.Reader over cached
	// entry bytes (HIT/MISS) or the open origin file (BYPASS).
	Content io.ReadSeeker

	// entry is the cache entry behind a HIT/MISS response; close
	// releases the origin handle behind a BYPASS.
	entry *domain.Entry
	close func() error
}

// Close releases the origin handle on streamed (BYPASS) responses; it is
// a no-op for responses served from RAM.
func (f *ServeFile) Close() error {
	if f.close != nil {
		return f.close()
	}
	return nil
}

// FileServer is the serving-path use case: resolve a request path to
// servable content — from the cache on a hit, from the origin on a
// bypass — and account what each response delivered.
type FileServer struct {
	src          domain.FileSource
	cache        domain.Cache
	rules        domain.RuleSet
	maxEntrySize int64
	syncFillMax  int64

	// revalidateTTL is the global revalidation window (ticket 05):
	// zero revalidates every hit; a positive window batches the
	// per-hit origin stats. A matched rule's `revalidate` aspect
	// (ticket 07) overrides it per path.
	revalidateTTL time.Duration

	// indexMode is the autoindex mode (ticket 08): how directory
	// requests are answered. Off keeps the pre-autoindex behavior —
	// directories 404. The listing machinery lives in index.go.
	indexMode domain.IndexMode

	// Fill-mode machinery (coalesce.go): per-key singleflight for sync
	// fills, spawn dedup and lifecycle bookkeeping for background
	// loaders.
	fills coalescer

	// readLimiter is the optional process-wide origin disk read rate
	// limit shared by all byte-read paths; nil means unlimited.
	readLimiter *ratelimit.Limiter
}

// FileServerOption configures optional serving-stack behavior.
type FileServerOption func(*FileServer)

// WithDiskReadLimiter sets the shared origin read limiter. A nil limiter
// disables rate limiting (the default).
func WithDiskReadLimiter(l *ratelimit.Limiter) FileServerOption {
	return func(s *FileServer) { s.readLimiter = l }
}

// NewFileServer builds the use case over one origin, one cache, and
// the compiled path rules (ticket 07, ADR-0003). Listings are off in
// this constructor — the pre-autoindex behavior; NewFileServerWithAutoIndex
// (index.go, ticket 08) enables them. maxEntrySize is the
// admission cutoff: origin files larger than it are streamed (BYPASS)
// and never stored — unless a rule forces `cache: always`, which
// overrides the cutoff (never the hard cap). syncFillMax is the
// sync-fill cutoff: misses at or below it fill synchronously while the
// request waits; larger misses stream immediately as one background
// loader fills (GLOSSARY: Fill, Loader) — a rule's `fill:` aspect
// forces the mode regardless of size. revalidateTTL is the global
// revalidation window: zero revalidates every hit with a cheap origin
// stat; a positive window batches the stats (ticket 05); a rule's
// `revalidate:` aspect overrides it per path. A nil RuleSet means no
// rules: the global policy everywhere.
func NewFileServer(src domain.FileSource, cache domain.Cache, maxEntrySize, syncFillMax int64, revalidateTTL time.Duration, rules domain.RuleSet, opts ...FileServerOption) *FileServer {
	if syncFillMax < 0 {
		syncFillMax = 0 // every miss async; config validation keeps this unreachable
	}
	if rules == nil {
		rules = domain.NoRules
	}
	s := &FileServer{
		src:           src,
		cache:         cache,
		rules:         rules,
		maxEntrySize:  maxEntrySize,
		syncFillMax:   syncFillMax,
		revalidateTTL: revalidateTTL,
		indexMode:     domain.IndexOff,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// ServePath resolves the request URL path (which always begins with
// "/"). A `cache: never` rule that is decidable before any origin work
// (ADR-0003: its match carries no size bounds) streams immediately —
// no lookup, no stat, no store, no fill task (BYPASS). Otherwise the
// lookup happens first, and a hit is guarded by revalidation (GLOSSARY:
// Revalidate) under the matched rule's `revalidate:` window: a cheap
// stat of the origin compares size and mtime — a match serves from RAM
// without an origin read (HIT); a mismatch means the repo mutated the
// file in place, so the immutable entry is evicted, the path
// refilled through the normal fill pipeline, and the request answered
// with the fresh bytes — STALE when the refill served from RAM, BYPASS
// when it streamed (an async fill in flight; GLOSSARY: BYPASS). A miss
// stats the origin file without opening a handle — the matched rule
// then decides: `cache: never` streams; over the admission cutoff it
// streams (BYPASS, never stored) unless `cache: always` forced it;
// at or below the sync-fill cutoff the cache fills it under the
// reserve-before-read protocol and the response serves from RAM (MISS);
// above it it streams immediately (BYPASS) while one background loader
// fills the entry. A fill that was not stored (hard cap, grown
// mid-read) or failed falls back to streaming, so the client always
// gets origin bytes. The returned error matches ErrNotFound when the
// path is not servable.
func (s *FileServer) ServePath(ctx context.Context, urlPath string) (ServeFile, error) {
	name := strings.TrimPrefix(urlPath, "/")

	// A trailing slash names a directory: the listing form (ticket 08).
	// Off keeps the pre-autoindex 404; html/json resolve the generated
	// listing through the same machinery as files (index.go). The
	// slash-less form first gets its 301 below, in the file flow's stat.
	if strings.HasSuffix(urlPath, "/") {
		if s.indexMode == domain.IndexOff {
			return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
		}
		return s.dirListingRequest(strings.TrimSuffix(name, "/"), urlPath)
	}

	// A size-free `cache: never` rule wins before any cache or origin
	// work: the decision needs no size, so the path streams without a
	// lookup, without a stat, and without a fill task.
	if s.rules.Never(urlPath, domain.PathTypeFile) {
		s.cache.RecordRuleDecision(domain.RuleNeverBypass)
		return s.streamOrigin(ctx, name, urlPath)
	}

	// Record this request's access once for the fixed-window gate before
	// any lookup/fill work: hits count too (their count matters if the
	// entry is later evicted and must be re-admitted), while misses use
	// the returned verdict below before entering a fill.
	gateAllowed := s.cache.RecordAccess(name)

	if entry, ok := s.cache.Lookup(name); ok {
		return s.serveEntry(ctx, name, urlPath, entry)
	}
	return s.fill(ctx, name, urlPath, domain.DecisionMiss, gateAllowed)
}

// serveEntry answers one request that found name cached, under the
// aspects its rule resolves (the entry size is in hand, so size-bound
// rules decide without extra IO).
func (s *FileServer) serveEntry(ctx context.Context, name, urlPath string, entry *domain.Entry) (ServeFile, error) {
	aspects := s.rules.Match(urlPath, entry.Size, domain.PathTypeFile)
	if aspects.Cache == domain.CacheNever {
		// Unreachable while config is restart-only — a never path
		// never stores, and a restart clears the cache — but it keeps
		// `cache: never` total: the stale entry is evicted and the
		// path streams like every never decision.
		s.cache.Evict(name)
		s.cache.RecordRuleDecision(domain.RuleNeverBypass)
		return s.streamOrigin(ctx, name, urlPath)
	}
	fresh, err := s.revalidate(name, entry, aspects)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// The origin lost the file: the entry no longer describes
			// anything servable. Invalidate it and report the path like
			// a miss would — the origin is the truth.
			s.cache.Evict(name)
			return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
		}
		return ServeFile{}, fmt.Errorf("revalidate %s: %w", urlPath, err)
	}
	if fresh {
		return fromEntry(entry, domain.DecisionHit), nil
	}
	// The origin changed under the entry: entries are immutable
	// after admission, so evict the old one and refill a NEW
	// entry, answering with fresh bytes as STALE (a RAM refill) or
	// BYPASS (a streamed async refill). A stale refill is not a new
	// miss admission: the access was already recorded once at request
	// entry and the path was already admitted, so the gate is waived.
	s.cache.Evict(name)
	return s.fill(ctx, name, urlPath, domain.DecisionStale, true)
}

// windowFresh reports whether the entry's last validation is still
// inside the freshness window the aspects resolve — the matched
// rule's `revalidate:` aspect when set, the global cache.revalidate_ttl
// otherwise. Within the window the entry's validation timestamp is
// trusted and the caller skips its origin stat: bounded staleness in
// exchange for fewer stats on very hot paths. (`revalidate: never` is
// not a window; the callers decide it first, because it skips even
// the stat-kind-specific work.) One helper, two callers: the file
// path's revalidate below and the listing path's revalidateListing
// (index.go) share it verbatim.
func (s *FileServer) windowFresh(aspects domain.Aspects, entry *domain.Entry) bool {
	ttl := s.revalidateTTL
	if aspects.Revalidate.Set {
		ttl = aspects.Revalidate.Window
	}
	return ttl > 0 && time.Since(entry.ValidatedAt()) < ttl
}

// revalidate guards one hit against in-place origin changes: a cheap
// stat of the origin (page-cached, ~µs) compares size and mtime against
// the entry. A match re-arms the entry's validation timestamp and
// reports fresh; a mismatch reports stale, and the caller evicts and
// refills. Revalidation never opens the origin file. `revalidate:
// never` skips all freshness work and assumes fresh; otherwise, when
// windowFresh says the entry is inside its freshness window, the last
// validation is trusted and the stat is skipped.
func (s *FileServer) revalidate(name string, entry *domain.Entry, aspects domain.Aspects) (bool, error) {
	if aspects.Revalidate.Never {
		return true, nil // `revalidate: never`: assume fresh, no stat at all
	}
	if s.windowFresh(aspects, entry) {
		return true, nil // within the window: the last validation is trusted
	}
	st, err := s.src.Stat(name)
	if err != nil {
		return false, err
	}
	if st.Size != entry.Size || !st.ModTime.Equal(entry.ModTime) {
		return false, nil // the origin changed: evict and refill
	}
	entry.MarkValidated(time.Now())
	return true, nil
}

// fillPlan is one miss's resolved course after the stat and the rule
// match: which fill mode runs, whether a `fill:` aspect forced it
// against the size-based default, and whether a `cache: always` rule
// forces admission past the retention test and the entry-size cutoff.
type fillPlan struct {
	mode        domain.FillMode
	modeForced  bool
	admitForced bool
}

// planFill resolves the fill mode from the matched aspects: a `fill:`
// aspect forces it regardless of size; otherwise the size decides
// (≤ sync_fill_max → sync, larger → async). modeForced counts only
// real overrides — the aspect set a mode the size default would not
// have chosen.
func (s *FileServer) planFill(aspects domain.Aspects, size int64) fillPlan {
	deflt := domain.FillAsync
	if size <= s.syncFillMax {
		deflt = domain.FillSync
	}
	plan := fillPlan{admitForced: aspects.Cache == domain.CacheAlways}
	switch aspects.Fill {
	case domain.FillSync, domain.FillAsync:
		plan.mode = aspects.Fill
		plan.modeForced = plan.mode != deflt
	default:
		plan.mode = deflt
	}
	return plan
}

// fill resolves name from the origin, stat-first — no handle is held
// while deciding. The matched rule (with the stat size in hand for its
// size bounds) picks the course: `cache: never` streams; the admission
// cutoff streams unless `cache: always` forced it (the hard cap still
// binds inside the fill and is never overridable); the fill mode
// follows the `fill:` aspect or the sync-fill cutoff — at or below it
// the cache fills synchronously under the reserve-before-read protocol
// and the response serves from RAM with the caller's decision (MISS for
// an uncached path, STALE after a revalidation mismatch); above it the
// request streams immediately (BYPASS, an async fill in flight) while
// one background loader fills the entry (GLOSSARY: Fill, Loader). A
// sync fill that was not stored or failed falls back to streaming, so
// the client always gets origin bytes.
func (s *FileServer) fill(ctx context.Context, name, urlPath string, decision domain.Decision, gateAllowed bool) (ServeFile, error) {
	st, err := s.src.Stat(name)
	if err != nil {
		return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
	}
	if st.IsDir {
		// The slash-less form of a directory: off keeps the
		// pre-autoindex 404; html/json send nginx's redirect to the
		// slash form, where the listing lives (ticket 08).
		if s.indexMode == domain.IndexOff {
			return ServeFile{}, fmt.Errorf("%w: %s is a directory", ErrNotFound, urlPath)
		}
		return ServeFile{RedirectTo: urlPath + "/"}, nil
	}

	aspects := s.rules.Match(urlPath, st.Size, domain.PathTypeFile)

	// `cache: never` with the size in hand (a size-bound rule): stream,
	// never store — the same pure BYPASS as the pre-stat fast path.
	if aspects.Cache == domain.CacheNever {
		s.cache.RecordRuleDecision(domain.RuleNeverBypass)
		return s.streamOrigin(ctx, name, urlPath)
	}

	// The admission cutoff; a `cache: always` rule overrides it. The
	// hard cap is NOT overridden here or anywhere: it binds inside the
	// fill (reserve-before-read, ADR-0002).
	if aspects.Cache != domain.CacheAlways && st.Size > s.maxEntrySize {
		return s.streamOrigin(ctx, name, urlPath)
	}

	// The fixed-window minimum-access gate: a below-threshold miss
	// streams as a normal BYPASS and never enters the fill singleflight,
	// spawns an async loader, reserves bytes, or counts a fill.
	// `cache: always` and stale refills are explicit overrides; size and
	// `cache: never` decisions above already kept their existing paths.
	if decision == domain.DecisionMiss && aspects.Cache != domain.CacheAlways && !gateAllowed {
		s.cache.RecordAdmissionGated()
		return s.streamOrigin(ctx, name, urlPath)
	}

	plan := s.planFill(aspects, st.Size)
	switch plan.mode {
	case domain.FillSync:
		return s.fillSync(ctx, name, urlPath, decision, plan)
	default:
		return s.fillAsync(ctx, name, urlPath, plan)
	}
}

// openOrigin opens an origin file and wraps it with the shared disk read
// limiter using ctx for wait cancellation. With no limiter configured the
// file is returned unwrapped (zero overhead, current fast path).
func (s *FileServer) openOrigin(ctx context.Context, name string) (domain.File, error) {
	f, err := s.src.Open(name)
	if err != nil {
		return nil, err
	}
	return ratelimit.Wrap(f, s.readLimiter, ctx), nil
}

// prefillCandidate is FileServer's current-policy decision for one
// entry-list key. Exactly one outcome is set: file when prefill may
// read it, reason when skipped, or err when the origin stat/open
// failed (reason then labels the failure for debug logging).
type prefillCandidate struct {
	file   domain.File
	reason string
	err    error
}

// openPrefillCandidate resolves one entry-list key under the current
// rules and entry-size cutoff, opening the origin file when allowed.
// The rule/size decision mirrors the serving path (size-free
// `cache: never` skips before any stat; size-bound `cache: never` and
// the admission cutoff bind once the stat size is known; `cache: always`
// still overrides the cutoff but never the hard cap inside the cache).
// Synthetic listing keys are skipped: listings regenerate lazily.
func (s *FileServer) openPrefillCandidate(ctx context.Context, key string) prefillCandidate {
	if domain.IsListingKey(key) {
		return prefillCandidate{reason: "synthetic_listing_key"}
	}
	urlPath := "/" + key
	if s.rules.Never(urlPath, domain.PathTypeFile) {
		return prefillCandidate{reason: "cache_never_rule"}
	}
	st, err := s.src.Stat(key)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return prefillCandidate{reason: "origin_missing"}
		}
		return prefillCandidate{
			reason: "origin_stat_failed",
			err:    fmt.Errorf("stat origin for prefill %s: %w", key, err),
		}
	}
	if st.IsDir {
		return prefillCandidate{reason: "origin_not_a_file"}
	}
	aspects := s.rules.Match(urlPath, st.Size, domain.PathTypeFile)
	if aspects.Cache == domain.CacheNever {
		return prefillCandidate{reason: "cache_never_rule"}
	}
	if aspects.Cache != domain.CacheAlways && st.Size > s.maxEntrySize {
		return prefillCandidate{reason: "over_max_entry_size"}
	}
	f, err := s.openOrigin(ctx, key)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return prefillCandidate{reason: "origin_missing"}
		}
		return prefillCandidate{
			reason: "origin_open_failed",
			err:    fmt.Errorf("open origin for prefill %s: %w", key, err),
		}
	}
	return prefillCandidate{file: f}
}

// streamOrigin streams the origin file (BYPASS, the ticket-01 origin
// path): one fresh handle, stat'd from the handle itself so the served
// metadata always describes the streamed bytes, and closed when the
// response completes.
func (s *FileServer) streamOrigin(ctx context.Context, name, urlPath string) (ServeFile, error) {
	f, err := s.openOrigin(ctx, name)
	if err != nil {
		return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return ServeFile{}, fmt.Errorf("stat origin %s: %w", urlPath, err)
	}
	if st.IsDir {
		// A `cache: never` rule reached the origin without the file
		// flow's mode-deciding stat, so the handle opened a directory.
		// Answer it like the flow above would: the redirect in listing
		// modes, the pre-autoindex 404 when off.
		f.Close()
		if s.indexMode == domain.IndexOff {
			return ServeFile{}, fmt.Errorf("%w: %s is a directory", ErrNotFound, urlPath)
		}
		return ServeFile{RedirectTo: urlPath + "/"}, nil
	}
	return s.stream(path.Base(name), f, st), nil
}

// Served records one completed response of bodyBytes: the decision
// counters, the bytes-served counters, and — for a HIT — the entry's
// own access stats.
func (s *FileServer) Served(file *ServeFile, bodyBytes int64) {
	switch file.Decision {
	case domain.DecisionHit:
		s.cache.RecordHit(file.entry, bodyBytes)
	case domain.DecisionMiss:
		s.cache.RecordMiss(bodyBytes)
	case domain.DecisionStale:
		s.cache.RecordStale(bodyBytes)
	case domain.DecisionBypass:
		s.cache.RecordBypass(bodyBytes)
	}
}

// fromEntry builds a RAM response over a stored entry. The bytes.Reader
// is the read-only view of the entry value: no writable alias escapes
// the cache.
func fromEntry(entry *domain.Entry, decision domain.Decision) ServeFile {
	return ServeFile{
		Name:     path.Base(entry.Key),
		ModTime:  entry.ModTime,
		Size:     entry.Size,
		ETag:     entry.ETag,
		Decision: decision,
		Content:  bytes.NewReader(entry.Bytes),
		entry:    entry,
	}
}

// stream builds a BYPASS response over the open origin file, keeping
// the ticket-01 origin path: ServeContent streams the file directly.
func (s *FileServer) stream(name string, f domain.File, st domain.FileStat) ServeFile {
	return ServeFile{
		Name:     name,
		ModTime:  st.ModTime,
		Size:     st.Size,
		ETag:     domain.ETag(st.ModTime, st.Size),
		Decision: domain.DecisionBypass,
		Content:  f,
		close:    f.Close,
	}
}
