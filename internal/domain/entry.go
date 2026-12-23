package domain

import (
	"fmt"
	"sync/atomic"
	"time"
)

// EntryOverhead is the fixed bytes charged per stored entry on top of
// key and value (ADR-0002): it stands in for the entry struct, its map
// slot, and its list node.
const EntryOverhead = 256

// Entry is one cached origin file: key, value bytes, the origin metadata
// needed to serve it, and access stats (GLOSSARY: Entry). The value is
// immutable after admission — nothing writes it again, and transport
// layers must only wrap it in read-only views (a bytes.Reader). The
// access stats mutate by design: they record what the entry delivered.
type Entry struct {
	// Key is the cache key: the root-relative origin name.
	Key string
	// Bytes is the whole cached value, a plain byte slice so the
	// garbage collector never scans cached data.
	Bytes []byte
	// Size is the origin size at admission (== len(Bytes)).
	Size int64
	// ModTime is the origin modification time at admission.
	ModTime time.Time
	// ETag is the strong validator computed at admission.
	ETag string
	// Checksum is the CRC32C (Castagnoli) of Bytes, computed at
	// admission when integrity mode is on (ticket 10's cache.
	// integrity_check); zero otherwise. The field is always present —
	// a uint32 per entry is negligible next to the value bytes it
	// guards, and Entry is already a pointer-bearing struct, so the
	// garbage collector's scan set does not change. Immutable after
	// admission like the content fields.
	Checksum uint32

	// validatedAt is the last time the entry's bytes were confirmed
	// against the origin: at admission (the bytes were just read) and
	// on every successful revalidation. It is access bookkeeping like
	// hits and bytesServed — the entry's content and identity stay
	// immutable after admission.

	hits        atomic.Int64
	bytesServed atomic.Int64
	validatedAt atomic.Int64 // unix nanos of the last origin validation
	lastAccess  atomic.Int64 // unix nanos of the last HIT response (or admission)
	admittedAt  atomic.Int64 // unix nanos of the admission — the commit that stored the entry
}

// RecordHit records one completed HIT response served from this entry:
// Hits counts the responses that found it in cache, BytesServed the
// body bytes those responses delivered. (The filling request's bytes
// count only in the cache's aggregate MISS counters.)
func (e *Entry) RecordHit(bodyBytes int64) {
	e.hits.Add(1)
	e.bytesServed.Add(bodyBytes)
}

// Hits returns how many responses were served from this entry.
func (e *Entry) Hits() int64 { return e.hits.Load() }

// BytesServed returns the body bytes delivered from this entry.
func (e *Entry) BytesServed() int64 { return e.bytesServed.Load() }

// MarkValidated records at as the last time the entry's bytes were
// confirmed against the origin — admission, or a revalidation stat
// whose size and mtime matched. The revalidation window (ticket 05)
// trusts this timestamp to skip origin stats on hot paths.
func (e *Entry) MarkValidated(at time.Time) { e.validatedAt.Store(at.UnixNano()) }

// ValidatedAt returns the last validation time; the Unix epoch means
// never validated (a positive window always revalidates first).
func (e *Entry) ValidatedAt() time.Time { return time.Unix(0, e.validatedAt.Load()) }

// ETag returns the strong validator for one origin state: hexadecimal
// mtime and size, the format clients saw before the cache existed.
func ETag(modTime time.Time, size int64) string {
	return fmt.Sprintf(`"%x-%x"`, modTime.Unix(), size)
}

// MarkAccessed records at as the entry's last access — its admission or
// the completion of a HIT response it served. Access bookkeeping like
// hits and bytesServed; the entry's content and identity stay immutable
// after admission.
func (e *Entry) MarkAccessed(at time.Time) { e.lastAccess.Store(at.UnixNano()) }

// AccessedAt returns the last access time; the Unix epoch means the
// entry was never served from (or predates this bookkeeping).
func (e *Entry) AccessedAt() time.Time { return time.Unix(0, e.lastAccess.Load()) }

// MarkAdmitted records at as the entry's admission — the one commit
// that stored it. Written once, alongside the other admission-time
// stats; the age the admin dump reports (age_seconds, spec story 30)
// counts from here.
func (e *Entry) MarkAdmitted(at time.Time) { e.admittedAt.Store(at.UnixNano()) }

// AdmittedAt returns the admission time; the Unix epoch means the
// entry predates this bookkeeping.
func (e *Entry) AdmittedAt() time.Time { return time.Unix(0, e.admittedAt.Load()) }
