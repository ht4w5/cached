// index.go holds the pure types of the autoindex slice (ticket 08,
// GLOSSARY: Listing): the mode enum and the synthetic key scheme under
// which generated listings are stored as cache entries.

package domain

import "strings"

// IndexMode is how directory requests are answered (autoindex.mode):
// a human HTML listing, JSON byte-compatible with nginx's
// autoindex_format json, or 404. One mode for the whole server — a
// static deployment property, restart-only.
type IndexMode string

const (
	// IndexHTML renders a bare nginx-style human-readable listing: an
	// <hr><pre> page with a ../ parent link, no CSS, and no nginx
	// byte-compatibility.
	IndexHTML IndexMode = "html"
	// IndexJSON renders the nginx autoindex_format json shape: array
	// of {name, type, mtime, size} entries, byte-compatible so
	// existing scrapers keep working unchanged (user story 20).
	IndexJSON IndexMode = "json"
	// IndexOff disables listings: directory requests 404.
	IndexOff IndexMode = "off"
)

// listingKeyPrefix is the NUL-prefixed synthetic namespace for
// generated directory listings. NUL cannot occur in an origin file
// name, so listings never collide with file entries.
const listingKeyPrefix = "\x00index:"

// ListingKey is the synthetic cache key under which the generated
// listing of the root-relative directory name is stored.
func ListingKey(name string) string { return listingKeyPrefix + name }

// IsListingKey reports whether key names a synthetic generated listing
// rather than an origin file. The entry list/prefill path persists
// origin files only: listings regenerate from their directory's mtime.
func IsListingKey(key string) bool { return strings.HasPrefix(key, listingKeyPrefix) }
