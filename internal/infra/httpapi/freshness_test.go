// Freshness tests (ticket 05) at the pre-agreed HTTP boundary: the real
// handler over a temp fixture repo the test mutates between requests,
// with a counting FileSource separating origin reads (opens) from
// revalidation checks (stats). Repo mirrors mutate files in place, so
// a hit must never trust the entry without confirming it against the
// origin — and a changed origin must never serve old bytes.
package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// newFreshnessServer starts the real handler over a fixture repository
// the test owns, so it can mutate files between requests. The origin is
// wrapped in a counting source; revalidateTTL is the freshness window
// (0 = revalidate every hit, the default). syncFillMax sits at the
// admission cutoff, keeping every fixture refill in sync territory —
// a revalidation mismatch refills and answers STALE from RAM.
func newFreshnessServer(t *testing.T, revalidateTTL time.Duration) (*httptest.Server, *countingSource, *memorycache.Cache, string) {
	t.Helper()
	root := newFixtureRepo(t)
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
	files := app.NewFileServer(src, cache, 1<<30, 1<<30, revalidateTTL, nil)
	srv := httptest.NewServer(NewHandler(files))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { drainLoaders(files) })
	return srv, src, cache, root
}

// refile replaces one fixture file's content and mtime, standing in
// for a repo sync that mutated the file in place: the new state has a
// different size (deterministic mismatch) and mtime.
func refile(t *testing.T, root, rel, content string, modTime time.Time) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

// get fetches path and returns the response with its body read.
func get(t *testing.T, srv *httptest.Server, path string) (*http.Response, []byte) {
	t.Helper()
	resp, err := srv.Client().Get(srv.URL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("GET %s: read body: %v", path, err)
	}
	return resp, body
}

func TestChangedFileServesStaleFreshBytesThenHit(t *testing.T) {
	// The ticket's headline: a cached file the origin changed under is
	// never served old. The next GET revalidates, finds the mismatch,
	// and answers STALE with the fresh bytes; the GET after that is a
	// HIT of the new fill.
	srv, src, cache, root := newFreshnessServer(t, 0)

	newContent := "freshness: bytes after the sync, of a new length"
	newMod := fileModTime().Add(2 * time.Hour)
	wantStaleETag := fmt.Sprintf(`"%x-%x"`, newMod.Unix(), int64(len(newContent)))

	resp, body := get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("warm-up GET Cached-Status = %q, want MISS", got)
	}
	opensAfterMiss, statsAfterMiss := src.opens.Load(), src.stats.Load()

	refile(t, root, "file.txt", newContent, newMod)

	resp, body = get(t, srv, "/file.txt")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET after change: status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Fatalf("GET after change Cached-Status = %q, want STALE", got)
	}
	if string(body) != newContent {
		t.Error("GET after change served bytes that are not the new origin content")
	}
	if got := resp.Header.Get("ETag"); got != wantStaleETag {
		t.Errorf("STALE ETag = %q, want the new state's %q", got, wantStaleETag)
	}
	if got := resp.Header.Get("Last-Modified"); got != newMod.Format(http.TimeFormat) {
		t.Errorf("STALE Last-Modified = %q, want the new state's %q", got, newMod.Format(http.TimeFormat))
	}
	// The STALE flow: one revalidation stat, then the refill through the
	// normal stat-first fill pipeline (one more stat for the mode
	// decision) and one origin read for the fill — and the old entry is
	// gone (a new entry owns the path; entries are immutable, never
	// mutated in place).
	if got := src.stats.Load(); got != statsAfterMiss+2 {
		t.Errorf("origin stats across STALE = %d, want %d (one revalidation plus the refill's mode stat)", got, statsAfterMiss+2)
	}
	if got := src.opens.Load(); got != opensAfterMiss+1 {
		t.Errorf("origin opens across STALE = %d, want %d (one refill read)", got, opensAfterMiss+1)
	}

	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("GET after STALE Cached-Status = %q, want HIT", got)
	}
	if string(body) != newContent {
		t.Error("GET after STALE served bytes that are not the new origin content")
	}

	st := cache.Stats()
	if st.Hits != 1 || st.Misses != 1 || st.Stales != 1 || st.Bypasses != 0 {
		t.Errorf("decisions hit/miss/bypass/stale = %d/%d/%d/%d, want 1/1/0/1",
			st.Hits, st.Misses, st.Bypasses, st.Stales)
	}
	wantBytes := int64(fileSize) + 2*int64(len(newContent))
	if st.BytesServedFromCache != wantBytes {
		t.Errorf("bytes served from cache = %d, want %d (MISS + STALE + HIT bodies)", st.BytesServedFromCache, wantBytes)
	}
	// Only the new entry remains: the old entry was invalidated and its
	// bytes released, not kept or mutated.
	if st.Entries != 1 {
		t.Errorf("entries = %d, want 1 (only the refilled entry)", st.Entries)
	}
	wantAccounted := int64(len("file.txt")) + int64(len(newContent)) + domain.EntryOverhead
	if st.AccountedBytes != wantAccounted {
		t.Errorf("accounted bytes = %d, want %d (the new entry only)", st.AccountedBytes, wantAccounted)
	}
	if st.Evictions != 0 {
		t.Errorf("evictions = %d, want 0 (an invalidation is not a pressure eviction)", st.Evictions)
	}
}

func TestHitRevalidatesViaStatWithoutOriginRead(t *testing.T) {
	// An unchanged file revalidates through a cheap origin stat only:
	// no file is opened, the bytes come from RAM, and the default 0s
	// window stats the origin on every hit.
	srv, src, _, _ := newFreshnessServer(t, 0)

	resp, _ := get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("warm-up GET Cached-Status = %q, want MISS", got)
	}
	if got := src.stats.Load(); got != 1 {
		t.Fatalf("origin stats after the fill = %d, want 1 (the miss's mode-decision stat; the fill itself stats the open handle)", got)
	}
	opensAfterMiss := src.opens.Load()

	for i := int64(1); i <= 2; i++ {
		resp, body := get(t, srv, "/file.txt")
		if got := resp.Header.Get("Cached-Status"); got != "HIT" {
			t.Fatalf("GET %d Cached-Status = %q, want HIT", i, got)
		}
		if string(body) != fileContent() {
			t.Error("HIT served bytes that differ from the origin content")
		}
		if got := src.opens.Load(); got != opensAfterMiss {
			t.Errorf("GET %d origin opens = %d, want %d (revalidation never reads the origin)", i, got, opensAfterMiss)
		}
		if got := src.stats.Load(); got != 1+i {
			t.Errorf("GET %d origin stats = %d, want %d (every hit revalidates)", i, got, 1+i)
		}
	}
}

func TestRevalidateTTLBatchesStats(t *testing.T) {
	// A positive revalidate_ttl batches the per-hit stats: within the
	// window one entry's last validation (its fill, or a revalidation)
	// is trusted, so hits skip the stat entirely. A change inside the
	// window is therefore invisible until the window expires — a
	// legitimate HIT of the previous fill, the bounded staleness the
	// spec prices into the knob. Once the window expires, the next hit
	// stats, catches the change, and answers STALE with fresh bytes.
	const ttl = 2 * time.Second
	srv, src, _, root := newFreshnessServer(t, ttl)

	resp, _ := get(t, srv, "/file.txt") // MISS; the fill stamps the first validation
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("warm-up GET Cached-Status = %q, want MISS", got)
	}
	if got := src.stats.Load(); got != 1 {
		t.Fatalf("origin stats after the fill = %d, want 1 (the miss's mode-decision stat; the fill itself stats the open handle)", got)
	}

	// Within the window: hits trust the fill's validation.
	for i := int64(1); i <= 2; i++ {
		resp, body := get(t, srv, "/file.txt")
		if got := resp.Header.Get("Cached-Status"); got != "HIT" {
			t.Fatalf("in-window GET %d Cached-Status = %q, want HIT", i, got)
		}
		if string(body) != fileContent() {
			t.Error("in-window HIT served bytes that differ from the origin content")
		}
		if got := src.stats.Load(); got != 1 {
			t.Fatalf("in-window GET %d stat the origin (%d stats), want the window to batch them", i, got)
		}
	}

	// The origin changes mid-window: the window still trusts the
	// previous fill, so this HIT serves its bytes without a stat —
	// bounded staleness is the knob's documented price.
	newContent := "synced while the window was open, with a new length"
	refile(t, root, "file.txt", newContent, fileModTime().Add(3*time.Hour))
	resp, body := get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("in-window GET after the change Cached-Status = %q, want HIT (the window is still trusted)", got)
	}
	if string(body) != fileContent() {
		t.Error("in-window HIT after the change served neither the previous fill's bytes")
	}
	if got := src.stats.Load(); got != 1 {
		t.Fatalf("in-window GET after the change stat the origin (%d stats), want only the miss's stat", got)
	}

	// After the window expires, the next hit revalidates: the mismatch
	// surfaces and the response is STALE with the fresh bytes.
	time.Sleep(ttl + 200*time.Millisecond)
	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Fatalf("post-window GET Cached-Status = %q, want STALE", got)
	}
	if string(body) != newContent {
		t.Error("post-window GET served bytes that are not the new origin content")
	}
	if got := src.stats.Load(); got != 3 {
		t.Errorf("origin stats = %d, want 3 (the miss's stat, the post-window revalidation, and the refill's mode stat)", got)
	}

	// The refill re-arms the window: the next hit batches again.
	resp, body = get(t, srv, "/file.txt")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("GET after STALE Cached-Status = %q, want HIT", got)
	}
	if string(body) != newContent {
		t.Error("GET after STALE served bytes that are not the new origin content")
	}
	if got := src.stats.Load(); got != 3 {
		t.Errorf("origin stats = %d, want 3 (the refill re-armed the window)", got)
	}
}

func TestDeletedCachedFileIs404(t *testing.T) {
	// The origin is the truth: when a cached file vanishes, the entry
	// no longer describes anything servable — the path 404s and the
	// entry is dropped, not served from RAM.
	srv, _, cache, root := newFreshnessServer(t, 0)

	resp, _ := get(t, srv, "/sub/nested.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("warm-up GET Cached-Status = %q, want MISS", got)
	}

	if err := os.Remove(filepath.Join(root, "sub", "nested.txt")); err != nil {
		t.Fatal(err)
	}

	resp, _ = get(t, srv, "/sub/nested.txt")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET after delete: status = %d, want %d", resp.StatusCode, http.StatusNotFound)
	}
	if st := cache.Stats(); st.Entries != 0 {
		t.Errorf("entries after delete = %d, want 0 (the entry was invalidated)", st.Entries)
	}

	resp, _ = get(t, srv, "/sub/nested.txt")
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET after delete (again): status = %d, want %d", resp.StatusCode, http.StatusNotFound)
	}
}
