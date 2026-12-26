package httpapi

import (
	"context"
	"io"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/entrylist"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/rules"
)

type prefillHTTPStack struct {
	srv   *httptest.Server
	src   *countingSource
	cache *memorycache.Cache
	files *app.FileServer
}

// newPrefillHTTPStack composes the real HTTP handler + admin-style metrics
// stack over a fresh cache and origin wrapper, like cmd/cached does
// (minus the admin router itself).
func newPrefillHTTPStack(t *testing.T, root string, ruleSet domain.RuleSet, maxEntrySize int64) *prefillHTTPStack {
	t.Helper()
	origin, err := fsorigin.New(root)
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	src := &countingSource{FileSource: origin}
	cache, err := memorycache.New(memorycache.Options{Cap: 1 << 20, Shards: 32})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	if ruleSet == nil {
		ruleSet = domain.NoRules
	}
	files := app.NewFileServerWithAutoIndex(src, cache, maxEntrySize, 1<<30, 0, ruleSet, domain.IndexOff)
	t.Cleanup(files.Shutdown)
	m := NewMetrics(cache)
	srv := httptest.NewServer(m.Middleware(NewHandler(files)))
	t.Cleanup(srv.Close)
	return &prefillHTTPStack{srv: srv, src: src, cache: cache, files: files}
}

func TestRestartPrefillMakesCachedEntriesHITWithoutOriginRead(t *testing.T) {
	root := newFixtureRepo(t)
	storePath := filepath.Join(t.TempDir(), "entries.jsonl")
	log := zerolog.New(io.Discard)

	// First lifetime: cold start, fill two files through the HTTP handler,
	// then graceful shutdown persists the ordered key list.
	first := newPrefillHTTPStack(t, root, nil, 1<<30)
	el1 := app.NewEntryList(first.files, entrylist.New(storePath), app.EntryListOptions{Path: storePath}, log)
	stop1 := el1.Start(context.Background())
	t.Cleanup(stop1)
	pollUntil(t, 5*time.Second, "first entry list load", el1.PrefillDone)
	for _, p := range []string{"/file.txt", "/sub/nested.txt"} {
		resp, body := adminGet(t, first.srv.URL+p)
		if got := resp.Header.Get("Cached-Status"); got != "MISS" {
			t.Fatalf("first lifetime GET %s Cached-Status = %q, want MISS (body %q)", p, got, body)
		}
	}
	stop1()
	if err := el1.SaveFinal(); err != nil {
		t.Fatalf("SaveFinal on first lifetime: %v", err)
	}
	savedKeys, err := entrylist.New(storePath).Load()
	if err != nil {
		t.Fatalf("Load saved entry list: %v", err)
	}
	seen := map[string]bool{}
	for _, k := range savedKeys {
		seen[k] = true
	}
	for _, want := range []string{"file.txt", "sub/nested.txt"} {
		if !seen[want] {
			t.Errorf("saved entry list = %q, missing %q", savedKeys, want)
		}
	}
	if len(savedKeys) != 2 {
		t.Errorf("saved entry list = %q, want exactly the two cached origin files", savedKeys)
	}

	// Second lifetime: fresh cache over the same origin, prefill from the
	// persisted list in the background, and an HTTP hit serves from RAM
	// without opening the origin file.
	second := newPrefillHTTPStack(t, root, nil, 1<<30)
	el2 := app.NewEntryList(second.files, entrylist.New(storePath), app.EntryListOptions{Path: storePath}, log)
	stop2 := el2.Start(context.Background())
	t.Cleanup(stop2)
	pollUntil(t, 5*time.Second, "restart prefill completion", func() bool {
		st := second.cache.Stats()
		return st.PrefillTotal == int64(len(savedKeys)) &&
			st.PrefillRemaining == 0 && !st.PrefillActive &&
			st.PrefillLoaded == int64(len(savedKeys))
	})
	if err := el2.SaveFinal(); err != nil {
		t.Fatalf("SaveFinal on second lifetime: %v", err)
	}
	// Reset after the completion poll (already done before this) and before
	// the serving request: the hit must not open the origin.
	opensBefore := second.src.opens.Load()
	statsBefore := second.src.stats.Load()
	resp, body := adminGet(t, second.srv.URL+"/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("restart GET /file.txt Cached-Status = %q, want HIT", got)
	}
	if body != fileContent() {
		t.Fatalf("restart GET /file.txt body len = %d, want %d", len(body), len(fileContent()))
	}
	if got := second.src.opens.Load(); got != opensBefore {
		t.Errorf("origin opens during prefilled HIT = %d, want %d (served from RAM)", got, opensBefore)
	}
	if got := second.src.stats.Load(); got <= statsBefore {
		t.Errorf("origin stats during revalidating HIT = %d, want > %d (cheap stat only, no open)", got, statsBefore)
	}
	if st := second.cache.Stats(); st.Hits != 1 || st.PrefillLoaded != int64(len(savedKeys)) {
		t.Errorf("second lifetime stats = hits %d prefill_loaded %d, want 1/%d", st.Hits, st.PrefillLoaded, len(savedKeys))
	}
	stop2()
}

func TestRestartPrefillRespectsCurrentRulesAndCap(t *testing.T) {
	root := newFixtureRepo(t)
	storePath := filepath.Join(t.TempDir(), "entries.jsonl")
	if err := entrylist.New(storePath).Save([]string{"file.txt", "sub/nested.txt", "big.bin"}); err != nil {
		t.Fatal(err)
	}
	ruleSet, err := rules.Compile([]domain.Rule{
		{Match: domain.MatchSpec{PathExact: "/sub/nested.txt"}, Aspects: domain.Aspects{Cache: domain.CacheNever}},
	})
	if err != nil {
		t.Fatalf("rules.Compile: %v", err)
	}
	// file.txt is exactly 1000 bytes (allowed at max_entry_size 1000);
	// big.bin is 256KiB (over the cutoff, no cache: always override);
	// sub/nested.txt is cache: never.
	stack := newPrefillHTTPStack(t, root, ruleSet, 1000)
	el := app.NewEntryList(stack.files, entrylist.New(storePath), app.EntryListOptions{Path: storePath}, zerolog.New(io.Discard))
	stop := el.Start(context.Background())
	t.Cleanup(stop)
	pollUntil(t, 5*time.Second, "rule-filtered prefill completion", func() bool {
		st := stack.cache.Stats()
		return st.PrefillTotal == 3 && st.PrefillRemaining == 0 && !st.PrefillActive &&
			st.PrefillLoaded == 1 && st.PrefillSkipped == 2 && st.PrefillFailed == 0
	})
	if _, ok := stack.cache.Lookup("file.txt"); !ok {
		t.Error("file.txt was not prefilled; want the allowed 1000-byte file stored")
	}
	for _, key := range []string{"sub/nested.txt", "big.bin"} {
		if _, ok := stack.cache.Lookup(key); ok {
			t.Errorf("%s was prefilled despite current rule/cutoff, want skipped", key)
		}
	}

	resp, body := adminGet(t, stack.srv.URL+"/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" || body != fileContent() {
		t.Errorf("GET /file.txt = %q len %d, want HIT of %d", got, len(body), len(fileContent()))
	}
	for _, tc := range []struct {
		path, body string
	}{
		{"/sub/nested.txt", "nested content"},
		{"/big.bin", bigContent()},
	} {
		resp, body := adminGet(t, stack.srv.URL+tc.path)
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Errorf("GET %s Cached-Status = %q, want BYPASS (current policy/cutoff)", tc.path, got)
		}
		if body != tc.body {
			t.Errorf("GET %s body len = %d, want %d", tc.path, len(body), len(tc.body))
		}
	}
	if _, ok := stack.cache.Lookup("sub/nested.txt"); ok {
		t.Error("cache: never path was stored after a request")
	}
	if _, ok := stack.cache.Lookup("big.bin"); ok {
		t.Error("over-cutoff path was stored after a request")
	}
	if st := stack.cache.Stats(); st.Entries != 1 {
		t.Errorf("entries after restart traffic = %d, want 1 (only file.txt)", st.Entries)
	}
	stop()
}
