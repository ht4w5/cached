// Autoindex tests (ticket 08) at the pre-agreed HTTP boundary: the real
// handler over the committed nginx-captured fixture tree (testdata/autoindex),
// every behavior observable through statuses, headers, bodies, and the
// ReadDir-counting origin — never through private internals.
//
// The json listing is proven byte-compatible by comparing the response
// body against the committed captures of real nginx output (README.md in
// testdata/autoindex records the capture), so CI never needs nginx.
package httpapi

import (
	"fmt"
	"io/fs"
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
	"github.com/ht4w5/cached/internal/infra/rules"
)

// fixtureRepoDir is the committed fixture tree the nginx golden captures
// were taken from (testdata/autoindex/README.md has the provenance).
const fixtureRepoDir = "testdata/autoindex/repo"

// fixtureMtimes is the fixed mtime table behind the golden captures:
// copyFixtureRepo applies it so the served HTTP-dates match the
// committed bytes without nginx in CI.
var fixtureMtimes = map[string]time.Time{
	"Zebra.txt":            time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
	"apple.txt":            time.Date(2024, 1, 2, 3, 4, 6, 0, time.UTC),
	".mirror-secret":       time.Date(2024, 1, 2, 3, 4, 7, 0, time.UTC),
	"pool/hello_1.0.deb":   time.Date(2024, 1, 5, 6, 7, 8, 0, time.UTC),
	"dists/stable/Release": time.Date(2024, 1, 6, 7, 8, 9, 0, time.UTC),
	"dists":                time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC),
	"pool":                 time.Date(2024, 3, 6, 7, 8, 9, 0, time.UTC),
	"dists/stable":         time.Date(2024, 3, 7, 8, 9, 10, 0, time.UTC),
	"empty":                time.Date(2024, 3, 8, 9, 10, 11, 0, time.UTC),
}

// copyFixtureRepo copies the committed fixture tree into a private
// temp directory and applies the golden mtime table, so tests can
// serve and mutate it without touching the repository checkout.
func copyFixtureRepo(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.WalkDir(fixtureRepoDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(fixtureRepoDir, p)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if rel == "." {
				return nil // dst itself already exists
			}
			return os.Mkdir(target, 0o755)
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copy %s: %v", fixtureRepoDir, err)
	}
	for rel, mtime := range fixtureMtimes {
		if err := os.Chtimes(filepath.Join(dst, rel), mtime, mtime); err != nil {
			t.Fatalf("set fixture mtime %s: %v", rel, err)
		}
	}
	return dst
}

// listingCountingSource counts origin reads per kind, so tests observe
// whether a response read the origin (opens), revalidated against it
// (stats), or swept a directory (readdirs — the work a cached listing
// must not repeat).
type listingCountingSource struct {
	domain.FileSource
	opens    atomic.Int64
	stats    atomic.Int64
	readdirs atomic.Int64
}

func (s *listingCountingSource) Open(name string) (domain.File, error) {
	s.opens.Add(1)
	return s.FileSource.Open(name)
}

func (s *listingCountingSource) Stat(name string) (domain.FileStat, error) {
	s.stats.Add(1)
	return s.FileSource.Stat(name)
}

func (s *listingCountingSource) ReadDir(name string) ([]fs.DirEntry, error) {
	s.readdirs.Add(1)
	return s.FileSource.ReadDir(name)
}

// indexServerOptions tunes the autoindex test server. Zero values
// take the defaults over the committed fixture copy.
type indexServerOptions struct {
	mode         domain.IndexMode
	specs        []domain.Rule
	root         string // empty: a copy of the committed fixture tree
	cap          int64  // 0: 1MiB
	maxEntrySize int64  // 0: 1GiB
}

// newAutoindexServer starts the real handler with autoindex enabled
// in the given mode, over the chosen root (the committed fixture copy
// when empty), with the given compiled rules and a ReadDir-counting
// origin.
func newAutoindexServer(t *testing.T, o indexServerOptions) (*httptest.Server, *listingCountingSource, *memorycache.Cache) {
	t.Helper()
	if o.root == "" {
		o.root = copyFixtureRepo(t)
	}
	if o.cap == 0 {
		o.cap = 1 << 20
	}
	if o.maxEntrySize == 0 {
		o.maxEntrySize = 1 << 30
	}
	origin, err := fsorigin.New(o.root)
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	src := &listingCountingSource{FileSource: origin}
	ruleSet, err := rules.Compile(o.specs)
	if err != nil {
		t.Fatalf("rules.Compile: %v", err)
	}
	cache, err := memorycache.New(memorycache.Options{Cap: o.cap, Shards: 32})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	// revalidateTTL 0: every hit revalidates with a cheap origin stat,
	// so listing freshness is observable per request.
	files := app.NewFileServerWithAutoIndex(src, cache, o.maxEntrySize, 1<<30, 0, ruleSet, o.mode)
	srv := httptest.NewServer(NewHandler(files))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { stopLoaders(files) })
	return srv, src, cache
}

// golden reads one committed nginx capture.
func golden(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata/autoindex", name))
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	return data
}

func TestAutoindexOffDirectoryRequestsAre404(t *testing.T) {
	// With listings disabled a directory request is the pre-autoindex
	// 404 — both the slash form and the slash-less one — while the
	// files under the tree keep serving.
	srv, _, _ := newAutoindexServer(t, indexServerOptions{mode: domain.IndexOff})
	for _, p := range []string{"/dists/", "/dists", "/empty/", "/"} {
		resp, _ := get(t, srv, p)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want %d", p, resp.StatusCode, http.StatusNotFound)
		}
	}
	resp, body := get(t, srv, "/dists/stable/Release")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dists/stable/Release: status = %d, want 200", resp.StatusCode)
	}
	if string(body) != "fake Release file\n" {
		t.Errorf("file body = %q, want the origin bytes", body)
	}
}

func TestAutoindexJSONMatchesNginxGolden(t *testing.T) {
	// The compatibility proof: the json listing of the fixture root is
	// byte-identical to the committed capture of real nginx
	// autoindex_format json output (nginx/1.30.8; capture provenance in
	// testdata/autoindex/README.md). The empty directory pins the
	// degenerate body. Headers follow the body: application/json and
	// the serving decision in Cached-Status.
	srv, src, _ := newAutoindexServer(t, indexServerOptions{mode: domain.IndexJSON})

	resp, body := get(t, srv, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: status = %d, want 200", resp.StatusCode)
	}
	if want := golden(t, "root-golden.json"); string(body) != string(want) {
		t.Errorf("root listing differs from the nginx golden:\n got: %q\nwant: %q", body, want)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Errorf("first listing GET Cached-Status = %q, want MISS", got)
	}
	if got := src.readdirs.Load(); got != 1 {
		t.Errorf("origin readdirs = %d, want 1 (the listing render)", got)
	}

	// An empty directory lists as the degenerate nginx body.
	resp, body = get(t, srv, "/empty/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /empty/: status = %d, want 200", resp.StatusCode)
	}
	if want := golden(t, "empty-golden.json"); string(body) != string(want) {
		t.Errorf("empty-dir listing differs from the nginx golden:\n got: %q\nwant: %q", body, want)
	}

	// The same cached bytes answer the repeat root GET (HIT).
	resp, body = get(t, srv, "/")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("second listing GET Cached-Status = %q, want HIT", got)
	}
	if want := golden(t, "root-golden.json"); string(body) != string(want) {
		t.Errorf("HIT listing differs from the nginx golden:\n got: %q\nwant: %q", body, want)
	}
}

func TestAutoindexHTMLRendersHumanListing(t *testing.T) {
	// html mode is the bare nginx-style page: no CSS, an <hr><pre>
	// listing with the ../ parent link always first, relative links
	// with trailing slashes for directories, fixed columns, and the
	// dotfile hidden.
	srv, src, _ := newAutoindexServer(t, indexServerOptions{mode: domain.IndexHTML})

	resp, body := get(t, srv, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: status = %d, want 200", resp.StatusCode)
	}
	page := string(body)
	if !strings.Contains(page, "<html>\r\n<head><title>Index of /</title></head>\r\n") {
		t.Errorf("html listing is not the bare nginx-style head:\n%s", page)
	}
	if !strings.Contains(page, "<h1>Index of /</h1><hr><pre><a href=\"../\">../</a>\r\n") {
		t.Errorf("html listing does not open with the ../ link:\n%s", page)
	}
	if strings.Contains(page, "<style") {
		t.Errorf("html listing still carries CSS:\n%s", page)
	}
	for _, name := range []string{"dists/", "empty/", "pool/", "Zebra.txt", "apple.txt"} {
		if !strings.Contains(page, ">"+name+"</a>") {
			t.Errorf("html listing missing the row %q:\n%s", name, page)
		}
	}
	// Directories precede files; within each block names sort byte-wise.
	order := []string{">dists/</a>", ">empty/</a>", ">pool/</a>", ">Zebra.txt</a>", ">apple.txt</a>"}
	last := -1
	for _, item := range order {
		i := strings.Index(page, item)
		if i <= last {
			t.Errorf("html listing rows out of order at %q:\n%s", item, page)
		}
		last = i
	}
	// Rows carry nginx's date and an exact 19-char size field, with -
	// for directories and the byte count for files.
	if !strings.Contains(page, "04-Mar-2024 05:06 "+fmt.Sprintf("%19s", "-")) {
		t.Errorf("html listing lacks the padded directory row columns:\n%s", page)
	}
	if !strings.Contains(page, "02-Jan-2024 03:04 "+fmt.Sprintf("%19d", 15)) {
		t.Errorf("html listing lacks the padded file row columns:\n%s", page)
	}
	if strings.Contains(page, ".mirror-secret") {
		t.Errorf("html listing leaks the dotfile:\n%s", page)
	}
	if !strings.Contains(page, `href="dists/"`) {
		t.Errorf("html listing does not link directories with the slash form:\n%s", page)
	}
	if !strings.Contains(page, "</pre><hr></body>\r\n</html>\r\n") {
		t.Errorf("html listing lacks the bare nginx-style tail:\n%s", page)
	}
	if got := resp.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", got)
	}
	if got := src.readdirs.Load(); got != 1 {
		t.Errorf("origin readdirs = %d, want 1 (the listing render)", got)
	}

	// A subdirectory listing also opens with ../ as its first row.
	resp, sub := get(t, srv, "/dists/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dists/: status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(sub), "<h1>Index of /dists/</h1><hr><pre><a href=\"../\">../</a>\r\n") {
		t.Errorf("subdirectory listing does not open with the ../ link:\n%s", sub)
	}

	// The repeat GET is a HIT of the same page.
	resp, body = get(t, srv, "/")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("second listing GET Cached-Status = %q, want HIT", got)
	}
	if string(body) != page {
		t.Errorf("HIT listing differs from the MISS page:\n%s", body)
	}
}

func TestAutoindexHTMLEscapesAndTruncatesNames(t *testing.T) {
	// Names are HTML-escaped in the visible text and URL-path escaped in
	// the link; names longer than nginx's 50-char column truncate to 47
	// characters plus `..>` while the href keeps the full name.
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a&b <c>.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	longName := strings.Repeat("L", 55) + ".txt"
	if err := os.WriteFile(filepath.Join(root, longName), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv, _, _ := newAutoindexServer(t, indexServerOptions{mode: domain.IndexHTML, root: root})

	resp, body := get(t, srv, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: status = %d, want 200", resp.StatusCode)
	}
	page := string(body)
	if !strings.Contains(page, `href="a&amp;b%20%3Cc%3E.txt"`) {
		t.Errorf("special-character href not escaped as expected:\n%s", page)
	}
	if !strings.Contains(page, ">a&amp;b &lt;c&gt;.txt</a>") {
		t.Errorf("special-character display name not escaped as expected:\n%s", page)
	}
	if !strings.Contains(page, `<a href="`+longName+`">`) {
		t.Errorf("long-name href was truncated or missing:\n%s", page)
	}
	if !strings.Contains(page, ">"+strings.Repeat("L", 47)+"..&gt;</a> ") {
		t.Errorf("long-name display was not truncated to 47 chars + ..>:\n%s", page)
	}
}

func TestAutoindexRedirectsDirWithoutTrailingSlash(t *testing.T) {
	// nginx-era behavior in both listing modes: the slash-less form of
	// a directory 301-redirects to the slash form, with the query
	// riding along; the redirect target then lists.
	for _, mode := range []domain.IndexMode{domain.IndexHTML, domain.IndexJSON} {
		t.Run(string(mode), func(t *testing.T) {
			srv, _, _ := newAutoindexServer(t, indexServerOptions{mode: mode})

			noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}}
			resp, err := noRedirect.Get(srv.URL + "/dists?style=list")
			if err != nil {
				t.Fatalf("GET /dists: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusMovedPermanently {
				t.Fatalf("GET /dists: status = %d, want 301", resp.StatusCode)
			}
			if got := resp.Header.Get("Location"); got != "/dists/?style=list" {
				t.Errorf("Location = %q, want /dists/?style=list", got)
			}

			// Following the redirect serves the listing.
			resp, body := get(t, srv, "/dists")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("followed GET /dists: status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Request.URL.Path; got != "/dists/" {
				t.Errorf("followed GET landed on %q, want /dists/", got)
			}
			page := string(body)
			if mode == domain.IndexJSON {
				if !strings.Contains(page, `"name":"stable"`) {
					t.Errorf("json listing of /dists/ missing stable/:\n%s", page)
				}
			} else if !strings.Contains(page, ">stable/<") {
				t.Errorf("html listing of /dists/ missing stable/:\n%s", page)
			}

			// The root keeps its listing; a file's slash-less request
			// keeps serving the file, no redirect.
			resp, body = get(t, srv, "/apple.txt")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /apple.txt: status = %d, want 200 (files never redirect)", resp.StatusCode)
			}
			if string(body) != "an apple a day\n" {
				t.Errorf("file body = %q, want the origin bytes", body)
			}
		})
	}
}

func TestAutoindexDotfileHiddenFromListingButServedDirectly(t *testing.T) {
	// nginx behavior, explicitly: dotfiles never appear in listings,
	// yet a direct GET still serves them.
	for _, mode := range []domain.IndexMode{domain.IndexHTML, domain.IndexJSON} {
		t.Run(string(mode), func(t *testing.T) {
			srv, _, _ := newAutoindexServer(t, indexServerOptions{mode: mode})
			_, body := get(t, srv, "/")
			if strings.Contains(string(body), ".mirror-secret") {
				t.Errorf("%s listing leaks the dotfile:\n%s", mode, body)
			}
			resp, body := get(t, srv, "/.mirror-secret")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /.mirror-secret: status = %d, want 200", resp.StatusCode)
			}
			if string(body) != "operator secret\n" {
				t.Errorf("dotfile body = %q, want the origin bytes", body)
			}
		})
	}
}

func TestListingIsCachedAndRevalidatedOnDirMtime(t *testing.T) {
	// The ticket's machinery contract, end to end: a listing is
	// generated once (one ReadDir, zero opens) and stored as an entry;
	// repeat GETs are HITs whose validators are the directory's own
	// mtime; conditional requests work like on files (ServeContent
	// over the entry); and the listing refreshes exactly when the
	// directory's mtime moves — an added or removed file bumps it, an
	// in-place file edit does not (the spec's accepted cosmetic lag:
	// the row inside a listing may lag, the file GET is always
	// correct).
	root := copyFixtureRepo(t)
	srv, src, cache := newAutoindexServer(t, indexServerOptions{mode: domain.IndexJSON, root: root})
	poolMTime := fixtureMtimes["pool"]

	resp, body := get(t, srv, "/pool/")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("first listing GET Cached-Status = %q, want MISS", got)
	}
	if got := resp.Header.Get("Last-Modified"); got != poolMTime.UTC().Format(http.TimeFormat) {
		t.Errorf("Last-Modified = %q, want the directory mtime %q", got, poolMTime.UTC().Format(http.TimeFormat))
	}
	if got, want := resp.Header.Get("ETag"), fmt.Sprintf(`"%x-%x"`, poolMTime.Unix(), int64(len(body))); got != want {
		t.Errorf("ETag = %q, want %q (directory mtime and listing size)", got, want)
	}
	if got := src.readdirs.Load(); got != 1 {
		t.Fatalf("origin readdirs = %d, want 1 (the render)", got)
	}
	if got := src.opens.Load(); got != 0 {
		t.Fatalf("origin opens = %d, want 0 (listings never open a handle)", got)
	}
	if st := cache.Stats(); st.Entries != 1 || st.SyncFills != 1 {
		t.Fatalf("cache entries=%d syncFills=%d, want 1/1 (the listing fill)", st.Entries, st.SyncFills)
	}

	// The repeat GET is a HIT of the same bytes with no new sweep; the
	// revalidation is one cheap directory stat.
	resp, body2 := get(t, srv, "/pool/")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("second listing GET Cached-Status = %q, want HIT", got)
	}
	if string(body2) != string(body) {
		t.Error("HIT listing differs from the stored bytes")
	}
	if got := src.readdirs.Load(); got != 1 {
		t.Errorf("origin readdirs = %d, want 1 (the listing was served from RAM)", got)
	}
	if got, want := src.stats.Load(), int64(2); got != want { // the fill's stat plus the revalidation stat
		t.Errorf("origin stats = %d, want %d", got, want)
	}

	// A conditional GET against the listing's ETag is a 304, like on
	// files.
	req, _ := http.NewRequest("GET", srv.URL+"/pool/", nil)
	req.Header.Set("If-None-Match", resp.Header.Get("ETag"))
	cresp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("conditional GET: %v", err)
	}
	cresp.Body.Close()
	if cresp.StatusCode != http.StatusNotModified {
		t.Errorf("conditional GET status = %d, want 304", cresp.StatusCode)
	}

	// A file added to the directory bumps the directory's mtime: the
	// next GET is STALE and answers with a fresh listing.
	poolDir := filepath.Join(root, "pool")
	// Directory mtimes have filesystem-dependent granularity: on a
	// coarse-timestamp filesystem the add's bump and the remove's bump
	// can share one tick, making the remove look like a HIT. Pin each
	// change to a distinct mtime so revalidation is observable on any
	// filesystem.
	addMtime := poolMTime.Add(time.Hour)
	if err := os.WriteFile(filepath.Join(poolDir, "added.deb"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(poolDir, addMtime, addMtime); err != nil {
		t.Fatal(err)
	}
	resp, body = get(t, srv, "/pool/")
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Fatalf("GET after add Cached-Status = %q, want STALE", got)
	}
	if !strings.Contains(string(body), `"name":"added.deb"`) {
		t.Errorf("STALE listing does not name the added file:\n%s", body)
	}
	if got := src.readdirs.Load(); got != 2 {
		t.Errorf("origin readdirs = %d, want 2 (the re-render)", got)
	}
	if st := cache.Stats(); st.Stales != 1 {
		t.Errorf("stales = %d, want 1", st.Stales)
	}

	// Removing it bumps the mtime again: another STALE, the name gone.
	removeMtime := poolMTime.Add(2 * time.Hour)
	if err := os.Remove(filepath.Join(poolDir, "added.deb")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(poolDir, removeMtime, removeMtime); err != nil {
		t.Fatal(err)
	}
	resp, body = get(t, srv, "/pool/")
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Fatalf("GET after remove Cached-Status = %q, want STALE", got)
	}
	if strings.Contains(string(body), `"name":"added.deb"`) {
		t.Errorf("listing still names the removed file:\n%s", body)
	}

	// An in-place edit of a listed file does NOT move the directory's
	// mtime: the listing answers HIT with its cached row (cosmetic lag
	// by design), while the file's own GET refreshes (STALE). Warm both
	// the root listing and the file first so the HIT/STALE below answer
	// cached entries.
	resp, body = get(t, srv, "/")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("root warm-up Cached-Status = %q, want MISS", got)
	}
	rootAfterWarm := string(body)
	resp, _ = get(t, srv, "/apple.txt")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("apple warm-up Cached-Status = %q, want MISS", got)
	}
	apple := filepath.Join(root, "apple.txt")
	if err := os.WriteFile(apple, []byte("an apple a day, extended\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body = get(t, srv, "/")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("root listing after an in-place edit Cached-Status = %q, want HIT (dir mtime unchanged)", got)
	}
	if string(body) != rootAfterWarm {
		t.Errorf("root listing changed without a directory change:\n%s", body)
	}
	resp, _ = get(t, srv, "/apple.txt")
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Errorf("edited file GET Cached-Status = %q, want STALE (file GETs are always correct)", got)
	}
}

func TestDirRuleRevalidateNeverFreezesListingFreshness(t *testing.T) {
	// A `path_type: dir` rule demonstrably targets listings: with
	// `revalidate: never` the frozen listing answers HIT without even
	// the directory stat — after the tree under it changed — while
	// the files under the same prefix keep their per-hit freshness.
	root := copyFixtureRepo(t)
	srv, src, _ := newAutoindexServer(t, indexServerOptions{
		mode: domain.IndexJSON,
		root: root,
		specs: []domain.Rule{{Match: domain.MatchSpec{PathPrefix: "/dists/", PathType: domain.PathTypeDir},
			Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Never: true}}}},
	})

	resp, body := get(t, srv, "/dists/")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("warm-up GET Cached-Status = %q, want MISS", got)
	}
	if !strings.Contains(string(body), `"name":"stable"`) {
		t.Fatalf("warm-up listing does not name stable/:\n%s", body)
	}
	statsAfterWarm, readdirsAfterWarm := src.stats.Load(), src.readdirs.Load()

	// The tree under the frozen listing changes (a new file bumps the
	// directory mtime); the listing never notices — no stat, no sweep.
	if err := os.WriteFile(filepath.Join(root, "dists", "frozen-out.deb"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body = get(t, srv, "/dists/")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("frozen listing GET Cached-Status = %q, want HIT", got)
	}
	if strings.Contains(string(body), `"name":"frozen-out.deb"`) {
		t.Errorf("frozen listing picked up the change it promised to ignore:\n%s", body)
	}
	if got := src.stats.Load(); got != statsAfterWarm {
		t.Errorf("origin stats = %d, want %d (never revalidates skips even the dir stat)", got, statsAfterWarm)
	}
	if got := src.readdirs.Load(); got != readdirsAfterWarm {
		t.Errorf("origin readdirs = %d, want %d (no re-render)", got, readdirsAfterWarm)
	}

	// The files under the same prefix keep the global freshness
	// policy: warm, mutate in place, and the next GET is STALE with
	// the fresh bytes.
	resp, _ = get(t, srv, "/dists/stable/Release")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("file warm-up Cached-Status = %q, want MISS", got)
	}
	if err := os.WriteFile(filepath.Join(root, "dists", "stable", "Release"), []byte("post-sync Release body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, body = get(t, srv, "/dists/stable/Release")
	if got := resp.Header.Get("Cached-Status"); got != "STALE" {
		t.Fatalf("file GET after edit Cached-Status = %q, want STALE (files are never frozen)", got)
	}
	if string(body) != "post-sync Release body\n" {
		t.Errorf("file GET served %q, want the fresh origin bytes", body)
	}

	// The rule's `path_type: dir` is what aims it: the /pool/ listing
	// keeps per-hit revalidation — its directory stat runs on every
	// GET (the global TTL is 0).
	resp, _ = get(t, srv, "/pool/") // MISS
	statsAfterPool := src.stats.Load()
	resp, _ = get(t, srv, "/pool/")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("/pool/ GET Cached-Status = %q, want HIT", got)
	}
	if got := src.stats.Load(); got != statsAfterPool+1 {
		t.Errorf("origin stats = %d, want %d (unfrozen listings revalidate)", got, statsAfterPool+1)
	}
}

func TestDirRuleCacheNeverRegeneratesPerRequest(t *testing.T) {
	// A `cache: never` rule on listings is the pure-BYPASS listing:
	// every request sweeps the directory, nothing is stored, and the
	// response still describes the directory state it rendered.
	srv, src, cache := newAutoindexServer(t, indexServerOptions{
		mode: domain.IndexJSON,
		specs: []domain.Rule{{
			Match:   domain.MatchSpec{PathPrefix: "/pool/", PathType: domain.PathTypeDir},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		}},
	})

	for i := 0; i < 2; i++ {
		resp, body := get(t, srv, "/pool/")
		if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
			t.Fatalf("GET %d Cached-Status = %q, want BYPASS", i+1, got)
		}
		if !strings.Contains(string(body), `"name":"hello_1.0.deb"`) {
			t.Errorf("GET %d listing is not the rendered directory:\n%s", i+1, body)
		}
	}
	if got := src.readdirs.Load(); got != 2 {
		t.Errorf("origin readdirs = %d, want 2 (regenerated per request)", got)
	}
	if st := cache.Stats(); st.Entries != 0 || st.RuleNeverBypasses != 2 {
		t.Errorf("entries=%d never-bypasses=%d, want 0/2 (never stores, counts per response)", st.Entries, st.RuleNeverBypasses)
	}

	// Other listings cache normally: MISS then HIT, one sweep.
	resp, _ := get(t, srv, "/dists/")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("unruled listing Cached-Status = %q, want MISS", got)
	}
	resp, _ = get(t, srv, "/dists/")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("unruled repeat Cached-Status = %q, want HIT", got)
	}
	if got := src.readdirs.Load(); got != 3 {
		t.Errorf("origin readdirs = %d, want 3 (the never pair plus one ruled-out sweep)", got)
	}
}

func TestDirRuleCacheAlwaysForcesListingPastCutoff(t *testing.T) {
	// `cache: always` on a `path_type: dir` rule forces the generated
	// listing past the admission cutoff like it does for files: a
	// listing far over cache.max_entry_size is stored anyway and
	// answers MISS then HIT.
	srv, src, cache := newAutoindexServer(t, indexServerOptions{
		mode:         domain.IndexJSON,
		maxEntrySize: 8, // every listing is far over the cutoff
		specs: []domain.Rule{{
			Match:   domain.MatchSpec{PathPrefix: "/pool/", PathType: domain.PathTypeDir},
			Aspects: domain.Aspects{Cache: domain.CacheAlways},
		}},
	})

	resp, body := get(t, srv, "/pool/")
	if got := resp.Header.Get("Cached-Status"); got != "MISS" {
		t.Fatalf("forced listing Cached-Status = %q, want MISS (admitted despite the cutoff)", got)
	}
	if !strings.Contains(string(body), `"name":"hello_1.0.deb"`) {
		t.Errorf("forced listing is not the rendered directory:\n%s", body)
	}
	resp, _ = get(t, srv, "/pool/")
	if got := resp.Header.Get("Cached-Status"); got != "HIT" {
		t.Fatalf("second forced listing Cached-Status = %q, want HIT", got)
	}
	st := cache.Stats()
	if st.Entries != 1 {
		t.Errorf("entries = %d, want 1 (the forced listing)", st.Entries)
	}
	if st.RuleForcedAdmissions != 1 {
		t.Errorf("forced admissions = %d, want 1", st.RuleForcedAdmissions)
	}
	if got := src.readdirs.Load(); got != 1 {
		t.Errorf("origin readdirs = %d, want 1 (one render, then served from RAM)", got)
	}

	// Unruled listings stay over-cutoff: served, never stored.
	resp, _ = get(t, srv, "/dists/")
	if got := resp.Header.Get("Cached-Status"); got != "BYPASS" {
		t.Errorf("over-cutoff listing Cached-Status = %q, want BYPASS", got)
	}
	if st := cache.Stats(); st.Entries != 1 {
		t.Errorf("entries = %d, want 1 (the cutoff still binds unruled listings)", st.Entries)
	}
}

func TestListingStaysConfinedToRoot(t *testing.T) {
	// Listings answer with the same origin confinement as files: the
	// symlink that escapes the root never lists (nor redirects),
	// traversal-shaped paths 404, and a file's slash form stays 404.
	// The in-root symlink to a directory does what nginx does: it
	// lists through the link — confinement is about escaping, not
	// about in-root links.
	srv, _, _ := newAutoindexServer(t, indexServerOptions{mode: domain.IndexJSON, root: newFixtureRepo(t)})

	for _, p := range []string{
		"/outside/",     // symlink escaping the root, slash form
		"/outside",      // ...and slash-less: no redirect either
		"/../../etc/",   // traversal above root
		"/sub/../../",   // traversal that walks out of the tree
		"/file.txt/",    // a file's slash form
		"/alias/",       // an in-root symlink to a file
		"/no-such-dir/", // never existed
	} {
		resp, _ := get(t, srv, p)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want %d", p, resp.StatusCode, http.StatusNotFound)
		}
	}

	// The subdirectory does list, naming its file.
	resp, body := get(t, srv, "/sub/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /sub/: status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), `"name":"nested.txt"`) {
		t.Errorf("listing of /sub/ missing nested.txt:\n%s", body)
	}

	// The in-root symlink to a directory redirects to its slash form
	// (nginx behavior — the link behaves as the directory it is).
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := noRedirect.Get(srv.URL + "/sub")
	if err != nil {
		t.Fatalf("GET /sub: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/sub/" {
		t.Errorf("GET /sub: status=%d Location=%q, want 301 and /sub/", resp.StatusCode, resp.Header.Get("Location"))
	}
}
