// refresh.go implements the admin refresh action (GLOSSARY: Refresh):
// an operator-forced revalidation of one cached path. A cached path
// whose origin changed is evicted and re-filled through the normal
// pipeline — synchronously at or below the sync-fill cutoff (the fill
// completes before the response), as one background loader above it.
// An unchanged path is confirmed as-is, and an uncached path is a
// no-op. The action always returns immediately. Both entry kinds
// answer to it (GLOSSARY: an Entry is a cached origin file or
// listing): files by their path, directory listings by the
// trailing-slash form (refreshListing).

package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

// RefreshStatus is the outcome of one admin refresh — the
// /api/refresh response's status value.
type RefreshStatus string

const (
	// RefreshRefreshed: the path is cached and guaranteed to reflect
	// the origin — re-filled after a change, or confirmed by the forced
	// revalidation when the origin had not changed.
	RefreshRefreshed RefreshStatus = "refreshed"
	// RefreshRefreshing: a changed path is re-filling in the
	// background (async territory); the caller did not wait.
	RefreshRefreshing RefreshStatus = "refreshing"
	// RefreshNotCached: the path is not cached — or no longer is:
	// never by policy, refused by the hard cap, or evicted because
	// the origin lost the file. Never a fill on its own.
	RefreshNotCached RefreshStatus = "not_cached"
)

// Refresh force-revalidates one cached path and returns immediately.
// The semantics, in order:
//
//   - a trailing slash names a directory: the listing form — the same
//     semantics run against the listing entry (refreshListing below:
//     confirm an unchanged directory, evict and regenerate a changed
//     one through the normal listing pipeline);
//   - a `cache: never` path (decidable without a size) or an uncached
//     path is a no-op — not_cached; refresh only ever concerns cached
//     paths;
//   - the origin's stat decides: an unchanged entry is confirmed (its
//     revalidation window re-arms) — refreshed with no re-read, since
//     the entry already holds exactly what the origin holds;
//   - a changed entry is evicted and re-filled through the normal
//     fill pipeline under the matched rule's aspects: at or below
//     sync_fill_max the fill completes synchronously — refreshed;
//     above it one background loader fills — refreshing. Evicting
//     before the fill also frees the old bytes, so a file that grew
//     is not refused because its own old entry held the room;
//   - an origin the stat cannot find evicts the entry and
//     reports not_cached; other origin errors fail the action.
func (s *FileServer) Refresh(urlPath string) (RefreshStatus, error) {
	// A trailing slash names a directory: the listing form — files
	// never end in "/", and the 301 machinery guarantees the slash
	// form for directories — so the action addresses the listing entry
	// under its synthetic key.
	if strings.HasSuffix(urlPath, "/") {
		return s.refreshListing(strings.TrimSuffix(strings.TrimPrefix(urlPath, "/"), "/"), urlPath)
	}
	name := strings.TrimPrefix(urlPath, "/")

	// The same pre-stat fast path as serving: a size-free never rule
	// means no cache work exists for this path.
	if s.rules.Never(urlPath, domain.PathTypeFile) {
		return RefreshNotCached, nil
	}

	entry, ok := s.cache.Lookup(name)
	if !ok {
		return RefreshNotCached, nil // never cached: a no-op by contract
	}

	st, err := s.src.Stat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// The origin lost the file: the entry describes nothing
			// servable anymore. Invalidate it and report the outcome.
			s.cache.Evict(name)
			return RefreshNotCached, nil
		}
		return "", fmt.Errorf("refresh %s: %w", urlPath, err)
	}

	aspects := s.rules.Match(urlPath, st.Size, domain.PathTypeFile)
	if aspects.Cache == domain.CacheNever {
		// A size-conditioned never rule (the stat size is in hand
		// now): total like every never decision — the stale entry
		// goes, and the path is not cached.
		s.cache.Evict(name)
		return RefreshNotCached, nil
	}
	if aspects.Cache != domain.CacheAlways && st.Size > s.maxEntrySize {
		// Over the admission cutoff without an always rule, the
		// normal pipeline streams this path — refresh does not force
		// a store past the policy. Unreachable in practice: such a
		// file can never have been admitted.
		return RefreshNotCached, nil
	}

	if st.Size == entry.Size && st.ModTime.Equal(entry.ModTime) {
		// Unchanged: the stored entry is exactly what the origin
		// holds. Confirm it — the revalidation window re-arms — with
		// no re-read.
		entry.MarkValidated(time.Now())
		return RefreshRefreshed, nil
	}

	// Changed: entries are immutable after admission, so evict
	// and re-fill through the normal pipeline.
	s.cache.Evict(name)
	plan := s.planFill(aspects, st.Size)
	if plan.mode == domain.FillSync {
		file, err := s.fillSync(context.Background(), name, urlPath, domain.DecisionMiss, plan)
		if err != nil {
			return "", err // the origin vanished between the stat and the fill
		}
		defer file.Close() // releases the fallback-stream handle, if any
		if file.Decision == domain.DecisionBypass {
			// The refill could not store — hard-cap refusal,
			// retention refusal, or it grew again mid-read: the path
			// is not cached now, and the next request streams like
			// any refused fill.
			return RefreshNotCached, nil
		}
		return RefreshRefreshed, nil
	}
	s.spawnLoader(name, plan)
	return RefreshRefreshing, nil
}

// refreshListing is Refresh for one directory listing (the
// trailing-slash form, spec story 29's "one path" covering listings):
// GLOSSARY Refresh semantics against the synthetic listing key. The
// forced check is a stat of the directory — an unchanged entry is
// confirmed (its revalidation window re-arms, no re-render); a changed
// one is evicted and regenerated through the normal listing pipeline.
// Design choice: regeneration is SYNCHRONOUS — the app already exposes
// the listing fill as a cheap synchronous call (fillListing, one
// readdir+stat sweep behind the same singleflight and
// reserve-before-read admission as a miss), so refresh reuses it and
// reports refreshed; the next request HITs the regenerated listing
// instead of triggering the regeneration itself. A regeneration that
// could not store (over the admission cutoff without `cache: always`,
// or a hard-cap refusal) reports not_cached, like a refused file
// refill. An uncached listing is a no-op by contract.
func (s *FileServer) refreshListing(name, urlPath string) (RefreshStatus, error) {
	key := domain.ListingKey(name)

	// The same pre-stat fast path as serving a listing: a size-free
	// never rule means no cache work exists for this path.
	if s.rules.Never(urlPath, domain.PathTypeDir) {
		return RefreshNotCached, nil
	}

	entry, ok := s.cache.Lookup(key)
	if !ok {
		return RefreshNotCached, nil // never cached: a no-op by contract
	}

	st, err := s.src.Stat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// The origin lost the directory: the listing describes
			// nothing servable anymore. Evict it and report the outcome.
			s.cache.Evict(key)
			return RefreshNotCached, nil
		}
		return "", fmt.Errorf("refresh listing %s: %w", urlPath, err)
	}
	if !st.IsDir {
		// A file now sits where the listing's directory was: the entry
		// describes nothing servable anymore.
		s.cache.Evict(key)
		return RefreshNotCached, nil
	}

	aspects := s.rules.Match(urlPath, entry.Size, domain.PathTypeDir)
	if aspects.Cache == domain.CacheNever {
		// A never rule with the listing size in hand: total like every
		// never decision — the listing goes, and the path is not
		// cached.
		s.cache.Evict(key)
		return RefreshNotCached, nil
	}

	if st.ModTime.Equal(entry.ModTime) {
		// Unchanged: the stored listing already reflects the
		// directory. Confirm it — the revalidation window re-arms —
		// with no re-render.
		entry.MarkValidated(time.Now())
		return RefreshRefreshed, nil
	}

	// Changed: the generated listing is immutable after admission, so
	// evict and regenerate through the normal pipeline. Admin refresh is
	// an explicit operator override, so the minimum-access gate is
	// waived (still subject to the hard cap and existing rules).
	s.cache.Evict(key)
	file, err := s.fillListing(name, urlPath, domain.DecisionMiss, true)
	if err != nil {
		return "", err
	}
	if file.Decision == domain.DecisionBypass {
		// The regenerated listing could not be stored — over the
		// admission cutoff without an always rule, or a hard-cap
		// refusal: the path is not cached now, and the next request
		// regenerates like any uncut listing.
		return RefreshNotCached, nil
	}
	return RefreshRefreshed, nil
}
