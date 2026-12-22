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
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// newAutoindexServer starts the real handler with autoindex enabled in
// the given mode, over root (the committed fixture copy when empty),
// with the given compiled rules and a ReadDir-counting origin.
func newAutoindexServer(t *testing.T, mode domain.IndexMode, specs []domain.Rule, root string) (*httptest.Server, *listingCountingSource, *memorycache.Cache) {
	t.Helper()
	if root == "" {
		root = copyFixtureRepo(t)
	}
	origin, err := fsorigin.New(root)
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	src := &listingCountingSource{FileSource: origin}
	ruleSet, err := rules.Compile(specs)
	if err != nil {
		t.Fatalf("rules.Compile: %v", err)
	}
	cache, err := memorycache.New(memorycache.Options{Cap: 1 << 20, Shards: 32})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	// revalidateTTL 0: every hit revalidates with a cheap origin stat,
	// so listing freshness is observable per request.
	files := app.NewFileServerWithAutoIndex(src, cache, 1<<30, 1<<30, 0, ruleSet, mode)
	srv := httptest.NewServer(NewHandler(files))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { drainLoaders(files) })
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
	srv, _, _ := newAutoindexServer(t, domain.IndexOff, nil, "")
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
	srv, src, _ := newAutoindexServer(t, domain.IndexJSON, nil, "")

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
