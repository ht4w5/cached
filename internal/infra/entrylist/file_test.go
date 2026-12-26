package entrylist_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/entrylist"
)

func TestStoreRoundTripPreservesOrderAndEscaping(t *testing.T) {
	path := filepath.Join(t.TempDir(), "entries.jsonl")
	store := entrylist.New(path)
	keys := []string{
		"dists/Release",
		"pool/main/a/app_1.0_amd64.deb",
		"pool/unicode/日本語.deb",
		"pool/odd/with\nnewline\tand\"quote\"\\.deb",
		`back\slash`,
	}
	if err := store.Save(keys); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, keys) {
		t.Errorf("Load = %q, want %q", got, keys)
	}
	if got := store.Path(); got != path {
		t.Errorf("Path = %q, want %q", got, path)
	}
	// No temp files left beside the final list.
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".entries.jsonl.tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("temp files left after Save: %v", matches)
	}
}

func TestStoreLoadEmptyListRoundTrips(t *testing.T) {
	store := entrylist.New(filepath.Join(t.TempDir(), "entries.jsonl"))
	if err := store.Save(nil); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("Load empty = %q, want no keys", got)
	}
}

func TestStoreLoadMissingIsNotFound(t *testing.T) {
	store := entrylist.New(filepath.Join(t.TempDir(), "absent.jsonl"))
	_, err := store.Load()
	if err == nil {
		t.Fatal("Load missing list succeeded, want error")
	}
	if !errors.Is(err, domain.ErrEntryListNotFound) {
		t.Errorf("Load missing err = %v, want domain.ErrEntryListNotFound", err)
	}
}

func TestStoreLoadRejectsCorruptFiles(t *testing.T) {
	cases := map[string]string{
		"empty":           "",
		"bad header":      "not json\n",
		"unknown version": `{"version":99}` + "\n\"a\"\n",
		"truncated key":   `{"version":1}` + "\n\"abc",
		"non-string key":  `{"version":1}` + "\n42\n",
		"trailing junk":   `{"version":1}` + "\n\"a\"\n{bad}\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "entries.jsonl")
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := entrylist.New(path).Load()
			if err == nil {
				t.Fatal("Load corrupt list succeeded, want error")
			}
			if !strings.Contains(err.Error(), path) {
				t.Errorf("error = %q, want it to name the path %q", err, path)
			}
		})
	}
}

func TestStoreFailedSavePreservesOldList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "entries.jsonl")
	store := entrylist.New(path)
	oldKeys := []string{"old/a", "old/b"}
	if err := store.Save(oldKeys); err != nil {
		t.Fatalf("initial Save: %v", err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	if err := store.Save([]string{"new/a"}); err == nil {
		t.Fatal("Save into read-only directory succeeded, want error")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load after failed Save: %v", err)
	}
	if !reflect.DeepEqual(got, oldKeys) {
		t.Errorf("Load after failed Save = %q, want old keys %q", got, oldKeys)
	}
}

func TestStoreSaveReplacesExistingList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "entries.jsonl")
	store := entrylist.New(path)
	if err := store.Save([]string{"a", "b", "c"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save([]string{"x"}); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"x"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Load after replace = %q, want %q", got, want)
	}
}

func TestStoreEmptyPathErrors(t *testing.T) {
	store := entrylist.New("")
	if _, err := store.Load(); err == nil {
		t.Error("Load with empty path succeeded, want error")
	}
	if err := store.Save([]string{"a"}); err == nil {
		t.Error("Save with empty path succeeded, want error")
	}
}
