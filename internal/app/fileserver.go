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
)

// ErrNotFound reports a URL path that does not resolve to a servable
// origin file: missing, a directory (autoindex is off in this slice), or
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
	maxEntrySize int64
	syncFillMax  int64

	// revalidateTTL is the global revalidation window (ticket 05):
	// zero revalidates every hit; a positive window batches the
	// per-hit origin stats.
	revalidateTTL time.Duration

	// Fill-mode machinery (coalesce.go): per-key singleflight for sync
	// fills, spawn dedup and lifecycle bookkeeping for background
	// loaders.
	fills coalescer
}

// NewFileServer builds the use case over one origin and one cache.
// maxEntrySize is the admission cutoff: origin files larger than it
// are streamed (BYPASS) and never stored. syncFillMax is the sync-fill
// cutoff: misses at or below it fill synchronously while the request
// waits; larger misses stream immediately as one background loader
// fills (GLOSSARY: Fill, Loader). revalidateTTL is the global
// revalidation window: zero revalidates every hit with a cheap origin
// stat; a positive window batches the stats (ticket 05).
func NewFileServer(src domain.FileSource, cache domain.Cache, maxEntrySize, syncFillMax int64, revalidateTTL time.Duration) *FileServer {
	if syncFillMax < 0 {
		syncFillMax = 0 // every miss async; config validation keeps this unreachable
	}
	return &FileServer{
		src:           src,
		cache:         cache,
		maxEntrySize:  maxEntrySize,
		syncFillMax:   syncFillMax,
		revalidateTTL: revalidateTTL,
	}
}

// ServePath resolves the request URL path (which always begins with
// "/"). The lookup happens first, and a hit is guarded by
// revalidation (GLOSSARY: Revalidate): a cheap stat of the origin
// compares size and mtime — a match serves from RAM without an origin
// read (HIT); a mismatch means the repo mutated the file in place, so
// the immutable entry is invalidated, the path refilled through the
// normal fill pipeline, and the request answered with the fresh bytes
// (STALE — a STALE response never serves old content). A miss stats
// the origin file without opening a handle — over the admission cutoff
// it streams (BYPASS, never stored); at or below the sync-fill cutoff
// the cache fills it under the reserve-before-read protocol and the
// response serves from RAM (MISS); above the sync cutoff it streams
// immediately (BYPASS) while one background loader fills the entry.
// A fill that was not stored (hard cap, grown mid-read) or failed
// falls back to streaming, so the client always gets origin bytes.
// The returned error matches ErrNotFound when the path is not
// servable.
func (s *FileServer) ServePath(ctx context.Context, urlPath string) (ServeFile, error) {
	name := strings.TrimPrefix(urlPath, "/")
	if entry, ok := s.cache.Lookup(name); ok {
		fresh, err := s.revalidate(name, entry)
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
		// after admission, so invalidate the old one and refill a NEW
		// entry, answering with fresh bytes as STALE.
		s.cache.Evict(name)
		return s.fill(name, urlPath, domain.DecisionStale)
	}
	return s.fill(name, urlPath, domain.DecisionMiss)
}

// revalidate guards one hit against in-place origin changes: a cheap
// stat of the origin (page-cached, ~µs) compares size and mtime against
// the entry. A match re-arms the entry's validation timestamp and
// reports fresh; a mismatch reports stale, and the caller evicts and
// refills. Revalidation never opens the origin file. Within the
// revalidation window the entry's last validation is trusted and the
// stat is skipped — bounded staleness in exchange for fewer stats on
// very hot paths.
func (s *FileServer) revalidate(name string, entry *domain.Entry) (bool, error) {
	if ttl := s.revalidateWindow(name); ttl > 0 && time.Since(entry.ValidatedAt()) < ttl {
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

// revalidateWindow returns how long one entry's last validation stays
// trusted before the next hit must stat the origin again: zero (the
// default) revalidates every hit. The per-rule `revalidate` aspect
// (ticket 07) plugs in here — a rules-aware resolver will return the
// matched rule's window for this key instead of the global value.
func (s *FileServer) revalidateWindow(key string) time.Duration {
	return s.revalidateTTL
}

// fill resolves name from the origin, stat-first — no handle is held
// while deciding: over the admission cutoff it streams (BYPASS, never
// stored); otherwise the fill mode follows the sync-fill cutoff — at
// or below it the cache fills synchronously under the
// reserve-before-read protocol and the response serves from RAM with
// the caller's decision (MISS for a cold path, STALE after a
// revalidation mismatch); above it the request streams immediately
// (BYPASS, an async fill in flight) while one background loader fills
// the entry (GLOSSARY: Fill, Loader). A sync fill that was not stored
// or failed falls back to streaming, so the client always gets origin
// bytes.
func (s *FileServer) fill(name, urlPath string, decision domain.Decision) (ServeFile, error) {
	st, err := s.src.Stat(name)
	if err != nil {
		return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
	}
	if st.IsDir {
		return ServeFile{}, fmt.Errorf("%w: %s is a directory", ErrNotFound, urlPath)
	}

	// Over the admission cutoff: stream, never store. Below it, the
	// fill mode follows the sync-fill cutoff: small misses fill while
	// the request waits; large ones stream immediately while one
	// background loader fills (GLOSSARY: Fill, Loader).
	if st.Size > s.maxEntrySize {
		return s.streamOrigin(name, urlPath)
	}
	if st.Size <= s.syncFillMax {
		return s.fillSync(name, urlPath, decision)
	}
	return s.fillAsync(name, urlPath)
}

// streamOrigin streams the origin file (BYPASS, the ticket-01 origin
// path): one fresh handle, stat'd from the handle itself so the served
// metadata always describes the streamed bytes, and closed when the
// response completes.
func (s *FileServer) streamOrigin(name, urlPath string) (ServeFile, error) {
	f, err := s.src.Open(name)
	if err != nil {
		return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return ServeFile{}, fmt.Errorf("stat origin %s: %w", urlPath, err)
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
