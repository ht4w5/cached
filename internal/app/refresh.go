// refresh.go implements the admin refresh action (GLOSSARY: Refresh):
// an operator-forced revalidation of one cached path. A cached path
// whose origin changed is evicted and re-filled through the normal
// pipeline — synchronously at or below the sync-fill cutoff (the fill
// completes before the response), as one background loader above it.
// An unchanged path is confirmed as-is, and an uncached path is a
// no-op. The action always returns immediately.

package app

import (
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
	// never by policy, refused by the hard cap, or invalidated because
	// the origin lost the file. Never a fill on its own.
	RefreshNotCached RefreshStatus = "not_cached"
)

// Refresh force-revalidates one cached path and returns immediately.
// The semantics, in order:
//
//   - a `cache: never` path (decidable without a size) or an uncached
//     path is a no-op — not_cached; refresh only ever concerns cached
//     paths;
//   - the origin's stat decides: an unchanged entry is confirmed (its
//     revalidation window re-arms) — refreshed with no re-read, since
//     the entry already holds exactly what the origin holds;
//   - a changed entry is invalidated and re-filled through the normal
//     fill pipeline under the matched rule's aspects: at or below
//     sync_fill_max the fill completes synchronously — refreshed;
//     above it one background loader fills — refreshing. Evicting
//     before the fill also frees the old bytes, so a file that grew
//     is not refused because its own old entry held the room;
//   - an origin the stat cannot find invalidates the entry and
//     reports not_cached; other origin errors fail the action.
func (s *FileServer) Refresh(urlPath string) (RefreshStatus, error) {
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

	// Changed: entries are immutable after admission, so invalidate
	// and re-fill through the normal pipeline.
	s.cache.Evict(name)
	plan := s.planFill(aspects, st.Size)
	if plan.mode == domain.FillSync {
		file, err := s.fillSync(name, urlPath, domain.DecisionMiss, plan)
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
