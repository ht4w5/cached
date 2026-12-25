package fsorigin

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestSymlinkEscapesFromAllowedPrefixesStayNotFound pins confinement for
// symlinks nested inside allowed prefixes and for escapes using relative
// targets or absolute targets with traversal components.
func TestSymlinkEscapesFromAllowedPrefixesStayNotFound(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	allowed := filepath.Join(base, "allowed")
	inside := filepath.Join(allowed, "inside")
	outside := filepath.Join(base, "outside")
	lookalike := filepath.Join(base, "allowed-evil")
	for _, d := range []string{root, inside, outside, lookalike} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(inside, "valid"), "allowed")
	writeTestFile(t, filepath.Join(outside, "secret"), "secret")
	writeTestFile(t, filepath.Join(lookalike, "secret"), "lookalike secret")
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(inside, "escape-abs")); err != nil {
		t.Fatal(err)
	}
	relFromInside, err := filepath.Rel(inside, filepath.Join(outside, "secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(relFromInside, filepath.Join(inside, "escape-rel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(allowed, "inside"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "escape-abs")); err != nil {
		t.Fatal(err)
	}
	relFromRoot, err := filepath.Rel(root, filepath.Join(outside, "secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(relFromRoot, filepath.Join(root, "escape-rel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(allowed, "inside", "..", "..", "outside", "secret"), filepath.Join(root, "escape-traversal")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(lookalike, "secret"), filepath.Join(root, "lookalike")); err != nil {
		t.Fatal(err)
	}

	o, err := New(root, allowed)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer o.Close()

	for _, name := range []string{
		"escape-abs",
		"escape-rel",
		"escape-traversal",
		"lookalike",
		"link/escape-abs",
		"link/escape-rel",
	} {
		if _, err := o.Open(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Open(%q) err = %v, want fs.ErrNotExist", name, err)
		}
		if _, err := o.Stat(name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat(%q) err = %v, want fs.ErrNotExist", name, err)
		}
	}
	if _, err := o.Open("link/escape-abs/"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(link/escape-abs/) err = %v, want fs.ErrNotExist", err)
	}
	if _, err := o.ReadDir("link/escape-abs"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReadDir(link/escape-abs) err = %v, want fs.ErrNotExist", err)
	}
	if got := readFileString(t, o, "link/valid"); got != "allowed" {
		t.Errorf("link/valid content = %q, want allowed", got)
	}
}

// TestOriginSymlinkSwapStaysConfined pins the resolver's TOCTOU
// guarantee: concurrent symlink swaps between an allowed mount and
// outside targets can only yield allowed content or not-found, never an
// escape — including relative links inside a mount and absolute targets
// through a symlinked ancestor mapped with EvalSymlinks.
func TestOriginSymlinkSwapStaysConfined(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	allowed := filepath.Join(base, "allowed")
	secret := filepath.Join(base, "secret")
	real := filepath.Join(base, "real")
	evil := filepath.Join(base, "evil")
	dirs := []string{
		root, allowed, secret, real, evil,
		filepath.Join(allowed, "inner"), filepath.Join(secret, "inner"),
		filepath.Join(real, "spool"), filepath.Join(evil, "spool"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(allowed, "payload"), "ALLOWED")
	writeTestFile(t, filepath.Join(secret, "payload"), "SECRET!!")
	writeTestFile(t, filepath.Join(allowed, "inner", "payload"), "ALLOWED")
	writeTestFile(t, filepath.Join(secret, "inner", "payload"), "SECRET!!")
	writeTestFile(t, filepath.Join(real, "spool", "payload"), "ALLOWED")
	writeTestFile(t, filepath.Join(evil, "spool", "payload"), "SECRET!!")
	writeTestFile(t, filepath.Join(secret, "topsecret"), "SECRET-FILE")
	writeTestFile(t, filepath.Join(secret, "inner", "topsecret"), "SECRET-FILE")

	link := filepath.Join(root, "link")
	innerLink := filepath.Join(allowed, "innerlink")
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(allowed, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../inner", innerLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(alias, "spool", "payload"), filepath.Join(root, "via-alias")); err != nil {
		t.Fatal(err)
	}

	o, err := New(root, allowed, filepath.Join(real, "spool"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer o.Close()

	relFromAllowed, err := filepath.Rel(allowed, filepath.Join(secret, "inner"))
	if err != nil {
		t.Fatal(err)
	}
	var swapped atomic.Int64
	stop := make(chan struct{})
	var swappers sync.WaitGroup
	swap := func(link string, targets ...string) {
		swappers.Add(1)
		go func() {
			defer swappers.Done()
			tmp := link + ".next"
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = os.Remove(tmp)
				if err := os.Symlink(targets[i%len(targets)], tmp); err != nil {
					return
				}
				if err := os.Rename(tmp, link); err == nil {
					swapped.Add(1)
				}
			}
		}()
	}
	swap(link, allowed, secret, "../allowed", "../secret")
	swap(innerLink, "inner", relFromAllowed, filepath.Join(secret, "inner"))
	swap(alias, real, evil, "real", "evil")
	// Let at least one swap land before readers begin.
	for swapped.Load() == 0 {
	}
	defer func() {
		close(stop)
		swappers.Wait()
	}()

	var hits atomic.Int64
	errCh := make(chan error, 32)
	report := func(err error) {
		if err == nil {
			return
		}
		select {
		case errCh <- err:
		default:
		}
	}
	checkRead := func(name string) {
		f, err := o.Open(name)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				report(err)
			}
			return
		}
		data, rerr := io.ReadAll(f)
		f.Close()
		if rerr != nil {
			if !errors.Is(rerr, fs.ErrNotExist) {
				report(rerr)
			}
			return
		}
		if string(data) != "ALLOWED" {
			report(errors.New("escaped content: " + string(data)))
			return
		}
		hits.Add(1)
	}
	checkStat := func(name string) {
		st, err := o.Stat(name)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				report(err)
			}
			return
		}
		if st.Size != int64(len("ALLOWED")) {
			report(errors.New("escaped stat size"))
		}
	}
	checkDir := func(name string) {
		entries, err := o.ReadDir(name)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				report(err)
			}
			return
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), "topsecret") {
				report(errors.New("escaped directory listing"))
				return
			}
		}
	}

	var readers sync.WaitGroup
	for i := 0; i < 6; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for j := 0; j < 250; j++ {
				for _, name := range []string{
					"link/payload",
					"link/inner/payload",
					"link/innerlink/payload",
					"via-alias",
				} {
					checkRead(name)
					checkStat(name)
				}
				checkDir("link")
				checkDir("link/inner")
			}
		}()
	}
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if hits.Load() == 0 {
		t.Fatal("no successful reads: the race test did not exercise the allowed path")
	}
}
