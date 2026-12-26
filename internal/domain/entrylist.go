// entrylist.go holds the persistence seam for the cache entry list:
// the ordered origin-file keys saved on graceful shutdown and loaded on
// restart to prefill the cache. The file format and atomic replacement
// belong to the infra implementation; the app depends only on this
// narrow interface.

package domain

import "errors"

// ErrEntryListNotFound reports that no persisted entry list exists yet
// (a clean cold start). It is distinct from a corrupt or unreadable list,
// which is an error the runtime logs before continuing cold.
var ErrEntryListNotFound = errors.New("entry list not found")

// EntryListStore persists the ordered cache entry keys.
type EntryListStore interface {
	// Path reports the store's configured file path (used for logs and
	// diagnostics).
	Path() string

	// Load returns the persisted keys in their saved priority order
	// (least valuable first), or an error wrapping ErrEntryListNotFound
	// when no list exists yet.
	Load() ([]string, error)

	// Save atomically replaces the persisted list with keys. On failure
	// any previously saved list must remain intact.
	Save(keys []string) error
}
