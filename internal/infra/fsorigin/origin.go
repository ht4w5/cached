// Package fsorigin implements domain.FileSource over a set of os.Roots.
// Normal paths are opened directly inside the repository root's os.Root.
// When a symlink leaves that root (Go's os.Root rejects absolute symlinks
// even when they point back inside), a component-wise resolver maps the
// target onto the repository root or a configured allowed prefix, and
// every actual filesystem operation still runs through that mount's
// os.Root. Path traversal and symlink escapes outside the configured
// root and allowed prefixes therefore remain impossible at the OS layer;
// path logic only selects which confined mount and relative name to use.
package fsorigin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

func isEscape(err error) bool {
	return escapeErr != nil && errors.Is(err, escapeErr)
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
		isEscape(err):
		return fs.ErrNotExist
	default:
		return err
	}
}

// mount is one confined directory tree: the repository root or an
// allowed prefix. canonical is its resolved absolute component path;
// aliases holds every configured and canonical spelling that names it.
type mount struct {
	root      *os.Root
	canonical components
	aliases   []components
}

// Origin is a domain.FileSource backed by one repository root plus
// optional allowed symlink-target prefixes.
type Origin struct {
	mounts        []*mount
	canonicalRoot components
}

// compile-time interface check.
var _ domain.FileSource = (*Origin)(nil)

// New opens the repository root and any additional allowed symlink-target
// prefixes. Every directory must exist. The root is the URL namespace;
// allowed prefixes are reachable only through symlinks, never directly.
func New(path string, allowedPrefixes ...string) (*Origin, error) {
	if path == "" {
		return nil, fmt.Errorf("open origin root : %w", fs.ErrNotExist)
	}
	o := &Origin{}
	byCanonical := make(map[string]int)
	addMount := func(m *mount, canonicalKey string) {
		if idx, ok := byCanonical[canonicalKey]; ok {
			_ = m.root.Close()
			o.mounts[idx].aliases = addAliasComponents(o.mounts[idx].aliases, m.aliases...)
			return
		}
		byCanonical[canonicalKey] = len(o.mounts)
		o.mounts = append(o.mounts, m)
	}

	rootMount, rootKey, err := openMount(path)
	if err != nil {
		return nil, fmt.Errorf("open origin root %s: %w", path, err)
	}
	addMount(rootMount, rootKey)
	o.canonicalRoot = rootMount.canonical

	for _, prefix := range allowedPrefixes {
		if prefix == "" {
			o.Close()
			return nil, fmt.Errorf("open allowed prefix: empty path")
		}
		m, key, err := openMount(prefix)
		if err != nil {
			o.Close()
			return nil, fmt.Errorf("open allowed prefix %s: %w", prefix, err)
		}
		addMount(m, key)
	}
	return o, nil
}

// openMount opens one confined directory and records both the configured
// absolute spelling and its canonical resolved spelling as aliases.
func openMount(prefix string) (*mount, string, error) {
	abs, err := filepath.Abs(prefix)
	if err != nil {
		return nil, "", err
	}
	abs = filepath.Clean(abs)
	r, err := os.OpenRoot(abs)
	if err != nil {
		return nil, "", err
	}
	canonical := abs
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		canonical = filepath.Clean(resolved)
	}
	m := &mount{
		root:      r,
		canonical: splitAbsPath(canonical),
		aliases:   addAliases(nil, abs, canonical),
	}
	return m, canonical, nil
}

// Close releases every open root directory handle.
func (o *Origin) Close() error {
	var first error
	for _, m := range o.mounts {
		if err := m.root.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// performAt runs one confined origin operation: the fast path uses the
// repository root's os.Root directly; on an escape error it resolves the
// symlink chain onto an allowed mount and retries there.
func performAt[T any](o *Origin, n string, op func(*os.Root, string) (T, error)) (T, error) {
	out, err := op(o.mounts[0].root, rootName(n))
	if err == nil {
		return out, nil
	}
	var zero T
	if !isEscape(err) {
		return zero, classify(err)
	}
	target, err := o.resolveSymlinks(n)
	if err != nil {
		return zero, err
	}
	out, err = op(o.mounts[target.mount].root, rootName(target.relativePath()))
	if err != nil {
		return zero, classify(err)
	}
	return out, nil
}

// rootName maps a root-relative name to os.Root's language. The empty
// name refers to the mount root itself (".").
func rootName(n string) string {
	if n == "" {
		return "."
	}
	return n
}

func (o *Origin) Open(n string) (domain.File, error) {
	return performAt(o, n, func(r *os.Root, rel string) (domain.File, error) {
		f, err := r.Open(rel)
		if err != nil {
			return nil, err
		}
		return file{f}, nil
	})
}

func (o *Origin) Stat(n string) (domain.FileStat, error) {
	return performAt(o, n, func(r *os.Root, rel string) (domain.FileStat, error) {
		fi, err := r.Stat(rel)
		if err != nil {
			return domain.FileStat{}, err
		}
		return statOf(fi), nil
	})
}

func (o *Origin) ReadDir(n string) ([]fs.DirEntry, error) {
	return performAt(o, n, func(r *os.Root, rel string) ([]fs.DirEntry, error) {
		f, err := r.Open(rel)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return f.ReadDir(-1)
	})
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
