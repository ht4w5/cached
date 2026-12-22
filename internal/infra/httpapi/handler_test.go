package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
)

func fileModTime() time.Time { return time.Unix(fileMod, 0).UTC() }

func wantETag() string { return fmt.Sprintf(`"%x-%x"`, int64(fileMod), int64(fileSize)) }

func wantLastModified() string { return fileModTime().Format(http.TimeFormat) }

func fileContent() string { return strings.Repeat("0123456789", fileSize/10) }

// newFixtureRepo creates a repository tree:
//
//	file.txt            1000 bytes, fixed mtime 2024-01-02T03:04:05Z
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
	shards       int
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
// an in-memory cache, wrapping the origin in a counting source.
func newCachedServer(t *testing.T, o cacheOptions) (*httptest.Server, *countingSource, *memorycache.Cache) {
	t.Helper()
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
	srv := httptest.NewServer(NewHandler(app.NewFileServer(src, cache, o.maxEntrySize, 0)))
	t.Cleanup(srv.Close)
	return srv, src, cache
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

// flakySource wraps a FileSource and serves one scripted origin file
// whose read fails partway, staging a fill failure through the HTTP
// seam.
type flakySource struct {
	domain.FileSource
	name    string
	content []byte
	failAt  int
}

func (s *flakySource) Open(name string) (domain.File, error) {
	if name == s.name {
		return &failingFile{content: s.content, failAt: s.failAt}, nil
	}
	return s.FileSource.Open(name)
}

// failingFile reads fine until failAt, then errors — the origin read
// dies mid-fill. The first Seek marks the file recovered: the re-read
// that streams the fallback response succeeds, as a real handle would
// after the failed fill pass.
type failingFile struct {
	content   []byte
	failAt    int
	off       int
	recovered bool
}

func (f *failingFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: int64(len(f.content)), ModTime: fileModTime()}, nil
}

func (f *failingFile) Read(p []byte) (int, error) {
	if !f.recovered {
		if f.off+len(p) > f.failAt {
			p = p[:f.failAt-f.off]
		}
		if f.off >= f.failAt {
			return 0, io.ErrClosedPipe
		}
	}
	if f.off >= len(f.content) {
		return 0, io.EOF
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
	f.recovered = true
	return int64(f.off), nil
}

func (f *failingFile) Close() error { return nil }

func TestFailedFillStillServesOriginBytes(t *testing.T) {
	// A fill whose origin read fails must not 500 and must not poison
	// the path: the client still gets the origin bytes (streamed,\t// BYPASS), and nothing is stored.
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
	srv := httptest.NewServer(NewHandler(app.NewFileServer(src, cache, 1<<30, 0)))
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
