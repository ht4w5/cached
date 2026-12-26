package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/entrylist"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/rules"
)

type entryListFixture struct {
	files *FileServer
	cache *memorycache.Cache
	store *entrylist.Store
	path  string
	log   *bytes.Buffer
	root  string
}

func newEntryListFixture(t *testing.T, repoFiles map[string]string, dirs []string, ruleSpecs []domain.Rule, maxEntrySize int64) *entryListFixture {
	t.Helper()
	root := t.TempDir()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range repoFiles {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origin, err := fsorigin.New(root)
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	cache, err := memorycache.New(memorycache.Options{Cap: 1 << 20, Shards: 1})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	ruleSet, err := rules.Compile(ruleSpecs)
	if err != nil {
		t.Fatalf("rules.Compile: %v", err)
	}
	files := NewFileServerWithAutoIndex(origin, cache, maxEntrySize, 1<<20, 0, ruleSet, domain.IndexOff)
	t.Cleanup(files.Shutdown)
	path := filepath.Join(t.TempDir(), "entries.jsonl")
	var logBuf bytes.Buffer
	return &entryListFixture{
		files: files, cache: cache, store: entrylist.New(path), path: path, log: &logBuf, root: root,
	}
}

func (f *entryListFixture) logger() zerolog.Logger {
	return zerolog.New(f.log)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestEntryListPrefillsPersistedOrderAndSavesFinal(t *testing.T) {
	f := newEntryListFixture(t, map[string]string{
		"a.txt": "alpha",
		"b.txt": "bravo",
	}, nil, nil, 1<<20)
	if err := f.store.Save([]string{"b.txt", "a.txt"}); err != nil {
		t.Fatal(err)
	}
	el := NewEntryList(f.files, f.store, EntryListOptions{}, f.logger())
	stop := el.Start(context.Background())
	waitFor(t, "prefill completion", func() bool { return el.prefillDone.Load() })
	stop()

	// Snapshot before Lookup touches the retention order.
	if err := el.SaveFinal(); err != nil {
		t.Fatalf("SaveFinal: %v", err)
	}
	saved, err := f.store.Load()
	if err != nil {
		t.Fatalf("Load after SaveFinal: %v", err)
	}
	if want := []string{"b.txt", "a.txt"}; !reflect.DeepEqual(saved, want) {
		t.Errorf("saved keys = %q, want %q (eviction-priority order)", saved, want)
	}

	for key, want := range map[string]string{"a.txt": "alpha", "b.txt": "bravo"} {
		entry, ok := f.cache.Lookup(key)
		if !ok {
			t.Errorf("Lookup %s: miss, want prefilled entry", key)
			continue
		}
		if string(entry.Bytes) != want {
			t.Errorf("%s bytes = %q, want %q", key, entry.Bytes, want)
		}
	}
	st := f.cache.Stats()
	if !(!st.PrefillActive && st.PrefillTotal == 2 && st.PrefillRemaining == 0 &&
		st.PrefillLoaded == 2 && st.PrefillBytes == int64(len("alpha")+len("bravo")) &&
		st.PrefillSkipped == 0 && st.PrefillFailed == 0 && st.EntryListSaveErrors == 0) {
		t.Errorf("prefill stats = %+v, want active=false total=2 remaining=0 loaded=2 bytes=10 skipped=0 failed=0", st)
	}
	if st.SyncFills != 0 || st.AsyncFills != 0 || st.Hits != 0 || st.Misses != 0 {
		t.Errorf("prefill moved serving counters: sync=%d async=%d hits=%d misses=%d, want all 0",
			st.SyncFills, st.AsyncFills, st.Hits, st.Misses)
	}

	out := f.log.String()
	for _, want := range []string{
		"entry list loaded", `"entries":2`,
		"prefill started", `"total_entries":2`,
		"prefill finished", `"loaded":2`, `"skipped":0`, `"failed":0`, `"remaining":0`,
		"entry list saved", `"save":"final"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q: %s", want, out)
		}
	}
}

func TestEntryListPrefillRespectsRulesCutoffAndOriginChecks(t *testing.T) {
	const big = 2000
	f := newEntryListFixture(t, map[string]string{
		"a.txt":          "small",
		"never.bin":      "never cached",
		"big.bin":        strings.Repeat("x", big),
		"always-big.bin": strings.Repeat("y", big),
	}, []string{"subdir"}, []domain.Rule{
		{Match: domain.MatchSpec{PathExact: "/never.bin"}, Aspects: domain.Aspects{Cache: domain.CacheNever}},
		{Match: domain.MatchSpec{PathExact: "/always-big.bin"}, Aspects: domain.Aspects{Cache: domain.CacheAlways}},
	}, 1000)
	keys := []string{
		"a.txt", "never.bin", "big.bin", "always-big.bin",
		"missing.txt", "subdir", domain.ListingKey("subdir"),
	}
	if err := f.store.Save(keys); err != nil {
		t.Fatal(err)
	}
	el := NewEntryList(f.files, f.store, EntryListOptions{}, f.logger())
	stop := el.Start(context.Background())
	waitFor(t, "prefill completion", func() bool { return el.prefillDone.Load() })
	stop()

	for _, key := range []string{"a.txt", "always-big.bin"} {
		if _, ok := f.cache.Lookup(key); !ok {
			t.Errorf("Lookup %s: miss, want prefilled", key)
		}
	}
	for _, key := range []string{"never.bin", "big.bin", "missing.txt", "subdir", domain.ListingKey("subdir")} {
		if _, ok := f.cache.Lookup(key); ok {
			t.Errorf("Lookup %s: hit, want skipped", key)
		}
	}
	st := f.cache.Stats()
	if st.PrefillTotal != int64(len(keys)) || st.PrefillRemaining != 0 ||
		st.PrefillLoaded != 2 || st.PrefillSkipped != 5 || st.PrefillFailed != 0 ||
		st.PrefillBytes != int64(len("small")+big) {
		t.Errorf("prefill stats = %+v, want total=%d remaining=0 loaded=2 skipped=5 failed=0 bytes=%d",
			st, len(keys), len("small")+big)
	}
}

type failOpenSource struct {
	domain.FileSource
	failKey string
}

func (s *failOpenSource) Open(name string) (domain.File, error) {
	if name == s.failKey {
		return nil, errors.New("synthetic open failure")
	}
	return s.FileSource.Open(name)
}

func TestEntryListCountsOriginOpenFailure(t *testing.T) {
	f := newEntryListFixture(t, map[string]string{
		"a.txt": "alpha",
		"b.txt": "bravo",
	}, nil, nil, 1<<20)
	f.files.src = &failOpenSource{FileSource: f.files.src, failKey: "a.txt"}
	if err := f.store.Save([]string{"a.txt", "b.txt"}); err != nil {
		t.Fatal(err)
	}
	el := NewEntryList(f.files, f.store, EntryListOptions{}, f.logger())
	stop := el.Start(context.Background())
	waitFor(t, "prefill completion", func() bool { return el.prefillDone.Load() })
	stop()

	st := f.cache.Stats()
	if st.PrefillTotal != 2 || st.PrefillLoaded != 1 || st.PrefillFailed != 1 || st.PrefillSkipped != 0 || st.PrefillRemaining != 0 {
		t.Errorf("prefill stats = %+v, want total=2 loaded=1 failed=1 skipped=0 remaining=0", st)
	}
	if _, ok := f.cache.Lookup("b.txt"); !ok {
		t.Error("b.txt not prefilled after a.txt failed")
	}
	if out := f.log.String(); !strings.Contains(out, "prefill finished") || !strings.Contains(out, `"failed":1`) {
		t.Errorf("log missing failure summary: %s", out)
	}
}

func TestEntryListRateLimitPacesPrefillReads(t *testing.T) {
	// One 400-byte origin file at 4000 bytes/sec must take ~100ms on the
	// paced read path; unpaced rate 0 returns without sleeping.
	content := strings.Repeat("x", 400)
	f := newEntryListFixture(t, map[string]string{"slow.bin": content}, nil, nil, 1<<20)
	if err := f.store.Save([]string{"slow.bin"}); err != nil {
		t.Fatal(err)
	}
	el := NewEntryList(f.files, f.store, EntryListOptions{PrefillBytesPerSec: 4000}, f.logger())
	start := time.Now()
	stop := el.Start(context.Background())
	waitFor(t, "paced prefill completion", func() bool { return el.prefillDone.Load() })
	stop()
	elapsed := time.Since(start)
	if !raceEnabled && elapsed < 70*time.Millisecond {
		t.Errorf("paced prefill took %v, want >= 70ms for 400 bytes at 4000 B/s", elapsed)
	}
	if st := f.cache.Stats(); st.PrefillLoaded != 1 || st.PrefillFailed != 0 {
		t.Errorf("paced prefill stats = %+v, want loaded=1 failed=0", st)
	}

	// Rate 0 bypasses the pacing wrapper's sleep.
	pf := &pacedPrefillFile{File: &staticFile{data: []byte(content)}, ctx: context.Background(), bytesPerSec: 0}
	start = time.Now()
	buf := make([]byte, len(content))
	if _, err := pf.Read(buf); err != nil {
		t.Fatalf("unpaced Read: %v", err)
	}
	if elapsed := time.Since(start); !raceEnabled && elapsed > 50*time.Millisecond {
		t.Errorf("unpaced Read took %v, want immediate", elapsed)
	}
}

type staticFile struct{ data []byte }

func (f *staticFile) Read(p []byte) (int, error) {
	if len(f.data) == 0 {
		return 0, errEOF
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}
func (f *staticFile) Seek(offset int64, whence int) (int64, error) { return 0, nil }
func (f *staticFile) Close() error                                 { return nil }
func (f *staticFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: int64(len(f.data))}, nil
}

var errEOF = errors.New("EOF")

func TestEntryListCancellationStopsPacedPrefillAndPreservesList(t *testing.T) {
	// A huge paced file keeps prefill in its first read sleep until
	// canceled: stop returns promptly, the observation shows remaining
	// work, and the final save refuses to overwrite the old list.
	content := strings.Repeat("x", 10_000)
	f := newEntryListFixture(t, map[string]string{"slow.bin": content}, nil, nil, 1<<20)
	oldKeys := []string{"slow.bin"}
	if err := f.store.Save(oldKeys); err != nil {
		t.Fatal(err)
	}
	el := NewEntryList(f.files, f.store, EntryListOptions{
		PrefillBytesPerSec: 1000, // 10s for this file
	}, f.logger())
	stop := el.Start(context.Background())
	waitFor(t, "prefill active", func() bool { return f.cache.Stats().PrefillActive })

	start := time.Now()
	stop()
	if elapsed := time.Since(start); !raceEnabled && elapsed > 1*time.Second {
		t.Errorf("stop took %v, want cancellation of the in-flight read quickly", elapsed)
	}
	st := f.cache.Stats()
	if st.PrefillActive || st.PrefillTotal != 1 || st.PrefillRemaining != 1 ||
		st.PrefillLoaded != 0 || st.PrefillFailed != 0 || st.PrefillBytes != 0 {
		t.Errorf("canceled prefill stats = %+v, want active=false total=1 remaining=1 loaded=0 failed=0 bytes=0", st)
	}
	if err := el.SaveFinal(); err != nil {
		t.Fatalf("SaveFinal after cancel: %v", err)
	}
	got, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, oldKeys) {
		t.Errorf("persisted list after canceled prefill = %q, want old list %q preserved", got, oldKeys)
	}
	out := f.log.String()
	if !strings.Contains(out, "prefill interrupted") || !strings.Contains(out, `"remaining":1`) {
		t.Errorf("log missing interrupted summary: %s", out)
	}
	if !strings.Contains(out, "entry list save skipped: prefill incomplete") {
		t.Errorf("log missing save-skip message: %s", out)
	}
}

func TestEntryListPeriodicSnapshotSavesCompletedPrefill(t *testing.T) {
	f := newEntryListFixture(t, map[string]string{"late.txt": "late bytes"}, nil, nil, 1<<20)
	el := NewEntryList(f.files, f.store, EntryListOptions{Interval: 20 * time.Millisecond}, f.logger())
	stop := el.Start(context.Background())
	waitFor(t, "empty prefill completion", func() bool { return el.prefillDone.Load() })

	// Populate the cache after startup; the periodic ticker should
	// snapshot it without a restart.
	originFile, err := f.files.src.Open("late.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, stored, err := f.cache.Fill("late.txt", originFile); err != nil || !stored {
		originFile.Close()
		t.Fatalf("Fill late.txt: stored=%t err=%v", stored, err)
	}
	originFile.Close()
	waitFor(t, "periodic snapshot", func() bool {
		keys, err := f.store.Load()
		return err == nil && reflect.DeepEqual(keys, []string{"late.txt"})
	})
	stop()
	if st := f.cache.Stats(); st.EntryListSaveErrors != 0 {
		t.Errorf("entry list save errors = %d, want 0", st.EntryListSaveErrors)
	}
}

func TestEntryListUnreadableListPreservesFileAndDisablesSaves(t *testing.T) {
	f := newEntryListFixture(t, map[string]string{"a.txt": "alpha"}, nil, nil, 1<<20)
	if err := os.WriteFile(f.path, []byte("not-json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	el := NewEntryList(f.files, f.store, EntryListOptions{Interval: time.Millisecond}, f.logger())
	// A load failure returns immediately (no prefill/ticker runs), so
	// drive the pass directly and then verify the final save is skipped.
	el.run(context.Background())
	if !el.loadFailed.Load() || el.PrefillDone() {
		t.Errorf("unreadable load state = loadFailed %t prefillDone %t, want true/false",
			el.loadFailed.Load(), el.PrefillDone())
	}
	if err := el.SaveFinal(); err != nil {
		t.Fatalf("SaveFinal on unreadable list: %v", err)
	}
	got, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "not-json\n" {
		t.Errorf("unreadable list file = %q, want original bytes preserved (no save)", got)
	}
	if st := f.cache.Stats(); st.PrefillTotal != 0 || st.EntryListSaveErrors != 0 {
		t.Errorf("unreadable pass stats = %+v, want no prefill or save-error counters", st)
	}
	out := f.log.String()
	for _, want := range []string{
		"entry list unreadable; starting cold (entry-list saves disabled until the file is fixed or removed)",
		"entry list save skipped: entry list unreadable",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q: %s", want, out)
		}
	}
}

// saveFailStore loads as a clean cold start but every snapshot save
// fails, so the final-save error path is deterministic even as root.
type saveFailStore struct {
	path string
}

func (s *saveFailStore) Path() string            { return s.path }
func (s *saveFailStore) Load() ([]string, error) { return nil, domain.ErrEntryListNotFound }
func (s *saveFailStore) Save([]string) error     { return errors.New("synthetic disk full") }

func TestEntryListSaveFailureCountsAndLogs(t *testing.T) {
	f := newEntryListFixture(t, map[string]string{"a.txt": "alpha"}, nil, nil, 1<<20)
	badPath := filepath.Join(t.TempDir(), "entries.jsonl")
	el := NewEntryList(f.files, &saveFailStore{path: badPath}, EntryListOptions{}, f.logger())
	stop := el.Start(context.Background())
	waitFor(t, "empty prefill completion", func() bool { return el.prefillDone.Load() })
	stop()
	if err := el.SaveFinal(); err == nil {
		t.Fatal("SaveFinal succeeded, want save error")
	}
	if st := f.cache.Stats(); st.EntryListSaveErrors != 1 {
		t.Errorf("entry list save errors = %d, want 1", st.EntryListSaveErrors)
	}
	out := f.log.String()
	if !strings.Contains(out, "entry list save failed") || !strings.Contains(out, badPath) {
		t.Errorf("log missing save failure with path: %s", out)
	}
}
