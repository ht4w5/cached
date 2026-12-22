package fsorigin

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

// newRepo creates a fixture repository:
//
//	file.bin   "hello world" (11 bytes)
//	sub/       directory containing nested.txt
//	alias      symlink to file.bin (in-root)
//	loop-a     symlink loop a -> b -> a
func newRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("file.bin", "hello world")
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("sub/nested.txt", "nested")
	if err := os.Symlink("file.bin", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop-b", filepath.Join(root, "loop-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop-a", filepath.Join(root, "loop-b")); err != nil {
		t.Fatal(err)
	}
	return root
}

func newOrigin(t *testing.T) *Origin {
	t.Helper()
	o, err := New(newRepo(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { o.Close() })
	return o
}

func TestNewRejectsMissingRoot(t *testing.T) {
	if _, err := New(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("New with missing root: want error, got nil")
	}
}

func TestOpenReadsFileContent(t *testing.T) {
	o := newOrigin(t)
	f, err := o.Open("file.bin")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(data) != "hello world" {
		t.Fatalf("content = %q, want %q", data, "hello world")
	}
}

func TestOpenFileStatReportsSizeAndSeeks(t *testing.T) {
	o := newOrigin(t)
	f, err := o.Open("file.bin")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.IsDir {
		t.Error("Stat.IsDir = true, want false")
	}
	if st.Size != int64(len("hello world")) {
		t.Errorf("Stat.Size = %d, want %d", st.Size, len("hello world"))
	}
	// Seek is required for Range support on the serving path.
	if _, err := f.Seek(6, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll after seek: %v", err)
	}
	if string(data) != "world" {
		t.Errorf("content after seek = %q, want %q", data, "world")
	}
}

// notFound asserts err classifies as a missing/confined path.
func notFound(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want fs.ErrNotExist match, got %v", err)
	}
}

func TestOpenMissingPathIsNotFound(t *testing.T) {
	o := newOrigin(t)
	_, err := o.Open("missing.bin")
	notFound(t, err)
}

func TestOpenConfinementIsNotFound(t *testing.T) {
	o := newOrigin(t)
	for _, name := range []string{
		"/etc/passwd",       // absolute
		"../file.bin",       // traversal above root
		"escape/passwd",     // (symlink escape covered below via repo outside root)
		"file.bin/",         // trailing slash on a file
		"loop-a",            // symlink loop
		"sub/missing/../x", // missing component before traversal
	} {
		_, err := o.Open(name)
		notFound(t, err)
	}
}

func TestOpenSymlinkEscapeIsNotFound(t *testing.T) {
	root := newRepo(t)
	// A symlink pointing outside the repository root.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	o, err := New(root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer o.Close()
	_, err = o.Open("outside/secret")
	notFound(t, err)
	// The symlink itself (a directory target) does not resolve to a file.
	_, err = o.Open("outside")
	notFound(t, err)
}

func TestOpenRootAndDirectories(t *testing.T) {
	o := newOrigin(t)
	// The empty name refers to the root directory itself.
	f, err := o.Open("")
	if err != nil {
		t.Fatalf("Open(\"\"): %v", err)
	}
	st, err := f.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	f.Close()
	if !st.IsDir {
		t.Error("root Stat.IsDir = false, want true")
	}

	f, err = o.Open("sub")
	if err != nil {
		t.Fatalf("Open(\"sub\"): %v", err)
	}
	st, err = f.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	f.Close()
	if !st.IsDir {
		t.Error("sub Stat.IsDir = false, want true")
	}
}

func TestOpenInRootSymlinkServes(t *testing.T) {
	o := newOrigin(t)
	f, err := o.Open("alias")
	if err != nil {
		t.Fatalf("Open(\"alias\"): %v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.Size != int64(len("hello world")) {
		t.Errorf("Stat.Size = %d, want %d", st.Size, len("hello world"))
	}
}

func TestStatReportsOriginMetadata(t *testing.T) {
	repo := newRepo(t)
	wantMod := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(repo, "file.bin"), wantMod, wantMod); err != nil {
		t.Fatal(err)
	}
	o, err := New(repo)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { o.Close() })
	st, err := o.Stat("file.bin")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.IsDir {
		t.Error("Stat.IsDir = true, want false")
	}
	if st.Size != int64(len("hello world")) {
		t.Errorf("Stat.Size = %d, want %d", st.Size, len("hello world"))
	}
	if !st.ModTime.Equal(wantMod) {
		t.Errorf("Stat.ModTime = %v, want %v", st.ModTime, wantMod)
	}
}

func TestStatConfinementAndMissingAreNotFound(t *testing.T) {
	o := newOrigin(t)
	for _, name := range []string{"missing.bin", "/etc/passwd", "../x", "loop-a", ""} {
		_, err := o.Stat(name)
		if name == "" {
			// The root directory exists; Stat("") reports it as a directory.
			if err != nil {
				t.Fatalf("Stat(%q): %v", name, err)
			}
			continue
		}
		notFound(t, err)
	}
	st, err := o.Stat("")
	if err != nil {
		t.Fatalf("Stat(\"\"): %v", err)
	}
	if !st.IsDir {
		t.Error(`Stat("") .IsDir = false, want true`)
	}
}

func TestStatDotNamesRoot(t *testing.T) {
	o := newOrigin(t)
	st, err := o.Stat(".")
	if err != nil {
		t.Fatalf("Stat(\".\"): %v", err)
	}
	if !st.IsDir {
		t.Error(`Stat(".") .IsDir = false, want true`)
	}
}

func TestReadDirListsDirectory(t *testing.T) {
	o := newOrigin(t)
	for _, dir := range []string{"", ".", "sub"} {
		entries, err := o.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%q): %v", dir, err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		switch dir {
		case "", ".":
			want := []string{"alias", "file.bin", "loop-a", "loop-b", "sub"}
			if len(names) != len(want) {
				t.Fatalf("ReadDir(%q) = %v, want %v", dir, names, want)
			}
			for _, w := range want {
				if !slicesContains(names, w) {
					t.Fatalf("ReadDir(%q) missing %q: %v", dir, w, names)
				}
			}
			for _, e := range entries {
				if e.Name() == "sub" && !e.IsDir() {
					t.Error("sub entry not reported as dir")
				}
			}
		case "sub":
			if len(names) != 1 || names[0] != "nested.txt" {
				t.Fatalf("ReadDir(\"sub\") = %v, want [nested.txt]", names)
			}
		}
	}
}

func TestReadDirMissingAndConfinedAreNotFound(t *testing.T) {
	o := newOrigin(t)
	for _, name := range []string{"missing", "../x", "/etc", "loop-a", "file.bin"} {
		_, err := o.ReadDir(name)
		notFound(t, err)
	}
}

func TestImplementsDomainFileSource(t *testing.T) {
	var _ domain.FileSource = (*Origin)(nil)
}

func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
