package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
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
// a fixture repository.
func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	origin, err := fsorigin.New(newFixtureRepo(t))
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	srv := httptest.NewServer(NewHandler(app.NewFileServer(origin)))
	t.Cleanup(srv.Close)
	return srv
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
