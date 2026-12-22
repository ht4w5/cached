package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// fixture constants: independent facts the tests assert against.
const (
	fileSize = 1000
	fileMod  = 1_704_163_450 // 2024-01-02T03:04:05Z, set via Chtimes below
	bigSize  = 256 << 10     // above the sync-fill cutoff in the tests
)

func fileModTime() time.Time { return time.Unix(fileMod, 0).UTC() }

func wantETag() string { return fmt.Sprintf(`"%x-%x"`, int64(fileMod), int64(fileSize)) }

func wantLastModified() string { return fileModTime().Format(http.TimeFormat) }

func fileContent() string { return strings.Repeat("0123456789", fileSize/10) }

func bigContent() string { return strings.Repeat("bigfile!", bigSize/8) }

// pollUntil retries cond every millisecond until it holds or the
// deadline passes, failing the test with msg.
func pollUntil(t *testing.T, deadline time.Duration, msg string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(deadline)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("%s (waited %v)", msg, deadline)
		}
		time.Sleep(time.Millisecond)
	}
}

// newFixtureRepo creates a repository tree:
//
//	file.txt            1000 bytes, fixed mtime 2024-01-02T03:04:05Z
//	big.bin             256KiB, above the sync-fill cutoff in tests
//	file.bin            binary content
//	sub/nested.txt      nested file
//	alias -> file.bin    in-root symlink
//	outside -> <tmpdir>  symlink escaping the root
func newFixtureRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("file.txt", fileContent())
	write("big.bin", bigContent())
	write("file.bin", "\x00binary\x1fcontent")
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("sub/nested.txt", "nested content")
	if err := os.Symlink("file.bin", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(root, "file.txt"), fileModTime(), fileModTime()); err != nil {
		t.Fatal(err)
	}
	return root
}

// newTestServer starts an httptest server backed by the real handler over
// a fixture repository. The cache runs with room for every fixture file.
func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv, _, _ := newCachedServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 1 << 30,
		shards:       32,
	})
	return srv
}

// cacheOptions tunes the cached test server.
type cacheOptions struct {
	cap          int64
	maxEntrySize int64
	syncFillMax  int64
	shards       int
}

// accountedFor recomputes the per-entry charge against the cap from the
// ADR-0002 formula, independently of the implementation.
func accountedFor(key string, size int64) int64 {
	return int64(len(key)) + size + domain.EntryOverhead
}

// countingSource wraps a FileSource and counts origin opens and stats,
// so tests can observe both whether a response read the origin (opens)
// and whether it revalidated against it (stats — the cheap freshness
// check that must not open the file).
type countingSource struct {
	domain.FileSource
	opens atomic.Int64
	stats atomic.Int64
}

func (c *countingSource) Open(name string) (domain.File, error) {
	c.opens.Add(1)
	return c.FileSource.Open(name)
}

func (c *countingSource) Stat(name string) (domain.FileStat, error) {
	c.stats.Add(1)
	return c.FileSource.Stat(name)
}

// newCachedServer starts the real handler over a fixture repository and
// an in-memory cache, wrapping the origin in a counting source. Zero
// syncFillMax keeps every fixture miss in sync territory (ticket 03's
// behavior); async-path tests set a small cutoff explicitly.
func newCachedServer(t *testing.T, o cacheOptions) (*httptest.Server, *countingSource, *memorycache.Cache) {
	t.Helper()
	srv, src, cache, _ := newCachedServerFS(t, o)
	return srv, src, cache
}

// drainLoaders stops and drains the server's background loaders with a
// bounded deadline, so a failed test never hangs in cleanup.
func drainLoaders(files *app.FileServer) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = files.Shutdown(ctx)
}

// newCachedServerFS is newCachedServer plus the FileServer handle, for
// the fill-mode tests that observe the lifecycle (background loaders).
func newCachedServerFS(t *testing.T, o cacheOptions) (*httptest.Server, *countingSource, *memorycache.Cache, *app.FileServer) {
	t.Helper()
	if o.syncFillMax == 0 {
		o.syncFillMax = 1 << 30
	}
	origin, err := fsorigin.New(newFixtureRepo(t))
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	src := &countingSource{FileSource: origin}
	cache, err := memorycache.New(memorycache.Options{Cap: o.cap, Shards: o.shards})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	// revalidateTTL 0: every hit revalidates with a cheap origin stat
	// (ticket 05's default serving behavior under test).
	files := app.NewFileServer(src, cache, o.maxEntrySize, o.syncFillMax, 0, nil)
	srv := httptest.NewServer(NewHandler(files))

	// Cleanup order (LIFO): drain the loaders, then close the server.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { drainLoaders(files) })
	return srv, src, cache, files
}

// gatedSource stages origin reads that must not finish until the test
// releases them: the first Read of every handle on the scripted name
// delivers firstN bytes (0 = a full chunk, like a real file read, which
// is what makes a streaming response actually flush its headers), and
// every later Read blocks until the gate closes. Stat passes through
// but is counted, so a test can wait for "every request has passed the
// miss decision".
type gatedSource struct {
	domain.FileSource
	name   string
	firstN int
	stats  atomic.Int64

	gate    chan struct{}
	release sync.Once
}

func newGatedSource(src domain.FileSource, name string, firstN int) *gatedSource {
	return &gatedSource{
		FileSource: src,
		name:       name,
		firstN:     firstN,
		gate:       make(chan struct{}),
	}
}

// releaseGate closes the gate so every blocked read proceeds; it is
// idempotent and safe from cleanup.
func (g *gatedSource) releaseGate() { g.release.Do(func() { close(g.gate) }) }

func (g *gatedSource) Stat(name string) (domain.FileStat, error) {
	if name == g.name {
		g.stats.Add(1)
	}
	return g.FileSource.Stat(name)
}

func (g *gatedSource) Open(name string) (domain.File, error) {
	f, err := g.FileSource.Open(name)
	if err != nil || name != g.name {
		return f, err
	}
	return &gatedFile{File: f, g: g}, nil
}

// gatedFile delivers firstN bytes from the first read of each handle
// (a full chunk when firstN is 0), then blocks every further read on
// the owning source's gate.
type gatedFile struct {
	domain.File
	g    *gatedSource
	sent bool
}

func (f *gatedFile) Read(p []byte) (int, error) {
	if !f.sent && len(p) > 0 {
		f.sent = true
		q := p
		if f.g.firstN > 0 && len(p) > f.g.firstN {
			q = p[:f.g.firstN]
		}
		return f.File.Read(q)
	}
	<-f.g.gate
	return f.File.Read(p)
}

// newGatedServer is newCachedServerFS with one fixture file's reads
// gated: the first read of each handle delivers firstN bytes (0 = a
// full chunk), and every later read blocks until releaseGate.
func newGatedServer(t *testing.T, o cacheOptions, name string, firstN int) (*httptest.Server, *countingSource, *memorycache.Cache, *app.FileServer, *gatedSource) {
	t.Helper()
	if o.syncFillMax == 0 {
		o.syncFillMax = 1 << 30
	}
	origin, err := fsorigin.New(newFixtureRepo(t))
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	src := &countingSource{FileSource: origin}
	gate := newGatedSource(src, name, firstN)
	cache, err := memorycache.New(memorycache.Options{Cap: o.cap, Shards: o.shards})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	// revalidateTTL 0: every hit revalidates with a cheap origin stat
	// (ticket 05's default serving behavior under test).
	files := app.NewFileServer(gate, cache, o.maxEntrySize, o.syncFillMax, 0, nil)
	srv := httptest.NewServer(NewHandler(files))

	// Cleanup order (LIFO): release the gate first so blocked handlers and
	// loaders finish, then drain the loaders, then close the server — a
	// failing test must never hang on a gated read.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { drainLoaders(files) })
	t.Cleanup(gate.releaseGate)
	return srv, src, cache, files, gate
}

func TestGetServesFileWithDownloadHeaders(t *testing.T) {
	srv := newTestServer(t)
	resp, err := srv.Client().Get(srv.URL + "/file.txt")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if string(body) != fileContent() {
		t.Errorf("body length = %d, want %d", len(body), fileSize)
	}
	if got := resp.Header.Get("Last-Modified"); got != wantLastModified() {
		t.Errorf("Last-Modified = %q, want %q", got, wantLastModified())
	}
	if got := resp.Header.Get("ETag"); got != wantETag() {
		t.Errorf("ETag = %q, want %q", got, wantETag())
	}
	if got := resp.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("Accept-Ranges = %q, want %q", got, "bytes")
	}
	if got := resp.Header.Get("Content-Length"); got != "1000" {
		t.Errorf("Content-Length = %q, want %q", got, "1000")
	}
	if got := resp.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, want text/plain", got)
	}
}

func TestHeadBehavesLikeGetWithoutBody(t *testing.T) {
	srv := newTestServer(t)
	req, err := http.NewRequest(http.MethodHead, srv.URL+"/file.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("HEAD: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if len(body) != 0 {
		t.Errorf("HEAD body length = %d, want 0", len(body))
	}
	if got := resp.Header.Get("ETag"); got != wantETag() {
		t.Errorf("ETag = %q, want %q", got, wantETag())
	}
	if got := resp.Header.Get("Last-Modified"); got != wantLastModified() {
		t.Errorf("Last-Modified = %q, want %q", got, wantLastModified())
	}
	if got := resp.Header.Get("Content-Length"); got != "1000" {
		t.Errorf("Content-Length = %q, want %q", got, "1000")
	}
}

func TestRangeRequestServesSlice(t *testing.T) {
	srv := newTestServer(t)
	for _, tt := range []struct {
		rng, wantContentRange string
		wantBody              string
	}{
		{"bytes=0-99", "bytes 0-99/1000", fileContent()[:100]},
		{"bytes=990-", "bytes 990-999/1000", fileContent()[990:]},
	} {
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/file.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", tt.rng)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", tt.rng, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusPartialContent {
			t.Errorf("Range %s: status = %d, want %d", tt.rng, resp.StatusCode, http.StatusPartialContent)
		}
		if got := resp.Header.Get("Content-Range"); got != tt.wantContentRange {
			t.Errorf("Range %s: Content-Range = %q, want %q", tt.rng, got, tt.wantContentRange)
		}
		if string(body) != tt.wantBody {
			t.Errorf("Range %s: body length = %d, want %d", tt.rng, len(body), len(tt.wantBody))
		}
	}
}

func TestConditionalGetReturnsNotModified(t *testing.T) {
	srv := newTestServer(t)

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/file.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-Modified-Since", wantLastModified())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET If-Modified-Since: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("If-Modified-Since: status = %d, want %d", resp.StatusCode, http.StatusNotModified)
	}
	if got := resp.Header.Get("ETag"); got != wantETag() {
		t.Errorf("If-Modified-Since: ETag = %q, want %q", got, wantETag())
	}

	req, err = http.NewRequest(http.MethodGet, srv.URL+"/file.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-None-Match", wantETag())
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET If-None-Match: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("If-None-Match: status = %d, want %d", resp.StatusCode, http.StatusNotModified)
	}
}

func TestUnmodifiedRangeWithETagServesFullSlice(t *testing.T) {
	srv := newTestServer(t)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/file.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-49")
	req.Header.Set("If-Range", wantETag())
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET If-Range: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusPartialContent)
	}
	if string(body) != fileContent()[:50] {
		t.Errorf("body length = %d, want 50", len(body))
	}
}

func TestMissingPathIs404(t *testing.T) {
	srv := newTestServer(t)
	resp, err := srv.Client().Get(srv.URL + "/no-such-file")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusNotFound)
	}
}

func TestDirectoryRequestsAre404(t *testing.T) {
	srv := newTestServer(t)
	for _, p := range []string{"/", "/sub", "/sub/"} {
		resp, err := srv.Client().Get(srv.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want %d", p, resp.StatusCode, http.StatusNotFound)
		}
	}
	// Nested files under directories still serve.
	resp, err := srv.Client().Get(srv.URL + "/sub/nested.txt")
	if err != nil {
		t.Fatalf("GET /sub/nested.txt: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /sub/nested.txt: status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

func TestTraversalAndEscapeRequestsAre404(t *testing.T) {
	srv := newTestServer(t)
	paths := []string{
		"/../../etc/passwd",         // traversal above root
		"/%2e%2e/%2e%2e/etc/passwd", // encoded traversal
		"//etc/passwd",              // double-slash absolute-looking path
		"/file.txt/",                // trailing slash on a file
		"/outside/secret",           // symlink escaping the root
		"/outside",                  // symlink to a directory outside the root
		"/alias/nope",               // path below an in-root file symlink
	}
	for _, p := range paths {
		resp, err := srv.Client().Get(srv.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want %d", p, resp.StatusCode, http.StatusNotFound)
		}
	}
}

func TestInRootSymlinkServes(t *testing.T) {
	srv := newTestServer(t)
	resp, err := srv.Client().Get(srv.URL + "/alias")
	if err != nil {
		t.Fatalf("GET /alias: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "\x00binary\x1fcontent" {
		t.Errorf("body = %q, want binary content", body)
	}
}

func TestSecondGetIsHitServedFromRam(t *testing.T) {
	// The ticket's headline behavior: repeat downloads stop hitting
	// the disk. First GET: MISS with origin bytes; immediate second
	// GET: HIT with identical bytes and no origin read.
	srv, src, cache := newCachedServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 1 << 30,
		shards:       32,
	})

	resp, err := srv.Client().Get(srv.URL + "/file.txt")
	if err != nil {
		t.Fatalf("first GET: %v", err)
	}
	first, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Errorf("first GET Cached-Status = %q, want MISS", got)
	}
	if string(first) != fileContent() {
		t.Error("first GET body differs from the origin bytes")
	}

	opensAfterMiss := src.opens.Load()

	resp, err = srv.Client().Get(srv.URL + "/file.txt")
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	second, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Errorf("second GET Cached-Status = %q, want HIT", got)
	}
	if string(second) != fileContent() {
		t.Error("second GET body differs from the origin bytes")
	}
	if got := src.opens.Load(); got != opensAfterMiss {
		t.Errorf("origin opens on HIT = %d, want %d (no origin read)", got, opensAfterMiss)
	}

	st := cache.Stats()
	if st.Hits != 1 || st.Misses != 1 || st.Bypasses != 0 {
		t.Errorf("decisions hit/miss/bypass = %d/%d/%d, want 1/1/0", st.Hits, st.Misses, st.Bypasses)
	}
	if st.BytesServedFromCache != 2*fileSize {
		t.Errorf("bytes served from cache = %d, want %d", st.BytesServedFromCache, 2*fileSize)
	}
	if st.Entries != 1 {
		t.Errorf("entries = %d, want 1", st.Entries)
	}
}

func TestDownloadSemanticsSurviveTheCache(t *testing.T) {
	// Range, conditional, and HEAD requests against a cached file are
	// answered from RAM with full download semantics and HIT decisions.
	srv, _, _ := newCachedServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 1 << 30,
		shards:       32,
	})
	resp, err := srv.Client().Get(srv.URL + "/file.txt")
	if err != nil {
		t.Fatalf("warm-up GET: %v", err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/file.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=990-")
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatalf("range GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Errorf("range on HIT: status = %d, want %d", resp.StatusCode, http.StatusPartialContent)
	}
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Errorf("range on HIT: Cached-Status = %q, want HIT", got)
	}
	if string(body) != fileContent()[990:] {
		t.Error("range on HIT served wrong bytes")
	}

	req, err = http.NewRequest(http.MethodGet, srv.URL+"/file.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-Modified-Since", wantLastModified())
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatalf("conditional GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("conditional on HIT: status = %d, want %d", resp.StatusCode, http.StatusNotModified)
	}
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Errorf("conditional on HIT: Cached-Status = %q, want HIT", got)
	}

	req, err = http.NewRequest(http.MethodHead, srv.URL+"/file.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = srv.Client().Do(req)
	if err != nil {
		t.Fatalf("HEAD: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("HEAD on HIT: status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Errorf("HEAD on HIT: Cached-Status = %q, want HIT", got)
	}
	if len(body) != 0 {
		t.Errorf("HEAD on HIT: body length = %d, want 0", len(body))
	}
}

func TestOversizedFileStreamsBypassAndIsNeverStored(t *testing.T) {
	// cache.max_entry_size is the admission cutoff: files above it
	// stream (BYPASS) on every request and never occupy cache bytes.
	srv, src, cache := newCachedServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 10, // every fixture file is larger
		shards:       32,
	})

	for i := 0; i < 2; i++ {
		resp, err := srv.Client().Get(srv.URL + "/file.txt")
		if err != nil {
			t.Fatalf("GET %d: %v", i+1, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Errorf("GET %d Cached-Status = %q, want BYPASS", i+1, got)
		}
		if string(body) != fileContent() {
			t.Errorf("GET %d body differs from the origin bytes", i+1)
		}
	}

	if got := src.opens.Load(); got != 2 {
		t.Errorf("origin opens = %d, want 2 (every bypass reads the origin)", got)
	}
	st := cache.Stats()
	if st.Entries != 0 || st.AccountedBytes != 0 {
		t.Errorf("cache holds entries=%d accounted=%d, want nothing stored", st.Entries, st.AccountedBytes)
	}
	if st.Bypasses != 2 {
		t.Errorf("bypasses = %d, want 2", st.Bypasses)
	}
	if st.BytesServedFromDisk != 2*fileSize {
		t.Errorf("bytes served from disk = %d, want %d", st.BytesServedFromDisk, 2*fileSize)
	}
}

func TestConcurrentSyncMissesShareOneFill(t *testing.T) {
	// The ticket's coalescing contract: N concurrent misses for the same
	// path coalesce into exactly one fill — one origin read — and every
	// waiter is served from the shared result (MISS from RAM). The gated
	// origin holds the fill open until all requests have piled onto it,
	// so the burst genuinely overlaps; the fill counters and the origin
	// open count prove exactly one fill ran.
	const n = 8
	srv, src, cache, _, gate := newGatedServer(t, cacheOptions{
		cap:          1 << 20,
		maxEntrySize: 1 << 30,
		syncFillMax:  1 << 20, // file.txt is sync territory
		shards:       32,
	}, "file.txt", 1) // hold the fill open after one byte

	type result struct {
		status string
		body   string
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := srv.Client().Get(srv.URL + "/file.txt")
			if err != nil {
				t.Errorf("concurrent GET: %v", err)
				return
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			results <- result{status: resp.Header.Get("Cached-Status"), body: string(body)}
		}()
	}
	close(start)

	// Every request has missed, statted, and is a handful of instructions
	// from the singleflight entry once the gated file's stat count reaches
	// n while the one fill holds its reservation.
	deadline := time.Now().Add(5 * time.Second)
	for gate.stats.Load() < n || cache.Stats().ReservedBytes != accountedFor("file.txt", fileSize) {
		if time.Now().After(deadline) {
			t.Fatalf("fill not in flight under all requests: stats=%d reserved=%d",
				gate.stats.Load(), cache.Stats().ReservedBytes)
		}
		time.Sleep(time.Millisecond)
	}
	// Let every waiter enter the singleflight before the fill completes.
	time.Sleep(50 * time.Millisecond)
	gate.releaseGate()

	wg.Wait()
	close(results)
	for r := range results {
		if r.status != "MISS" {
			t.Errorf("coalesced waiter Cached-Status = %q, want MISS", r.status)
		}
		if r.body != fileContent() {
			t.Error("coalesced waiter body differs from the origin bytes")
		}
	}

	if got := src.opens.Load(); got != 1 {
		t.Errorf("origin opens = %d, want 1 (one fill serves all waiters)", got)
	}
	st := cache.Stats()
	if st.SyncFills != 1 || st.AsyncFills != 0 {
		t.Errorf("fills sync/async = %d/%d, want 1/0", st.SyncFills, st.AsyncFills)
	}
	if st.Hits != 0 || st.Misses != n || st.Bypasses != 0 {
		t.Errorf("decisions hit/miss/bypass = %d/%d/%d, want 0/%d/0", st.Hits, st.Misses, st.Bypasses, n)
	}
	if st.Entries != 1 || st.ReservedBytes != 0 {
		t.Errorf("cache after coalesced fill: entries=%d reserved=%d, want 1/0", st.Entries, st.ReservedBytes)
	}
	if st.BytesServedFromCache != n*fileSize {
		t.Errorf("bytes served from cache = %d, want %d", st.BytesServedFromCache, n*fileSize)
	}
}

func TestConcurrentAsyncMissesShareOneLoader(t *testing.T) {
	// The async coalescing contract: N concurrent misses for the same
	//	path spawn exactly one background loader while every request
	//	streams independently. spawnLoader runs before a request's stream
	//	opens, so n+1 origin opens (n stream handles plus the loader's)
	//	with the fill held open prove all n misses registered under one
	//	in-flight loader.
	const n = 8
	srv, src, cache, _, gate := newGatedServer(t, cacheOptions{
		cap:          32 << 20, // per-shard quota 1MiB: big.bin fits
		maxEntrySize: 1 << 30,
		syncFillMax:  4096, // big.bin is async territory
		shards:       32,
	}, "big.bin", 0)
	client := srv.Client()
	client.Timeout = 5 * time.Second

	type result struct {
		status string
		body   string
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, err := client.Get(srv.URL + "/big.bin")
			if err != nil {
				t.Errorf("concurrent GET: %v", err)
				return
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			results <- result{status: resp.Header.Get("Cached-Status"), body: string(body)}
		}()
	}
	close(start)

	pollUntil(t, 5*time.Second, "misses did not stream under a loader", func() bool {
		return src.opens.Load() >= n+1 && cache.Stats().ReservedBytes > 0
	})
	gate.releaseGate()

	wg.Wait()
	close(results)
	for r := range results {
		if r.status != "BYPASS" {
			t.Errorf("streaming miss Cached-Status = %q, want BYPASS", r.status)
		}
		if r.body != bigContent() {
			t.Error("streaming miss body differs from the origin bytes")
		}
	}

	if got := src.opens.Load(); got != n+1 {
		t.Errorf("origin opens = %d, want %d (one handle per stream plus one loader)", got, n+1)
	}
	pollUntil(t, 5*time.Second, "background fill did not complete", func() bool {
		return cache.Stats().Entries == 1
	})
	st := cache.Stats()
	if st.SyncFills != 0 || st.AsyncFills != 1 {
		t.Errorf("fills sync/async = %d/%d, want 0/1 (one loader for all misses)", st.SyncFills, st.AsyncFills)
	}
	if st.Bypasses != n || st.Hits != 0 || st.Misses != 0 {
		t.Errorf("decisions hit/miss/bypass = %d/%d/%d, want 0/0/%d", st.Hits, st.Misses, st.Bypasses, n)
	}
	if st.BytesServedFromDisk != n*bigSize {
		t.Errorf("bytes served from disk = %d, want %d", st.BytesServedFromDisk, n*bigSize)
	}

	// The next request hits the entry the shared loader filled.
	opensAfter := src.opens.Load()
	resp, err := client.Get(srv.URL + "/big.bin")
	if err != nil {
		t.Fatalf("GET after loaders: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Errorf("GET after loaders Cached-Status = %q, want HIT", got)
	}
	if string(body) != bigContent() {
		t.Error("HIT body differs from the origin bytes")
	}
	if got := src.opens.Load(); got != opensAfter {
		t.Errorf("origin opens on HIT = %d more, want 0", got-opensAfter)
	}
}

func TestShutdownDrainsInFlightLoaders(t *testing.T) {
	// Graceful shutdown must not drop a fill that is already running:
	// Shutdown blocks while a loader is mid-read (the read is bounded by
	// its reservation, so the wait terminates) and returns nil only
	// once the loader has finished — by which point its entry is
	// committed.
	srv, _, cache, files, gate := newGatedServer(t, cacheOptions{
		cap:          32 << 20, // per-shard quota 1MiB: big.bin fits
		maxEntrySize: 1 << 30,
		syncFillMax:  4096, // big.bin is async territory
		shards:       32,
	}, "big.bin", 0)
	client := srv.Client()
	client.Timeout = 5 * time.Second

	resp, err := client.Get(srv.URL + "/big.bin")
	if err != nil {
		t.Fatalf("GET large miss: %v", err)
	}
	defer resp.Body.Close()
	pollUntil(t, 5*time.Second, "background fill did not start", func() bool {
		return cache.Stats().ReservedBytes == accountedFor("big.bin", bigSize)
	})

	// Shutdown runs while the loader is mid-read and must block on it.
	shutdownErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr <- files.Shutdown(ctx)
	}()
	select {
	case err := <-shutdownErr:
		t.Fatalf("Shutdown returned %v while its loader was still in flight", err)
	case <-time.After(100 * time.Millisecond):
	}

	// Let the loader finish; Shutdown drains it and returns nil.
	gate.releaseGate()
	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("Shutdown: %v, want nil (drained, not deadline-killed)", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return after the loader drained")
	}
	// Draining means the fill committed before Shutdown returned.
	if st := cache.Stats(); st.Entries != 1 {
		t.Errorf("entries after drained shutdown = %d, want 1", st.Entries)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Errorf("drain response body: %v", err)
	}
}

func TestShutdownDeadlineReturnsAndServingStaysCorrect(t *testing.T) {
	// A drain that hits its deadline reports it and gives up waiting —
	// but nothing breaks: the in-flight read is bounded by its
	// reservation and completes on its own, no new loaders spawn after
	// Shutdown, and requests still in flight keep serving correct
	// bytes.
	srv, _, cache, files, gate := newGatedServer(t, cacheOptions{
		cap:          32 << 20, // per-shard quota 1MiB: big.bin fits
		maxEntrySize: 1 << 30,
		syncFillMax:  4096, // big.bin is async territory
		shards:       32,
	}, "big.bin", 0)
	client := srv.Client()
	client.Timeout = 5 * time.Second

	resp, err := client.Get(srv.URL + "/big.bin")
	if err != nil {
		t.Fatalf("GET large miss: %v", err)
	}
	defer resp.Body.Close()
	pollUntil(t, 5*time.Second, "background fill did not start", func() bool {
		return cache.Stats().ReservedBytes == accountedFor("big.bin", bigSize)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := files.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown with an in-flight loader = %v, want DeadlineExceeded", err)
	}

	// After Shutdown no new loaders spawn, but serving stays correct:
	// a fresh miss still streams BYPASS with the right bytes.
	resp2, err := client.Get(srv.URL + "/big.bin")
	if err != nil {
		t.Fatalf("GET after shutdown: %v", err)
	}
	defer resp2.Body.Close()
	if got := resp2.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Errorf("GET after shutdown Cached-Status = %q, want BYPASS", got)
	}

	// The abandoned in-flight read completes on its own once unblocked.
	gate.releaseGate()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Errorf("drain first response: %v", err)
	}
	body2, err := io.ReadAll(resp2.Body)
	if err != nil {
		t.Errorf("drain second response: %v", err)
	}
	if string(body2) != bigContent() {
		t.Error("GET after shutdown body differs from the origin bytes")
	}
	pollUntil(t, 5*time.Second, "the in-flight loader never completed", func() bool {
		return cache.Stats().Entries == 1
	})
	// Exactly one async fill ran: the pre-shutdown loader. The
	// post-shutdown miss's spawn was refused and counted nothing.
	if st := cache.Stats(); st.AsyncFills != 1 {
		t.Errorf("async fills after shutdown = %d, want 1", st.AsyncFills)
	}

	// With the loader gone, a fresh Shutdown drains instantly.
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel()
	if err := files.Shutdown(drainCtx); err != nil {
		t.Errorf("second Shutdown: %v, want nil", err)
	}
}

func TestRefusedReservationSilentlyDropsFillAndServingStaysCorrect(t *testing.T) {
	// Under memory pressure the reservation is refused (ADR-0002) and
	// the fill is silently dropped: the entry never materializes,
	// nothing leaks, and serving stays byte-correct either way — async
	// misses keep streaming BYPASS, sync misses fall back to streaming.
	// A cap of 300 bytes cannot hold even the smallest fixture file
	// once entry overhead is charged, so every fill is refused.
	t.Run("async", func(t *testing.T) {
		srv, _, cache, _ := newCachedServerFS(t, cacheOptions{
			cap:          300,
			maxEntrySize: 1 << 30,
			syncFillMax:  4096, // big.bin is async territory
			shards:       32,
		})
		client := srv.Client()
		client.Timeout = 5 * time.Second

		resp, err := client.Get(srv.URL + "/big.bin")
		if err != nil {
			t.Fatalf("GET under pressure: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Errorf("GET under pressure Cached-Status = %q, want BYPASS", got)
		}
		if string(body) != bigContent() {
			t.Error("body under pressure differs from the origin bytes")
		}
		// The loader ran and was refused; nothing was held or stored.
		pollUntil(t, 5*time.Second, "dropped fill attempt did not run", func() bool {
			return cache.Stats().AsyncFills == 1
		})

		// Serving stays correct for the next client too.
		resp2, err := client.Get(srv.URL + "/big.bin")
		if err != nil {
			t.Fatalf("second GET under pressure: %v", err)
		}
		body2, _ := io.ReadAll(resp2.Body)
		resp2.Body.Close()
		if got := resp2.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Errorf("second GET Cached-Status = %q, want BYPASS (the fill was dropped)", got)
		}
		if string(body2) != bigContent() {
			t.Error("second body differs from the origin bytes")
		}

		st := cache.Stats()
		if st.Entries != 0 || st.AccountedBytes != 0 || st.ReservedBytes != 0 {
			t.Errorf("cache after dropped fills: entries=%d accounted=%d reserved=%d, want all 0",
				st.Entries, st.AccountedBytes, st.ReservedBytes)
		}
		if st.Bypasses != 2 {
			t.Errorf("bypasses = %d, want 2", st.Bypasses)
		}
	})

	t.Run("sync", func(t *testing.T) {
		srv, _, cache, _ := newCachedServerFS(t, cacheOptions{
			cap:          300,
			maxEntrySize: 1 << 30,
			syncFillMax:  1 << 20, // file.txt is sync territory
			shards:       32,
		})
		client := srv.Client()
		client.Timeout = 5 * time.Second

		for i := 0; i < 2; i++ {
			resp, err := client.Get(srv.URL + "/file.txt")
			if err != nil {
				t.Fatalf("GET %d under pressure: %v", i+1, err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %d status = %d, want 200", i+1, resp.StatusCode)
			}
			if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
				t.Errorf("GET %d Cached-Status = %q, want BYPASS (fill refused)", i+1, got)
			}
			if string(body) != fileContent() {
				t.Errorf("GET %d body differs from the origin bytes", i+1)
			}
		}

		st := cache.Stats()
		if st.SyncFills != 2 {
			t.Errorf("sync fills = %d, want 2 (one refused attempt per miss)", st.SyncFills)
		}
		if st.Entries != 0 || st.ReservedBytes != 0 {
			t.Errorf("cache after refused sync fills: entries=%d reserved=%d, want 0/0", st.Entries, st.ReservedBytes)
		}
		if st.Bypasses != 2 {
			t.Errorf("bypasses = %d, want 2", st.Bypasses)
		}
	})
}

func TestCanceledStreamDoesNotAbortBackgroundFill(t *testing.T) {
	// A client cancelling mid-stream must not abort the background fill:
	// the stream owns its own origin handle and the loader owns another,
	// so the abandoned response dies with its handle alone. The cancel
	// lands while the loader is still mid-read (the gate proves it), and
	// the fill still completes — the next GET is a HIT.
	srv, _, cache, _, gate := newGatedServer(t, cacheOptions{
		cap:          32 << 20, // per-shard quota 1MiB: big.bin fits
		maxEntrySize: 1 << 30,
		syncFillMax:  4096, // big.bin is async territory
		shards:       32,
	}, "big.bin", 0)
	client := srv.Client()
	client.Timeout = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/big.bin", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET large miss: %v", err)
	}
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Errorf("large miss Cached-Status = %q, want BYPASS", got)
	}
	var first [1]byte
	if _, err := io.ReadFull(resp.Body, first[:]); err != nil {
		t.Fatalf("read first byte: %v", err)
	}
	// The loader is mid-fill when the client hangs up.
	pollUntil(t, 5*time.Second, "background fill did not start", func() bool {
		return cache.Stats().ReservedBytes == accountedFor("big.bin", bigSize)
	})
	cancel()
	_, _ = io.Copy(io.Discard, resp.Body) // the connection dies; that is the point
	resp.Body.Close()

	gate.releaseGate() // let the in-flight fill proceed
	pollUntil(t, 5*time.Second, "canceled stream aborted its background fill", func() bool {
		return cache.Stats().Entries == 1
	})

	// The entry the abandoned fill produced serves the next client.
	resp2, err := client.Get(srv.URL + "/big.bin")
	if err != nil {
		t.Fatalf("GET after canceled stream: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if got := resp2.Header.Get("Cached-Status"); got != "HIT" {
		t.Errorf("GET after canceled stream Cached-Status = %q, want HIT", got)
	}
	if string(body2) != bigContent() {
		t.Error("HIT body differs from the origin bytes")
	}
	st := cache.Stats()
	if st.AsyncFills != 1 {
		t.Errorf("async fills = %d, want 1 (the canceled stream's loader completed)", st.AsyncFills)
	}
	if st.Entries != 1 || st.ReservedBytes != 0 {
		t.Errorf("cache after canceled stream: entries=%d reserved=%d, want 1/0", st.Entries, st.ReservedBytes)
	}
}

func TestLargeMissStreamsBypassAndFillsInBackground(t *testing.T) {
	// Above the sync-fill cutoff a miss must not wait for the fill: the
	// response streams (BYPASS) off its own origin handle while one
	// background loader fills the entry; the next GET hits RAM. The
	// gated origin pins the ordering — a byte is delivered while the
	// fill is still in flight (reservation held, nothing committed), so
	// first-byte latency is the file open, not the full read.
	srv, src, cache, _, gate := newGatedServer(t, cacheOptions{
		cap:          32 << 20, // per-shard quota 1MiB: big.bin fits
		maxEntrySize: 1 << 30,
		syncFillMax:  4096, // big.bin is async territory
		shards:       32,
	}, "big.bin", 0) // full first chunk, so the response flushes
	client := srv.Client()
	client.Timeout = 5 * time.Second

	resp, err := client.Get(srv.URL + "/big.bin")
	if err != nil {
		t.Fatalf("GET large miss: %v", err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Errorf("large miss Cached-Status = %q, want BYPASS", got)
	}
	if got := resp.Header.Get("Content-Length"); got != strconv.FormatInt(bigSize, 10) {
		t.Errorf("large miss Content-Length = %q, want %d", got, bigSize)
	}

	var first [1]byte
	if _, err := io.ReadFull(resp.Body, first[:]); err != nil {
		t.Fatalf("read first byte: %v", err)
	}
	want := bigContent()
	if first[0] != want[0] {
		t.Errorf("first byte = %q, want %q", first[0], want[0])
	}
	// The response is streaming while the fill has not committed — that
	// is the whole async contract.
	if st := cache.Stats(); st.Entries != 0 {
		t.Fatalf("entry committed before the response streamed (entries=%d)", st.Entries)
	}
	pollUntil(t, 5*time.Second, "background fill did not start", func() bool {
		return cache.Stats().ReservedBytes == accountedFor("big.bin", bigSize)
	})

	// Nobody waits for the loader: the rest of the body arrives as the
	// gate opens, and the loader commits behind it.
	gate.releaseGate()
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read rest of body: %v", err)
	}
	if string(rest) != want[1:] {
		t.Error("large miss body differs from the origin bytes")
	}
	pollUntil(t, 5*time.Second, "background fill did not complete", func() bool {
		return cache.Stats().Entries == 1
	})

	// Subsequent requests hit RAM.
	opensAfterBypass := src.opens.Load()
	resp2, err := client.Get(srv.URL + "/big.bin")
	if err != nil {
		t.Fatalf("GET after background fill: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if got := resp2.Header.Get("Cached-Status"); got != "HIT" {
		t.Errorf("GET after background fill Cached-Status = %q, want HIT", got)
	}
	if string(body2) != want {
		t.Error("HIT body differs from the origin bytes")
	}
	if got := src.opens.Load(); got != opensAfterBypass {
		t.Errorf("origin opens on HIT = %d more, want 0", got-opensAfterBypass)
	}

	st := cache.Stats()
	if st.SyncFills != 0 || st.AsyncFills != 1 {
		t.Errorf("fills sync/async = %d/%d, want 0/1", st.SyncFills, st.AsyncFills)
	}
	if st.Hits != 1 || st.Misses != 0 || st.Bypasses != 1 {
		t.Errorf("decisions hit/miss/bypass = %d/%d/%d, want 1/0/1", st.Hits, st.Misses, st.Bypasses)
	}
	if st.BytesServedFromDisk != bigSize || st.BytesServedFromCache != bigSize {
		t.Errorf("bytes disk/cache = %d/%d, want %d/%d", st.BytesServedFromDisk, st.BytesServedFromCache, bigSize, bigSize)
	}
}

// flakySource wraps a FileSource and stages one scripted origin file
// whose read fails partway, staging a fill failure through the HTTP
// seam. Only the first open serves the broken handle; later opens
// return the real file — the fallback stream after a failed fill uses
// a fresh handle, which succeeds the way a re-opened origin would.
type flakySource struct {
	domain.FileSource
	name    string
	content []byte
	failAt  int
	opens   atomic.Int64
}

func (s *flakySource) Open(name string) (domain.File, error) {
	if name == s.name && s.opens.Add(1) == 1 {
		return &failingFile{content: s.content, failAt: s.failAt}, nil
	}
	return s.FileSource.Open(name)
}

// failingFile reads fine until failAt, then errors — the origin read
// dies mid-fill. The handle is single-use: once broken it never
// recovers, as a genuinely bad read pass would not.
type failingFile struct {
	content []byte
	failAt  int
	off     int
}

func (f *failingFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: int64(len(f.content)), ModTime: fileModTime()}, nil
}

func (f *failingFile) Read(p []byte) (int, error) {
	if f.off >= f.failAt {
		return 0, io.ErrClosedPipe
	}
	if f.off+len(p) > f.failAt {
		p = p[:f.failAt-f.off]
	}
	n := copy(p, f.content[f.off:])
	f.off += n
	return n, nil
}

func (f *failingFile) Seek(offset int64, whence int) (int64, error) {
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

func (f *failingFile) Close() error { return nil }

func TestFailedFillStillServesOriginBytes(t *testing.T) {
	// A fill whose origin read fails must not 500 and must not poison
	// the path: the client still gets the origin bytes, streamed from a
	// fresh origin handle (BYPASS), and nothing is stored.
	origin, err := fsorigin.New(newFixtureRepo(t))
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	src := &flakySource{FileSource: origin, name: "file.txt", content: []byte(fileContent()), failAt: 400}
	cache, err := memorycache.New(memorycache.Options{Cap: 1 << 20, Shards: 32})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	files := app.NewFileServer(src, cache, 1<<30, 1<<30, 0, nil)
	t.Cleanup(func() { drainLoaders(files) })
	srv := httptest.NewServer(NewHandler(files))
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Get(srv.URL + "/file.txt")
	if err != nil {
		t.Fatalf("GET after a failed fill: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d (the failure falls back to streaming)", resp.StatusCode, http.StatusOK)
	}
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Errorf("Cached-Status = %q, want BYPASS", got)
	}
	if string(body) != fileContent() {
		t.Error("body differs from the origin bytes")
	}
	st := cache.Stats()
	if st.Entries != 0 || st.ReservedBytes != 0 {
		t.Errorf("cache after a failed fill: entries=%d reserved=%d, want 0/0", st.Entries, st.ReservedBytes)
	}
}

func TestTinyCapEvictionKeepsServingCorrectFiles(t *testing.T) {
	// A cap smaller than the fixture tree: every response must still
	// carry the right bytes, the cap is never exceeded, and pressure
	// still turns over the cache (a re-request of the first file is a
	// MISS again, not a stale HIT).
	//
	// Since retention ranks by frequency (ADR-0001), the turnover
	// needs candidates that outrank the victims: the first-time
	// /sub/nested.txt streams BYPASS until its second request beats
	// the one-hit file.bin and file.txt, and the warm re-request of
	// file.txt then beats the freshly stored nested entry.
	//
	// Deterministic sizing (single shard, sequential requests):
	// file.txt accounts for 8+1000+256 = 1264, file.bin for 8+15+256 =
	// 279, sub/nested.txt for 14+14+256 = 284; a cap of 1543 holds
	// exactly the first two.
	srv, _, cache := newCachedServer(t, cacheOptions{
		cap:          1543,
		maxEntrySize: 1 << 30,
		shards:       1,
	})

	gets := []struct {
		path, wantBody, wantStatus string
	}{
		{"/file.txt", fileContent(), "MISS"}, // filled
		{"/file.txt", fileContent(), "HIT"},  // second access: promoted, rank 2
		{"/file.bin", "\x00binary\x1fcontent", "MISS"},
		{"/sub/nested.txt", "nested content", "BYPASS"}, // one hit loses the admission test
		{"/sub/nested.txt", "nested content", "MISS"},   // rank 2 beats file.bin and file.txt
		{"/file.txt", fileContent(), "MISS"},            // was evicted: refilled, not a stale HIT
	}
	for _, g := range gets {
		resp, err := srv.Client().Get(srv.URL + g.path)
		if err != nil {
			t.Fatalf("GET %s: %v", g.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", g.path, resp.StatusCode)
		}
		if string(body) != g.wantBody {
			t.Errorf("GET %s: body = %q, want the origin bytes", g.path, body)
		}
		if got := resp.Header.Get("Cached-Status"); got != g.wantStatus {
			t.Errorf("GET %s Cached-Status = %q, want %q", g.path, got, g.wantStatus)
		}
	}

	st := cache.Stats()
	if st.AccountedBytes > 1543 {
		t.Errorf("accounted bytes = %d exceeds the cap 1543", st.AccountedBytes)
	}
	if st.Evictions < 3 {
		t.Errorf("evictions = %d, want at least three entries evicted under pressure", st.Evictions)
	}
}

func TestNonGetHeadMethodsAreNotAllowed(t *testing.T) {
	srv := newTestServer(t)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/file.txt", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusMethodNotAllowed)
	}
	if got := resp.Header.Get("Allow"); !strings.Contains(got, "GET") {
		t.Errorf("Allow = %q, want GET and HEAD", got)
	}
}
