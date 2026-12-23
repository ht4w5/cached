package fsorigin

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFileString(t *testing.T, o *Origin, name string) string {
	t.Helper()
	f, err := o.Open(name)
	if err != nil {
		t.Fatalf("Open(%q): %v", name, err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("ReadAll(%q): %v", name, err)
	}
	return string(data)
}

func TestAbsoluteInRootSymlinksServe(t *testing.T) {
	root := newRepo(t)
	if err := os.Symlink(filepath.Join(root, "file.bin"), filepath.Join(root, "abs-alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "abs-sub")); err != nil {
		t.Fatal(err)
	}
	o, err := New(root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer o.Close()

	if got := readFileString(t, o, "abs-alias"); got != "hello world" {
		t.Errorf("abs-alias content = %q, want %q", got, "hello world")
	}
	if got := readFileString(t, o, "abs-sub/nested.txt"); got != "nested" {
		t.Errorf("abs-sub/nested.txt content = %q, want %q", got, "nested")
	}
	st, err := o.Stat("abs-sub")
	if err != nil {
		t.Fatalf("Stat(abs-sub): %v", err)
	}
	if !st.IsDir {
		t.Error("Stat(abs-sub).IsDir = false, want true")
	}
	entries, err := o.ReadDir("abs-sub")
	if err != nil {
		t.Fatalf("ReadDir(abs-sub): %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "nested.txt" {
		t.Errorf("ReadDir(abs-sub) = %v, want [nested.txt]", entries)
	}
	// A trailing slash on a symlink to a file remains unservable.
	if _, err := o.Open("abs-alias/"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(abs-alias/) err = %v, want fs.ErrNotExist", err)
	}
}

func TestAbsoluteSymlinkLoopIsNotFound(t *testing.T) {
	root := newRepo(t)
	if err := os.Symlink(filepath.Join(root, "abs-loop-b"), filepath.Join(root, "abs-loop-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "abs-loop-a"), filepath.Join(root, "abs-loop-b")); err != nil {
		t.Fatal(err)
	}
	o, err := New(root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer o.Close()
	if _, err := o.Open("abs-loop-a"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(loop) err = %v, want fs.ErrNotExist", err)
	}
}

func TestAllowedPrefixSymlinksServe(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	spool0 := filepath.Join(base, "spool0")
	spool1 := filepath.Join(base, "spool1")
	spool0evil := filepath.Join(base, "spool0evil")
	other := filepath.Join(base, "other")

	writeTestFile(t, filepath.Join(spool0, "name", "pkg.deb"), "spool0 package")
	writeTestFile(t, filepath.Join(spool1, "other.iso"), "spool1 iso")
	writeTestFile(t, filepath.Join(spool0evil, "secret"), "must not serve")
	writeTestFile(t, filepath.Join(other, "secret"), "must not serve")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	// Absolute link into an allowed prefix.
	if err := os.Symlink(filepath.Join(spool0, "name"), filepath.Join(root, "name")); err != nil {
		t.Fatal(err)
	}
	// Relative link that climbs out of root into another allowed prefix.
	if err := os.Symlink("../spool0/name", filepath.Join(root, "relname")); err != nil {
		t.Fatal(err)
	}
	// A link inside one allowed prefix pointing into another allowed prefix.
	if err := os.Symlink(filepath.Join(spool1, "other.iso"), filepath.Join(spool0, "name", "cross.iso")); err != nil {
		t.Fatal(err)
	}
	// Prefix-boundary lookalike and wholly disallowed targets.
	if err := os.Symlink(filepath.Join(spool0evil, "secret"), filepath.Join(root, "lookalike")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "secret"), filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}

	o, err := New(root, spool0, spool1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer o.Close()

	if got := readFileString(t, o, "name/pkg.deb"); got != "spool0 package" {
		t.Errorf("name/pkg.deb content = %q, want %q", got, "spool0 package")
	}
	if got := readFileString(t, o, "relname/pkg.deb"); got != "spool0 package" {
		t.Errorf("relname/pkg.deb content = %q, want %q", got, "spool0 package")
	}
	if got := readFileString(t, o, "name/cross.iso"); got != "spool1 iso" {
		t.Errorf("name/cross.iso content = %q, want %q", got, "spool1 iso")
	}
	st, err := o.Stat("name")
	if err != nil {
		t.Fatalf("Stat(name): %v", err)
	}
	if !st.IsDir {
		t.Error("Stat(name).IsDir = false, want true")
	}
	entries, err := o.ReadDir("name")
	if err != nil {
		t.Fatalf("ReadDir(name): %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 2 {
		t.Errorf("ReadDir(name) = %v, want pkg.deb and cross.iso", names)
	}
	for _, name := range []string{"escape", "lookalike"} {
		if _, err := o.Open(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Open(%s) err = %v, want fs.ErrNotExist", name, err)
		}
	}
	// URL-path traversal into an allowed prefix is rejected even though
	// the resolved filesystem path would be under an allowed prefix.
	if _, err := o.Open("../spool0/name/pkg.deb"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("traversal into allowed prefix err = %v, want fs.ErrNotExist", err)
	}
}

func TestNewRejectsMissingAllowedPrefix(t *testing.T) {
	root := newRepo(t)
	if _, err := New(root, filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("New with missing allowed prefix: want error, got nil")
	}
}

// TestSymlinkedAllowedPrefixCanonicalTraversal covers an allowed prefix
// that is itself reached through a symlinked path: relative symlinks
// inside it must resolve from the canonical directory, not the configured
// alias spelling.
func TestSymlinkedAllowedPrefixCanonicalTraversal(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	real := filepath.Join(base, "real")
	realSpool0 := filepath.Join(real, "spool0")
	realSpool1 := filepath.Join(real, "spool1")
	aliasSpool0 := filepath.Join(base, "spool0")

	writeTestFile(t, filepath.Join(realSpool0, "name", "placeholder"), "x")
	writeTestFile(t, filepath.Join(realSpool1, "target.txt"), "canonical target")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSpool0, aliasSpool0); err != nil {
		t.Fatal(err)
	}
	// Link inside spool0/name climbs relative to the canonical parent
	// (/real) and lands in another allowed prefix (/real/spool1).
	if err := os.Symlink("../../spool1/target.txt", filepath.Join(realSpool0, "name", "up")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(aliasSpool0, "name"), filepath.Join(root, "name")); err != nil {
		t.Fatal(err)
	}

	o, err := New(root, aliasSpool0, realSpool1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer o.Close()
	if got := readFileString(t, o, "name/up"); got != "canonical target" {
		t.Errorf("name/up content = %q, want %q", got, "canonical target")
	}
}

// TestAbsoluteTargetThroughSymlinkedAncestor covers a physically allowed
// target whose spelling traverses an unrelated symlinked ancestor outside
// the allowed prefixes: canonical mapping must still land on the allowed
// mount instead of rejecting the spelling.
func TestAbsoluteTargetThroughSymlinkedAncestor(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	disk := filepath.Join(base, "disk")
	spool := filepath.Join(disk, "spool0")
	alias := filepath.Join(base, "alias")

	writeTestFile(t, filepath.Join(spool, "pkg.deb"), "through alias")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(disk, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(alias, "spool0", "pkg.deb"), filepath.Join(root, "pkg")); err != nil {
		t.Fatal(err)
	}

	o, err := New(root, spool)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer o.Close()
	if got := readFileString(t, o, "pkg"); got != "through alias" {
		t.Errorf("pkg content = %q, want %q", got, "through alias")
	}
}
