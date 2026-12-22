// Tests for the domain.Cache seam: whole-file entries under a hard,
// never-overridable byte cap. The tests speak only through the public
// interface (Fill/Lookup/Record*/Stats) — no private internals — with a
// controllable fake origin file for the growth and error scenarios that
// a real filesystem cannot produce deterministically.
package memorycache_test

import (
	"bytes"
	"fmt"
	"io"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// modTime is a fixed admission-time mtime, chosen like the httpapi
// fixture's: 2024-01-02T03:04:05Z.
var modTime = time.Unix(1_704_163_450, 0).UTC()

// wantETag computes the strong validator independently of the
// implementation: hexadecimal mtime and size, the format clients
// already saw before the cache existed.
func wantETag(size int64) string {
	return fmt.Sprintf(`"%x-%x"`, modTime.Unix(), size)
}

// accountedBytes recomputes the per-entry charge against the cap from
// the ADR-0002 formula, independently of the implementation.
func accountedBytes(key string, size int64) int64 {
	return int64(len(key)) + size + domain.EntryOverhead
}

// fakeFile is a controllable origin file: Stat reports a scriptable size
// (which may differ from the content, for growth scenarios) and reads
// can be made to fail at a chosen offset.
type fakeFile struct {
	content []byte
	size    int64 // what Stat reports
	errAt   int   // -1: reads never fail; otherwise reads fail at this offset
	err     error
	off     int
	closed  atomic.Int64
}

func newFakeFile(content string) *fakeFile {
	return &fakeFile{content: []byte(content), size: int64(len(content)), errAt: -1, err: io.ErrClosedPipe}
}

func (f *fakeFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: f.size, ModTime: modTime}, nil
}

func (f *fakeFile) Read(p []byte) (int, error) {
	if f.errAt >= 0 {
		if f.off >= f.errAt {
			return 0, f.err
		}
		// Reads never cross the failure offset, so a full-buffer read
		// turns into partial data + error on the next call.
		if f.off+len(p) > f.errAt {
			p = p[:f.errAt-f.off]
		}
	}
	if f.off >= len(f.content) {
		return 0, io.EOF
	}
	n := copy(p, f.content[f.off:])
	f.off += n
	return n, nil
}

func (f *fakeFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		f.off = int(offset)
	case io.SeekCurrent:
		f.off += int(offset)
	case io.SeekEnd:
		f.off = len(f.content) + int(offset)
	}
	return int64(f.off), nil
}

func (f *fakeFile) Close() error {
	f.closed.Add(1)
	return nil
}

// newCache builds one cache over deterministic options.
func newCache(t *testing.T, cap, shards int64) *memorycache.Cache {
	t.Helper()
	c, err := memorycache.New(memorycache.Options{Cap: cap, Shards: int(shards)})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	return c
}

func TestFillStoresEntryServedFromLookup(t *testing.T) {
	const key = "dists/Release"
	content := "mirror bytes, whole-file cached"
	cache := newCache(t, 1<<20, 32)

	entry, stored, err := cache.Fill(key, newFakeFile(content))
	if err != nil {
		t.Fatalf("Fill: %v", err)
	}
	if !stored {
		t.Fatal("Fill: stored = false, want true")
	}
	if !bytes.Equal(entry.Bytes, []byte(content)) {
		t.Errorf("entry bytes = %q, want the origin content", entry.Bytes)
	}
	if entry.Key != key {
		t.Errorf("entry key = %q, want %q", entry.Key, key)
	}
	if entry.Size != int64(len(content)) {
		t.Errorf("entry size = %d, want %d", entry.Size, len(content))
	}
	if !entry.ModTime.Equal(modTime) {
		t.Errorf("entry modtime = %v, want the stat's %v", entry.ModTime, modTime)
	}
	if got := entry.ETag; got != wantETag(int64(len(content))) {
		t.Errorf("entry etag = %q, want %q", got, wantETag(int64(len(content))))
	}

	// A second read of the same origin finds the stored entry.
	got, ok := cache.Lookup(key)
	if !ok {
		t.Fatal("Lookup after Fill: miss, want hit")
	}
	if got != entry {
		t.Error("Lookup returned a different entry than Fill")
	}

	// Accounting: one entry charged key + value + fixed overhead.
	st := cache.Stats()
	if st.Entries != 1 {
		t.Errorf("entries = %d, want 1", st.Entries)
	}
	if st.AccountedBytes != accountedBytes(key, int64(len(content))) {
		t.Errorf("accounted bytes = %d, want %d", st.AccountedBytes,
			accountedBytes(key, int64(len(content))))
	}
	if st.ReservedBytes != 0 {
		t.Errorf("reserved bytes = %d, want 0 after a completed fill", st.ReservedBytes)
	}
}

func TestEntryValueStaysPlainByteSlice(t *testing.T) {
	// The memory-safety design leans on entry values being plain byte
	// slices: no pointers, so the garbage collector never scans cached
	// data (PLAN, "Memory model & hard cap"). A struct-with-pointers
	// wrapper would silently inflate GC work at a 40GiB cache.
	cache := newCache(t, 1<<20, 32)
	entry, stored, err := cache.Fill("pool/main/a/app.deb", newFakeFile("package bytes"))
	if err != nil || !stored {
		t.Fatalf("Fill: stored=%t err=%v", stored, err)
	}
	if got := reflect.TypeOf(entry.Bytes); got.Kind() != reflect.Slice || got.Elem().Kind() != reflect.Uint8 {
		t.Errorf("entry value type = %v, want a plain byte slice", got)
	}
}

func TestFillReadErrorReleasesReservation(t *testing.T) {
	// ADR-0002: the reservation is released on read failure. Observable
	// through the seam: after a failed fill, no entry exists and no bytes
	// remain held against the cap.
	const key = "pool/broken.deb"
	f := newFakeFile("enough bytes to matter")
	f.errAt = 4 // the read dies after four bytes
	cache := newCache(t, 1<<20, 32)

	_, stored, err := cache.Fill(key, f)
	if err == nil {
		t.Fatal("Fill with a failing read succeeded, want error")
	}
	if stored {
		t.Error("Fill with a failing read stored an entry")
	}
	if _, ok := cache.Lookup(key); ok {
		t.Error("Lookup after failed fill found an entry")
	}
	st := cache.Stats()
	if st.ReservedBytes != 0 {
		t.Errorf("reserved bytes = %d, want the reservation released", st.ReservedBytes)
	}
	if st.AccountedBytes != 0 {
		t.Errorf("accounted bytes = %d, want 0 (nothing was stored)", st.AccountedBytes)
	}
	if st.Entries != 0 {
		t.Errorf("entries = %d, want 0", st.Entries)
	}

	// The released reservation must not poison the cap: the next fill
	// of the same size fits.
	if _, stored, err := cache.Fill(key, newFakeFile("enough bytes to matter")); err != nil || !stored {
		t.Fatalf("Fill after a released reservation: stored=%t err=%v", stored, err)
	}
}

func TestFillDropsEntryWhenFileGrewMidRead(t *testing.T) {
	// The origin mutates in place. A file that grew between stat and
	// read would produce an entry describing the wrong bytes: the fill
	// is dropped (not an error — the caller streams fresh bytes instead).
	const key = "dists/Release"
	content := "grew after stat"
	f := newFakeFile(content)
	f.size = 5 // stat saw 5 bytes; the content is longer
	cache := newCache(t, 1<<20, 32)

	entry, stored, err := cache.Fill(key, f)
	if err != nil {
		t.Fatalf("Fill of a grown file: %v, want no error", err)
	}
	if stored || entry != nil {
		t.Fatalf("Fill of a grown file stored=%t entry=%v, want dropped", stored, entry)
	}
	if _, ok := cache.Lookup(key); ok {
		t.Error("Lookup after a dropped fill found an entry")
	}
	st := cache.Stats()
	if st.Entries != 0 || st.AccountedBytes != 0 || st.ReservedBytes != 0 {
		t.Errorf("stats after a dropped fill = %+v, want a clean slate", st)
	}
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	for _, tt := range []struct {
		name   string
		opts   memorycache.Options
		wantIn string
	}{
		{"zero cap", memorycache.Options{Shards: 32}, "cap"},
		{"negative cap", memorycache.Options{Cap: -1, Shards: 32}, "cap"},
		{"zero shards", memorycache.Options{Cap: 1 << 20}, "shards"},
	} {
		_, err := memorycache.New(tt.opts)
		if err == nil {
			t.Fatalf("%s: New succeeded, want error", tt.name)
		}
		if !bytes.Contains([]byte(err.Error()), []byte(tt.wantIn)) {
			t.Errorf("%s: error = %q, want mentioning %q", tt.name, err, tt.wantIn)
		}
	}
}
