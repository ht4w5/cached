package memorycache_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

func TestPrefillStoresWithoutServingCounters(t *testing.T) {
	// Prefill loads an entry through the reserve-before-read pipeline
	// but is not user traffic: it stores bytes/metadata, leaves the
	// sketch/admission gate alone, and does not move any serving,
	// fill-mode, rule-decision, gate, or reservation-refusal counter.
	const (
		key     = "dists/Release"
		content = "mirror metadata loaded by prefill after restart"
	)
	cache := newCache(t, 1<<20, 1)
	f := newFakeFile(content)

	entry, stored, err := cache.Prefill(key, f)
	if err != nil {
		t.Fatalf("Prefill: %v", err)
	}
	if !stored {
		t.Fatal("Prefill stored = false, want true")
	}
	if entry == nil {
		t.Fatal("Prefill entry = nil")
	}
	if !bytes.Equal(entry.Bytes, []byte(content)) {
		t.Errorf("entry bytes = %q, want origin content", entry.Bytes)
	}
	if entry.Key != key || entry.Size != int64(len(content)) {
		t.Errorf("entry identity = (%q, %d), want (%q, %d)", entry.Key, entry.Size, key, len(content))
	}
	if entry.ModTime != modTime {
		t.Errorf("entry modtime = %v, want %v", entry.ModTime, modTime)
	}
	if entry.ETag != wantETag(int64(len(content))) {
		t.Errorf("entry etag = %q, want %q", entry.ETag, wantETag(int64(len(content))))
	}
	if got, ok := cache.Lookup(key); !ok || got != entry {
		t.Fatalf("Lookup after Prefill = (%v, %t), want the stored entry", got, ok)
	}
	// Prefill leaves the caller's handle open like Fill does.
	if f.closed.Load() != 0 {
		t.Errorf("Prefill closed the caller's file handle")
	}

	st := cache.Stats()
	if st.Entries != 1 || st.AccountedBytes != accountedBytes(key, int64(len(content))) {
		t.Errorf("entries/accounted = %d/%d, want 1/%d",
			st.Entries, st.AccountedBytes, accountedBytes(key, int64(len(content))))
	}
	if st.ReservedBytes != 0 || st.Evictions != 0 {
		t.Errorf("reserved/evictions = %d/%d, want 0/0", st.ReservedBytes, st.Evictions)
	}
	if st.Hits+st.Misses+st.Bypasses+st.Stales != 0 {
		t.Errorf("serving decisions moved by Prefill: %+v", st)
	}
	if st.SyncFills+st.AsyncFills != 0 {
		t.Errorf("fill counters moved by Prefill: sync=%d async=%d, want 0/0", st.SyncFills, st.AsyncFills)
	}
	if st.RuleNeverBypasses+st.RuleForcedAdmissions+st.RuleForcedFills+st.RuleAlwaysCapRefusals != 0 {
		t.Errorf("rule-decision counters moved by Prefill: %+v", st)
	}
	if st.AdmissionGated != 0 || st.ReservationRefusals != 0 {
		t.Errorf("gate/reservation counters moved by Prefill: gated=%d refused=%d, want 0/0",
			st.AdmissionGated, st.ReservationRefusals)
	}
}

func TestPrefillSkipsExistingKeyWithoutReading(t *testing.T) {
	// A key already stored — typically filled by a request that raced
	// startup — is left untouched; the prefiller's handle is not read.
	const key = "pool/main/a/app.deb"
	cache := newCache(t, 1<<20, 1)
	original := "original bytes"
	if _, stored, err := cache.Prefill(key, newFakeFile(original)); err != nil || !stored {
		t.Fatalf("initial Prefill: stored=%t err=%v", stored, err)
	}

	replacement := newFakeFile("different bytes")
	entry, stored, err := cache.Prefill(key, replacement)
	if err != nil {
		t.Fatalf("second Prefill: %v", err)
	}
	if stored || entry != nil {
		t.Fatalf("second Prefill = (%v, %t, %v), want (nil, false, nil)", entry, stored, err)
	}
	if replacement.off != 0 {
		t.Errorf("second Prefill read %d bytes of the origin handle, want 0", replacement.off)
	}
	got, ok := cache.Lookup(key)
	if !ok || !bytes.Equal(got.Bytes, []byte(original)) {
		t.Fatalf("stored entry after second Prefill = (%v, %t), want original bytes", got, ok)
	}
	if st := cache.Stats(); st.Entries != 1 {
		t.Errorf("entries = %d, want 1", st.Entries)
	}
}

func TestPrefillHonorsCapAndBudgetWithoutServingRefusalCounters(t *testing.T) {
	// The hard cap and reservation-budget safety net still bind on
	// prefill, but a refusal is a silent not-stored result that does not
	// increment the serving reservation-refusal counter.
	cache := newCache(t, 1000, 1)
	entry, stored, err := cache.Prefill("too-big.bin", newFakeFile(strings.Repeat("x", 2000)))
	if err != nil || stored || entry != nil {
		t.Fatalf("over-quota Prefill = (%v, %t, %v), want (nil, false, nil)", entry, stored, err)
	}
	if st := cache.Stats(); st.Entries != 0 || st.ReservedBytes != 0 || st.AccountedBytes != 0 {
		t.Errorf("cache after cap-refused prefill: entries=%d reserved=%d accounted=%d, want 0/0/0",
			st.Entries, st.ReservedBytes, st.AccountedBytes)
	}

	// A tiny reservation budget refuses before evicting anything.
	capped, err := memorycache.New(memorycache.Options{
		Cap:              10_000,
		Shards:           1,
		MaxReservedRatio: 0.01, // floor(10000 * .01) = 100 bytes
	})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	_, stored, err = capped.Prefill("budget.bin", newFakeFile(strings.Repeat("x", 500)))
	if err != nil || stored {
		t.Fatalf("budget-refused Prefill: stored=%t err=%v, want not stored without error", stored, err)
	}
	if st := capped.Stats(); st.ReservationRefusals != 0 || st.Entries != 0 {
		t.Errorf("budget-refused prefill: reservation_refusals=%d entries=%d, want 0/0",
			st.ReservationRefusals, st.Entries)
	}
}

func TestEntryListKeysOrdersByEvictionPriorityAndOmitsListings(t *testing.T) {
	// Plain fills land in the window newest-first; the eviction-order
	// snapshot walks the window tail→front (least valuable first).
	// A hit moves the entry to the front, and synthetic listing keys
	// never appear in the persisted precedence.
	cache := newCache(t, 1<<20, 1)
	for _, key := range []string{"a", "b", "c"} {
		if _, stored, err := cache.Fill(key, newFakeFile("value")); err != nil || !stored {
			t.Fatalf("Fill %s: stored=%t err=%v", key, stored, err)
		}
	}
	if _, stored, err := cache.Fill(domain.ListingKey("dists/"), newFakeFile("<html>")); err != nil || !stored {
		t.Fatalf("Fill listing: stored=%t err=%v", stored, err)
	}
	if got, want := cache.EntryListKeys(), []string{"a", "b", "c"}; !equalStrings(got, want) {
		t.Fatalf("EntryListKeys = %v, want %v (oldest first, listing omitted)", got, want)
	}

	if _, ok := cache.Lookup("a"); !ok {
		t.Fatal("Lookup a: miss, want hit")
	}
	if got, want := cache.EntryListKeys(), []string{"b", "c", "a"}; !equalStrings(got, want) {
		t.Fatalf("EntryListKeys after touching a = %v, want %v", got, want)
	}
}

func TestPrefillKeepsPriorityUnderSmallerCap(t *testing.T) {
	// The persisted order is least valuable first; replaying it into a
	// smaller cache keeps the entries that were more valuable (inserted
	// last survive when the cap forces evictions).
	const valueLen = 100
	entrySize := int64(1 + valueLen + domain.EntryOverhead) // one-char keys
	source := newCache(t, 1<<20, 1)
	for _, key := range []string{"a", "b", "c"} {
		if _, stored, err := source.Fill(key, newFakeFile(strings.Repeat("x", valueLen))); err != nil || !stored {
			t.Fatalf("Fill %s: stored=%t err=%v", key, stored, err)
		}
	}
	keys := source.EntryListKeys()
	if want := []string{"a", "b", "c"}; !equalStrings(keys, want) {
		t.Fatalf("source EntryListKeys = %v, want %v", keys, want)
	}

	prefilled := newCache(t, 2*entrySize, 1) // exactly two entries fit
	for _, key := range keys {
		if _, stored, err := prefilled.Prefill(key, newFakeFile(strings.Repeat("x", valueLen))); err != nil || !stored {
			t.Fatalf("Prefill %s into smaller cache: stored=%t err=%v", key, stored, err)
		}
	}
	if got, want := prefilled.EntryListKeys(), []string{"b", "c"}; !equalStrings(got, want) {
		t.Fatalf("prefilled EntryListKeys = %v, want %v (highest priority survives)", got, want)
	}
	if st := prefilled.Stats(); st.Entries != 2 || st.AccountedBytes != 2*entrySize {
		t.Errorf("prefilled entries/accounted = %d/%d, want 2/%d", st.Entries, st.AccountedBytes, 2*entrySize)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestPrefillObservationRecordMethods(t *testing.T) {
	// Dedicated prefill fields are a process-lifetime view of one pass:
	// active/total/remaining track progress, results accumulate per
	// outcome and floor remaining at zero, stopping leaves remaining
	// intact for interrupted passes, and save errors have their own
	// counter. None of it moves serving counters.
	c := newCache(t, 1<<20, 1)
	st := c.Stats()
	if st.PrefillActive || st.PrefillTotal != 0 || st.PrefillRemaining != 0 ||
		st.PrefillLoaded != 0 || st.PrefillBytes != 0 || st.PrefillSkipped != 0 ||
		st.PrefillFailed != 0 || st.EntryListSaveErrors != 0 {
		t.Fatalf("initial prefill stats = %+v, want all zero/inactive", st)
	}

	c.RecordPrefillStart(3)
	c.RecordPrefillResult(domain.PrefillLoadedResult, 100)
	c.RecordPrefillResult(domain.PrefillSkippedResult, 0)
	c.RecordPrefillStop()
	st = c.Stats()
	if st.PrefillActive || st.PrefillTotal != 3 || st.PrefillRemaining != 1 ||
		st.PrefillLoaded != 1 || st.PrefillBytes != 100 || st.PrefillSkipped != 1 || st.PrefillFailed != 0 {
		t.Errorf("interrupted stats = %+v, want active=false total=3 remaining=1 loaded=1 bytes=100 skipped=1 failed=0", st)
	}

	c.RecordPrefillStart(1)
	c.RecordPrefillResult(domain.PrefillFailedResult, 0)
	c.RecordPrefillResult(domain.PrefillSkippedResult, 0) // remaining already zero: floors at zero
	c.RecordPrefillStop()
	c.RecordEntryListSaveError()
	c.RecordEntryListSaveError()
	st = c.Stats()
	if st.PrefillActive || st.PrefillTotal != 1 || st.PrefillRemaining != 0 ||
		st.PrefillLoaded != 1 || st.PrefillBytes != 100 || st.PrefillSkipped != 2 || st.PrefillFailed != 1 ||
		st.EntryListSaveErrors != 2 {
		t.Errorf("second pass stats = %+v, want active=false total=1 remaining=0 loaded=1 bytes=100 skipped=2 failed=1 save_errors=2", st)
	}
	if st.SyncFills+st.AsyncFills+st.Hits+st.Misses+st.Bypasses+st.Stales != 0 {
		t.Errorf("prefill observation moved serving counters: %+v", st)
	}
}

type probeErrorFile struct {
	content []byte
	read    bool
}

func (f *probeErrorFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: int64(len(f.content)), ModTime: modTime}, nil
}

func (f *probeErrorFile) Read(p []byte) (int, error) {
	if !f.read {
		f.read = true
		return copy(p, f.content), nil
	}
	return 0, errors.New("probe read failed")
}

func (f *probeErrorFile) Seek(int64, int) (int64, error) { return 0, nil }
func (f *probeErrorFile) Close() error                   { return nil }

func TestProbeReadErrorReleasesReservation(t *testing.T) {
	// A non-EOF error from the one-byte growth probe (including a
	// canceled prefill read) fails the fill and releases its reservation
	// instead of committing bytes after the probe failed.
	for name, fill := range map[string]func(*memorycache.Cache, domain.File) (*domain.Entry, bool, error){
		"Fill": func(c *memorycache.Cache, f domain.File) (*domain.Entry, bool, error) { return c.Fill("probe.bin", f) },
		"Prefill": func(c *memorycache.Cache, f domain.File) (*domain.Entry, bool, error) {
			return c.Prefill("probe.bin", f)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCache(t, 1<<20, 1)
			entry, stored, err := fill(c, &probeErrorFile{content: []byte("data")})
			if err == nil || stored || entry != nil {
				t.Fatalf("%s: entry=%v stored=%t err=%v, want a probe error and no entry", name, entry, stored, err)
			}
			if !strings.Contains(err.Error(), "probe read failed") {
				t.Errorf("%s error = %v, want the probe error", name, err)
			}
			st := c.Stats()
			if st.Entries != 0 || st.ReservedBytes != 0 || st.AccountedBytes != 0 {
				t.Errorf("%s after probe error: entries=%d reserved=%d accounted=%d, want all 0",
					name, st.Entries, st.ReservedBytes, st.AccountedBytes)
			}
		})
	}
}
