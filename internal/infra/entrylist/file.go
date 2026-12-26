// Package entrylist implements the domain.EntryListStore over a local
// file: a versioned, line-oriented JSON stream with atomic replacement.
// The first line is a header object ({"version":1}); every following
// line is one JSON-encoded cache key. JSON escaping keeps arbitrary
// path bytes safe, and streaming avoids materializing a huge JSON
// array. Save writes a temp file in the same directory, syncs it, and
// renames it over the target so a failed or interrupted save leaves the
// old list intact.
package entrylist

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ht4w5/cached/internal/domain"
)

// Version is the current entry-list file format version.
const Version = 1

// Store persists the entry list at one filesystem path.
type Store struct {
	path string
}

// compile-time interface check.
var _ domain.EntryListStore = (*Store)(nil)

// New builds a store at path. The path is not touched until Load or Save;
// an empty path is rejected by those operations.
func New(path string) *Store {
	return &Store{path: path}
}

// Path reports the configured file path (for logs and diagnostics).
func (s *Store) Path() string { return s.path }

// header is the first JSON value in the file.
type header struct {
	Version int `json:"version"`
}

// Load reads the persisted entry list in saved order. A missing file
// reports domain.ErrEntryListNotFound; malformed headers/keys or an
// unknown version report an error naming the path so the runtime can log
// a warning and start cold.
func (s *Store) Load() ([]string, error) {
	if s.path == "" {
		return nil, fmt.Errorf("entry list path is empty")
	}
	f, err := os.Open(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", domain.ErrEntryListNotFound, s.path)
		}
		return nil, fmt.Errorf("open entry list %s: %w", s.path, err)
	}
	defer f.Close()

	dec := json.NewDecoder(bufio.NewReader(f))
	var hdr header
	if err := dec.Decode(&hdr); err != nil {
		return nil, fmt.Errorf("read entry list header %s: %w", s.path, err)
	}
	if hdr.Version != Version {
		return nil, fmt.Errorf("entry list %s: unsupported version %d (want %d)", s.path, hdr.Version, Version)
	}

	var keys []string
	for {
		var key string
		err := dec.Decode(&key)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read entry list %s: %w", s.path, err)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// Save atomically replaces the persisted list. The temp file lives in
// the target's directory so Rename is atomic on one filesystem; any
// error removes the temp file and leaves the previous list untouched.
func (s *Store) Save(keys []string) error {
	if s.path == "" {
		return fmt.Errorf("entry list path is empty")
	}
	dir := filepath.Dir(s.path)
	base := filepath.Base(s.path)
	tmp, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp entry list for %s: %w", s.path, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp entry list for %s: %w", s.path, err)
	}

	w := bufio.NewWriter(tmp)
	enc := json.NewEncoder(w)
	if err := enc.Encode(header{Version: Version}); err != nil {
		cleanup()
		return fmt.Errorf("encode entry list header %s: %w", s.path, err)
	}
	for _, key := range keys {
		if err := enc.Encode(key); err != nil {
			cleanup()
			return fmt.Errorf("encode entry list key for %s: %w", s.path, err)
		}
	}
	if err := w.Flush(); err != nil {
		cleanup()
		return fmt.Errorf("flush entry list %s: %w", s.path, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync entry list %s: %w", s.path, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp entry list %s: %w", s.path, err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("replace entry list %s: %w", s.path, err)
	}
	// Best-effort parent fsync so the rename is durable on power loss;
	// failure here does not undo the already-visible replacement.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
