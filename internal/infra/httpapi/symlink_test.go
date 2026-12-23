package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// TestAllowedPrefixSymlinksServeEndToEnd pins the serving path through
// absolute symlinks into a configured allowed prefix: files and listings
// serve and cache normally, while targets outside every allowed prefix
// stay 404.
func TestAllowedPrefixSymlinksServeEndToEnd(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	spool := filepath.Join(base, "spool0")
	other := filepath.Join(base, "other")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(spool, "name"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spool, "name", "pkg.deb"), []byte("package bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(spool, "name"), filepath.Join(root, "name")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "secret"), filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}

	origin, err := fsorigin.New(root, spool)
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	cache, err := memorycache.New(memorycache.Options{Cap: 1 << 20, Shards: 32})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}
	files := app.NewFileServerWithAutoIndex(origin, cache, 1<<20, 1<<30, 0, nil, domain.IndexJSON)
	srv := httptest.NewServer(NewHandler(files))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { stopLoaders(files) })

	resp, err := srv.Client().Get(srv.URL + "/name/pkg.deb")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "package bytes" {
		t.Fatalf("GET /name/pkg.deb: status=%d body=%q, want 200 package bytes", resp.StatusCode, body)
	}
	resp, err = srv.Client().Get(srv.URL + "/name/pkg.deb")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Cached-Status") != "HIT" {
		t.Errorf("second GET Cached-Status = %q, want HIT", resp.Header.Get("Cached-Status"))
	}

	resp, err = srv.Client().Get(srv.URL + "/name/")
	if err != nil {
		t.Fatal(err)
	}
	listing, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(listing), `"name":"pkg.deb"`) {
		t.Fatalf("GET /name/: status=%d listing=%s, want 200 listing with pkg.deb", resp.StatusCode, listing)
	}

	resp, err = srv.Client().Get(srv.URL + "/escape")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /escape: status=%d, want 404", resp.StatusCode)
	}
}
