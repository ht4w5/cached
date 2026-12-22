// Package fsorigin implements domain.FileSource over an os.Root, so all
// origin access is confined by construction: absolute names, traversal,
// and symlink escapes are rejected by the operating-system layer, never by
// string checks of our own.
package fsorigin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/ht4w5/cached/internal/domain"
)

// os.Root rejects escapes with unexported sentinel errors ("path escapes
// from parent", "empty path"). Capture their singletons once by probing a
// root with a guaranteed-escaping name, so classify can recognize them
// without matching on error strings. If the capture fails (it cannot on a
// normal filesystem), escapes fall through to the caller as-is.
var escapeErr = captureEscapeErr()

func captureEscapeErr() error {
	r, err := os.OpenRoot(".")
	if err != nil {
		return nil
	}
	defer r.Close()
	// A leading separator always escapes, before any filesystem access.
	_, err = r.Stat("/sentinel-probe")
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return nil
}

// classify maps origin errors that mean "this name is not a servable
// origin file" to fs.ErrNotExist: missing paths, names rejected by root
// confinement (absolute, traversal, symlink escape, loops), invalid name
// shapes, trailing slashes on files, and paths the process may not read.
// Other errors (real I/O failures) pass through unchanged.
func classify(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist),
		errors.Is(err, fs.ErrInvalid),
		errors.Is(err, fs.ErrPermission),
		errors.Is(err, syscall.ENOTDIR),
		errors.Is(err, syscall.ELOOP),
		escapeErr != nil && errors.Is(err, escapeErr):
		return fs.ErrNotExist
	default:
		return err
	}
}

// Origin is a domain.FileSource backed by one fixed repository directory.
type Origin struct {
	root *os.Root
}

// compile-time interface check.
var _ domain.FileSource = (*Origin)(nil)

// New opens the repository root. The directory must exist.
func New(path string) (*Origin, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open origin root %s: %w", path, err)
	}
	return &Origin{root: root}, nil
}

// Close releases the origin's root directory handle.
func (o *Origin) Close() error {
	return o.root.Close()
}

// name maps a root-relative name to os.Root's language. The empty name
// refers to the root directory itself (".").
func name(n string) string {
	if n == "" {
		return "."
	}
	return n
}

func (o *Origin) Open(n string) (domain.File, error) {
	f, err := o.root.Open(name(n))
	if err != nil {
		return nil, classify(err)
	}
	return file{f}, nil
}

func (o *Origin) Stat(n string) (domain.FileStat, error) {
	fi, err := o.root.Stat(name(n))
	if err != nil {
		return domain.FileStat{}, classify(err)
	}
	return statOf(fi), nil
}

func (o *Origin) ReadDir(n string) ([]fs.DirEntry, error) {
	entries, err := o.root.FS().(fs.ReadDirFS).ReadDir(name(n))
	if err != nil {
		return nil, classify(err)
	}
	return entries, nil
}

// file adapts *os.File to domain.File: the handle's own Stat describes the
// opened file, so served metadata always matches the streamed bytes.
type file struct{ *os.File }

var _ domain.File = file{}

func (f file) Stat() (domain.FileStat, error) {
	fi, err := f.File.Stat()
	if err != nil {
		return domain.FileStat{}, classify(err)
	}
	return statOf(fi), nil
}

func statOf(fi os.FileInfo) domain.FileStat {
	return domain.FileStat{
		Size:    fi.Size(),
		ModTime: fi.ModTime(),
		IsDir:   fi.IsDir(),
	}
}
