// Tests for the domain.Cache seam: whole-file entries under a hard,
// never-overridable byte cap. The tests speak only through the public
// interface (Fill/Lookup/Record*/Stats) — no private internals — with a
// controllable fake origin file for the growth and error scenarios that
// a real filesystem cannot produce deterministically.
package memorycache_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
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
func newCache(t *testing.T, capBytes, shards int64) *memorycache.Cache {
	t.Helper()
	c, err := memorycache.New(memorycache.Options{Cap: capBytes, Shards: int(shards)})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	return c
}

func TestFillStoresEntryServedFromLookup(t *testing.T) {
	const key = "dists/Release"
	content := "mirror bytes, whole-file cached"
	cache := newCache(t, 1<<20, 32)
	origin := newFakeFile(content)

	entry, stored, err := cache.Fill(key, origin)
	if err != nil {
		t.Fatalf("Fill: %v", err)
	}
	if !stored {
		t.Fatal("Fill: stored = false, want true")
	}
	// Fill must not close the caller's handle: on a fill that could not
	// store, the caller streams the same file.
	if got := origin.closed.Load(); got != 0 {
		t.Errorf("Fill closed the caller's file handle (%d closes), want it left open", got)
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
	entry, stored, err := cacheFill(t, cache, "pool/main/a/app.deb", 40)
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

// value returns n bytes of deterministic origin content.
func value(n int) []byte {
	return bytes.Repeat([]byte("0123456789"), n/10+1)[:n]
}

// cacheFill fills key with a value of the given size, returning the
// fill outcome for the caller's behavioral assertions.
func cacheFill(t *testing.T, c *memorycache.Cache, key string, valueLen int) (*domain.Entry, bool, error) {
	t.Helper()
	return c.Fill(key, &fakeFile{content: value(valueLen), size: int64(valueLen), errAt: -1, err: io.ErrClosedPipe})
}

func TestFillUnderPressureEvictsOnlyBeatableVictims(t *testing.T) {
	// Two entries fit the cap exactly. Under that pressure, retention
	// (ADR-0001) decides by frequency: a first-time candidate loses to
	// the victim's own estimate and streams (BYPASS) without evicting
	// anything; once its access history outranks the victim — the
	// untouched entry, never the touched one — the fill stores it.
	const (
		valueLen = 100
		entry    = int64(1 + valueLen + domain.EntryOverhead) // key "a"/"b"/"c"
	)
	cache := newCache(t, 2*entry, 1)
	if _, stored, err := cacheFill(t, cache, "a", valueLen); err != nil || !stored {
		t.Fatalf("fill a: stored=%t err=%v", stored, err)
	}
	if _, stored, err := cacheFill(t, cache, "b", valueLen); err != nil || !stored {
		t.Fatalf("fill b: stored=%t err=%v", stored, err)
	}
	if _, ok := cache.Lookup("a"); !ok { // a's second access promotes it
		t.Fatal("lookup a: miss, want hit")
	}

	if _, stored, err := cacheFill(t, cache, "c", valueLen); err != nil || stored {
		t.Fatalf("first-time fill c under pressure: stored=%t err=%v, want rejection", stored, err)
	}
	st := cache.Stats()
	if st.Entries != 2 || st.Evictions != 0 {
		t.Errorf("after the rejected fill: entries=%d evictions=%d, want 2/0", st.Entries, st.Evictions)
	}

	// The rejected access counted: the retry outranks the victim.
	if _, stored, err := cacheFill(t, cache, "c", valueLen); err != nil || !stored {
		t.Fatalf("retry fill c under pressure: stored=%t err=%v (want admission)", stored, err)
	}
	if _, ok := cache.Lookup("b"); ok {
		t.Error("lookup b after c's admission: hit, want miss (b was the untouched victim)")
	}
	for _, hot := range []string{"a", "c"} {
		if _, ok := cache.Lookup(hot); !ok {
			t.Errorf("lookup %s after c's admission: miss, want hit", hot)
		}
	}
	st = cache.Stats()
	if st.Entries != 2 {
		t.Errorf("entries = %d, want 2", st.Entries)
	}
	if st.Evictions != 1 {
		t.Errorf("evictions = %d, want 1", st.Evictions)
	}
	if st.AccountedBytes != 2*entry {
		t.Errorf("accounted bytes = %d, want %d (two entries)", st.AccountedBytes, 2*entry)
	}
}

func TestFillNeverEvictsForAnEntryThatCannotFit(t *testing.T) {
	// An entry larger than the shard's whole quota can never fit;
	// evicting everything to discover that would throw away hot data for
	// nothing. The fill is simply not cached.
	const (
		valueLen = 100
		entry    = int64(1 + valueLen + domain.EntryOverhead)
	)
	cache := newCache(t, 2*entry, 1)
	for _, key := range []string{"a", "b"} {
		if _, stored, err := cacheFill(t, cache, key, valueLen); err != nil || !stored {
			t.Fatalf("fill %s: stored=%t err=%v", key, stored, err)
		}
	}

	_, stored, err := cacheFill(t, cache, "big", 4096)
	if err != nil {
		t.Fatalf("fill of an over-quota entry: %v, want no error", err)
	}
	if stored {
		t.Error("fill of an over-quota entry stored it, want refusal")
	}
	for _, key := range []string{"a", "b"} {
		if _, ok := cache.Lookup(key); !ok {
			t.Errorf("lookup %s after the refused fill: miss, want hit (nothing should have been evicted)", key)
		}
	}
	st := cache.Stats()
	if st.Entries != 2 || st.Evictions != 0 {
		t.Errorf("entries = %d evictions = %d, want 2 and 0 (the impossible fill evicts nothing)",
			st.Entries, st.Evictions)
	}
}

func TestRecordAccumulatesDecisionAndEntryStats(t *testing.T) {
	// Decision counters and bytes-served counters accumulate on the
	// cache for the later metrics/admin slices; per-entry stats describe
	// the hit path (a MISS's bytes still count in the aggregate).
	cache := newCache(t, 1<<20, 1)
	entry, stored, err := cacheFill(t, cache, "repomd.xml", 500)
	if err != nil || !stored {
		t.Fatalf("fill: stored=%t err=%v", stored, err)
	}

	cache.RecordMiss(500)       // the filling request, delivered from RAM
	cache.RecordHit(entry, 100) // a later range request
	cache.RecordHit(entry, 0)   // a conditional 304 on the entry
	cache.RecordBypass(4000)    // an over-cutoff stream from disk

	if got := entry.Hits(); got != 2 {
		t.Errorf("entry hits = %d, want 2 (the two HIT responses)", got)
	}
	if got := entry.BytesServed(); got != 100 {
		t.Errorf("entry bytes served = %d, want 100", got)
	}

	st := cache.Stats()
	if st.Hits != 2 || st.Misses != 1 || st.Bypasses != 1 {
		t.Errorf("decisions hit/miss/bypass = %d/%d/%d, want 2/1/1", st.Hits, st.Misses, st.Bypasses)
	}
	if st.BytesServedFromCache != 600 {
		t.Errorf("bytes served from cache = %d, want 600 (500 MISS + 100 HIT)", st.BytesServedFromCache)
	}
	if st.BytesServedFromDisk != 4000 {
		t.Errorf("bytes served from disk = %d, want 4000", st.BytesServedFromDisk)
	}
}

func TestRecordStaleCountsItsOwnDecision(t *testing.T) {
	// STALE is its own decision value (ticket 05): a re-filled
	// response counts in its own counter, never inside hits or misses,
	// and its bytes were served from RAM like a MISS.
	cache := newCache(t, 1<<20, 1)

	cache.RecordStale(500)
	cache.RecordStale(100) // a later range request on the re-filled entry

	st := cache.Stats()
	if st.Stales != 2 {
		t.Errorf("stales = %d, want 2", st.Stales)
	}
	if st.Hits != 0 || st.Misses != 0 || st.Bypasses != 0 {
		t.Errorf("decisions hit/miss/bypass = %d/%d/%d, want 0/0/0 (STALE is separate)",
			st.Hits, st.Misses, st.Bypasses)
	}
	if st.BytesServedFromCache != 600 {
		t.Errorf("bytes served from cache = %d, want 600 (both STALE responses served from RAM)",
			st.BytesServedFromCache)
	}
	if st.BytesServedFromDisk != 0 {
		t.Errorf("bytes served from disk = %d, want 0", st.BytesServedFromDisk)
	}
}

func TestEvictRemovesEntryAndReleasesBytes(t *testing.T) {
	// Freshness invalidates a changed entry via Evict: the entry is
	// gone, its bytes are released — and it is not counted as a
	// pressure eviction, so the eviction counter stays a retention
	// signal (a repo sync that revalidates everything must not look
	// like memory pressure).
	const key = "dists/Release"
	cache := newCache(t, 1<<20, 4)
	entry, stored, err := cacheFill(t, cache, key, 500)
	if err != nil || !stored {
		t.Fatalf("fill: stored=%t err=%v", stored, err)
	}

	if ok := cache.Evict("no-such-key"); ok {
		t.Error("Evict of an absent key = true, want false")
	}
	if ok := cache.Evict(key); !ok {
		t.Fatal("Evict of a stored key = false, want true")
	}
	if _, hit := cache.Lookup(key); hit {
		t.Error("Lookup after Evict: hit, want miss")
	}

	st := cache.Stats()
	if st.Entries != 0 || st.AccountedBytes != 0 {
		t.Errorf("after Evict entries=%d accounted=%d, want 0/0 (the entry's bytes are released)",
			st.Entries, st.AccountedBytes)
	}
	if st.Evictions != 0 {
		t.Errorf("evictions = %d, want 0 (an invalidation is not a pressure eviction)", st.Evictions)
	}
	if entry.Hits() != 0 {
		t.Errorf("evicted entry hits = %d, want its recorded past untouched", entry.Hits())
	}
}

func TestConcurrentEvictAndFillStayExact(t *testing.T) {
	// Revalidation invalidation (Evict, from a hit that saw the origin
	// change) races concurrent fills of the same key (misses and
	// refills). Whatever the interleaving, accounting must stay exact
	// once the dust settles: no leaked reservation, zero drift against
	// a recomputation from the entries actually stored.
	const (
		cap    = 8192
		shards = 4
		rounds = 200
	)
	cache := newCache(t, cap, shards)
	keys := []string{"repomd.xml", "Release", "Packages.xz", "file.iso"}
	content := strings.Repeat("x", 100)

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				key := keys[(w+i)%len(keys)]
				switch i % 3 {
				case 0:
					_, _, _ = cache.Fill(key, newFakeFile(content))
				case 1:
					cache.Evict(key)
				case 2:
					cache.Lookup(key)
				}
			}
		}(w)
	}
	wg.Wait()

	st := cache.Stats()
	if st.ReservedBytes != 0 {
		t.Errorf("reserved bytes = %d, want 0 (no fill was in flight at the end)", st.ReservedBytes)
	}
	if st.AccountedBytes+st.ReservedBytes > cap {
		t.Errorf("accounted+reserved = %d exceeds the cap %d", st.AccountedBytes+st.ReservedBytes, cap)
	}
	var wantAccounted int64
	for _, key := range keys {
		if e, ok := cache.Lookup(key); ok {
			wantAccounted += accountedBytes(key, int64(len(e.Bytes)))
		}
	}
	if st.AccountedBytes != wantAccounted {
		t.Errorf("accounted bytes = %d, want the recomputed %d (zero drift)", st.AccountedBytes, wantAccounted)
	}
}

func TestRecordFillCountsByMode(t *testing.T) {
	// Fill counters by mode (GLOSSARY: Fill) accumulate on the cache for
	// the metrics slice (ticket 09); ticket 06's coalescing tests read
	// them to prove one fill per coalesced group.
	cache := newCache(t, 1<<20, 1)

	cache.RecordFill(domain.FillSync)
	cache.RecordFill(domain.FillSync)
	cache.RecordFill(domain.FillAsync)

	st := cache.Stats()
	if st.SyncFills != 2 || st.AsyncFills != 1 {
		t.Errorf("fills sync/async = %d/%d, want 2/1", st.SyncFills, st.AsyncFills)
	}
}

func TestConcurrentFillsHoldCapInvariantAndZeroDrift(t *testing.T) {
	// The hard cap is the ticket's core promise: under fuzzed
	// concurrent fills — duplicate keys, over-quota candidates, injected
	// read errors, files that grow mid-read — the total accounted plus
	// reserved bytes must never exceed the cap, and once the dust
	// settles the counters must exactly match a recomputation from the
	// entries actually stored: zero accounting drift.
	const (
		cap    = 4096
		shards = 4 // per-shard quota 1024
		keys   = 200
	)
	cache := newCache(t, cap, shards)

	// Invariant sampler: poll the seam while the fills run. Every
	// observed total must stay within the cap — not transiently over,
	// not under concurrency.
	stop := make(chan struct{})
	breach := make(chan domain.Stats, 1)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			st := cache.Stats()
			if st.AccountedBytes+st.ReservedBytes > cap {
				select {
				case breach <- st:
				default:
				}
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(1, uint64(w+2))) // one RNG per worker: *Rand is not concurrency-safe
			for i := 0; i < 150; i++ {
				key := fmt.Sprintf("pool/%d.deb", rng.IntN(keys)) // shared across workers
				size := 1 + rng.Int64N(1200)
				f := &fakeFile{content: value(int(size)), size: size, errAt: -1, err: io.ErrClosedPipe}
				readFails := false
				switch rng.IntN(11) {
				case 0: // read fails partway: reservation must be released
					f.errAt = int(rng.Int64N(size))
					readFails = true
				case 1: // grew between stat and read: fill must be dropped
					f.size = size / 2
				}
				entry, stored, err := cache.Fill(key, f)
				if readFails {
					// The scripted failure produces either a read error or a
					// pre-read refusal; it must never store. The deterministic
					// test above owns the error-path assertions; here the point
					// is exercising release paths under concurrency.
					if stored {
						t.Errorf("fill %s: stored despite a scripted read failure", key)
						return
					}
					continue
				}
				if err != nil {
					t.Errorf("fill %s: unexpected error: %v", key, err)
					return
				}
				if stored {
					// Under eviction pressure the entry may already be gone by
					// now — that is legitimate; the deterministic tests above pin
					// lookup semantics. Here RecordHit and Lookup exist to race
					// the eviction and accounting paths.
					if rng.IntN(4) == 0 {
						cache.RecordHit(entry, int64(len(entry.Bytes)))
					}
					if e, ok := cache.Lookup(key); ok && e.Key != key {
						t.Errorf("lookup %s returned entry for %q", key, e.Key)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)

	select {
	case st := <-breach:
		t.Fatalf("cap invariant broken: accounted+reserved = %d over cap %d",
			st.AccountedBytes+st.ReservedBytes, cap)
	default:
	}

	// Zero drift: no reservation survived (every failure path released),
	// and the counters equal a recomputation from the stored entries.
	st := cache.Stats()
	if st.ReservedBytes != 0 {
		t.Errorf("reserved bytes after all fills = %d, want 0 (no leaked reservations)", st.ReservedBytes)
	}
	var (
		actual  int64
		present int64
	)
	for i := 0; i < keys; i++ {
		e, ok := cache.Lookup(fmt.Sprintf("pool/%d.deb", i))
		if !ok {
			continue
		}
		present++
		actual += accountedBytes(e.Key, int64(len(e.Bytes)))
	}
	if actual != st.AccountedBytes {
		t.Errorf("accounted drift: recomputed %d from stored entries, counters say %d", actual, st.AccountedBytes)
	}
	if present != st.Entries {
		t.Errorf("entry count drift: recomputed %d present entries, counters say %d", present, st.Entries)
	}
	if st.AccountedBytes > cap {
		t.Errorf("accounted bytes = %d exceeds the cap %d", st.AccountedBytes, cap)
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

func TestFillAlwaysStoresWhatAdmissionRejects(t *testing.T) {
	// `cache: always` (ticket 07) waives the retention admission test:
	// a first-access candidate that loses the W-TinyLFU test against
	// the current victim — normally streamed BYPASS — is stored under
	// FillAlways. The hard cap still binds: the entry fits, so it
	// lands, and the sketch still records the access.
	c := newCache(t, 11_000, 1)

	// Fill the shard so new candidates face victims and the admission
	// test: three warm entries hold 9783 accounted bytes, so a fresh
	// 3000-byte candidate cannot fit without evicting (held+need >
	// quota) and must beat a victim's sketch estimate — and a one-hit
	// candidate does not.
	for i := 0; i < 3; i++ {
		key := fmt.Sprintf("warm%d", i)
		if _, stored, err := c.Fill(key, newFakeFile(strings.Repeat("w", 3000))); err != nil || !stored {
			t.Fatalf("warm fill %d: stored=%v err=%v", i, stored, err)
		}
	}

	// A one-hit candidate loses the admission test and streams.
	if _, stored, err := c.Fill("onehit", newFakeFile(strings.Repeat("x", 3000))); err != nil {
		t.Fatalf("Fill: %v", err)
	} else if stored {
		t.Fatal("one-hit Fill stored, want the admission test to reject it")
	}

	// A forced candidate the admission test would reject is stored
	// anyway: the verdict is waived and the entry (small enough to fit
	// without evicting anyone) lands.
	entry, stored, err := c.FillAlways("always.bin", newFakeFile(strings.Repeat("x", 500)))
	if err != nil {
		t.Fatalf("FillAlways: %v", err)
	}
	if !stored {
		t.Fatal("FillAlways not stored, want the forced admission to hold")
	}
	if got, ok := c.Lookup("always.bin"); !ok || got != entry {
		t.Fatal("Lookup after FillAlways missed the stored entry")
	}
	st := c.Stats()
	if st.Entries != 4 {
		t.Errorf("entries = %d, want 4 (three warm plus the forced one)", st.Entries)
	}
}

func TestFillAlwaysNeverExceedsTheHardCap(t *testing.T) {
	// The hard cap is never overridable (PLAN, two limits): an always
	// file that cannot fit under it is NOT stored — FillAlways reports
	// ErrCapRefused, releases every byte, and the caller streams
	// BYPASS while counting the warn.
	c := newCache(t, 2048, 1) // one shard, one quota: no entry of 3000 bytes fits

	entry, stored, err := c.FillAlways("always.bin", newFakeFile(strings.Repeat("x", 3000)))
	if entry != nil || stored {
		t.Fatalf("FillAlways stored=%v entry=%v, want no entry", stored, entry != nil)
	}
	if !errors.Is(err, domain.ErrCapRefused) {
		t.Fatalf("FillAlways err = %v, want ErrCapRefused", err)
	}
	st := c.Stats()
	if st.Entries != 0 || st.AccountedBytes != 0 || st.ReservedBytes != 0 {
		t.Errorf("cache after the refusal: entries=%d accounted=%d reserved=%d, want all 0",
			st.Entries, st.AccountedBytes, st.ReservedBytes)
	}

	// The shard still serves afterwards: a fitting forced fill lands.
	if _, stored, err := c.FillAlways("small.bin", newFakeFile("small")); err != nil || !stored {
		t.Fatalf("FillAlways after the refusal: stored=%v err=%v", stored, err)
	}
}

func TestFillAlwaysReleasesReservationOnReadError(t *testing.T) {
	// Forced fills keep the reserve-before-read protocol (ADR-0002):
	// a failed read releases the reservation and nothing is stored.
	c := newCache(t, 10_000, 1)
	f := newFakeFile(strings.Repeat("x", 3000))
	f.errAt = 100 // the read fails partway

	_, stored, err := c.FillAlways("always.bin", f)
	if stored || err == nil {
		t.Fatalf("FillAlways stored=%v err=%v, want a failed fill with its error", stored, err)
	}
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("FillAlways err = %v, want the read failure", err)
	}
	st := c.Stats()
	if st.Entries != 0 || st.ReservedBytes != 0 {
		t.Errorf("cache after the failed forced fill: entries=%d reserved=%d, want 0/0",
			st.Entries, st.ReservedBytes)
	}
}

func TestFillAlwaysDropsEntryWhenFileGrewMidRead(t *testing.T) {
	// A forced fill of a file that grew mid-read is dropped like any
	// other: entries must describe bytes that are the file's.
	c := newCache(t, 10_000, 1)
	f := newFakeFile(strings.Repeat("x", 100))
	f.size = 50 // stat saw 50 bytes; the file grew: the read probes and finds more

	_, stored, err := c.FillAlways("always.bin", f)
	if stored || err != nil {
		t.Fatalf("FillAlways stored=%v err=%v, want a silent drop", stored, err)
	}
	st := c.Stats()
	if st.Entries != 0 || st.ReservedBytes != 0 || st.AccountedBytes != 0 {
		t.Errorf("cache after the grown read: entries=%d reserved=%d accounted=%d, want all 0",
			st.Entries, st.ReservedBytes, st.AccountedBytes)
	}
}

func TestRecordRuleDecisionAccumulatesPerKind(t *testing.T) {
	// The rule-decision counters (ticket 07) accumulate per kind for
	// the metrics slice (09): never-bypasses, forced admissions,
	// forced fills, and the hard-cap refusals of `cache: always`.
	c := newCache(t, 10_000, 1)

	c.RecordRuleDecision(domain.RuleNeverBypass)
	c.RecordRuleDecision(domain.RuleNeverBypass)
	c.RecordRuleDecision(domain.RuleForcedAdmission)
	c.RecordRuleDecision(domain.RuleForcedFill)
	c.RecordRuleDecision(domain.RuleForcedFill)
	c.RecordRuleDecision(domain.RuleForcedFill)
	c.RecordRuleDecision(domain.RuleAlwaysCapRefusal)

	st := c.Stats()
	if st.RuleNeverBypasses != 2 {
		t.Errorf("never-bypasses = %d, want 2", st.RuleNeverBypasses)
	}
	if st.RuleForcedAdmissions != 1 {
		t.Errorf("forced admissions = %d, want 1", st.RuleForcedAdmissions)
	}
	if st.RuleForcedFills != 3 {
		t.Errorf("forced fills = %d, want 3", st.RuleForcedFills)
	}
	if st.RuleAlwaysCapRefusals != 1 {
		t.Errorf("always cap refusals = %d, want 1", st.RuleAlwaysCapRefusals)
	}
}
