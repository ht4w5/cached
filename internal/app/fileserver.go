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
// fills (GLOSSARY: Fill, Loader).
func NewFileServer(src domain.FileSource, cache domain.Cache, maxEntrySize, syncFillMax int64) *FileServer {
	if syncFillMax < 0 {
		syncFillMax = 0 // every miss async; config validation keeps this unreachable
	}
	return &FileServer{src: src, cache: cache, maxEntrySize: maxEntrySize, syncFillMax: syncFillMax}
}

// ServePath resolves the request URL path (which always begins with
// "/"). The lookup happens first: a hit serves from RAM without
// touching the origin. A miss stats the origin without opening a
// handle — over the admission cutoff it streams (BYPASS, never stored);
// otherwise the cache fills it under the reserve-before-read protocol
// and the response serves from RAM (MISS). A fill that was not stored
// (hard cap, grown mid-read) or failed falls back to streaming, so the
// client always gets origin bytes. The returned error matches
// ErrNotFound when the path is not servable.
func (s *FileServer) ServePath(ctx context.Context, urlPath string) (ServeFile, error) {
	name := strings.TrimPrefix(urlPath, "/")
	if entry, ok := s.cache.Lookup(name); ok {
		return fromEntry(entry, domain.DecisionHit), nil
	}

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
		return s.fillSync(name, urlPath)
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
