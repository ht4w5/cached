// Package fsorigin implements domain.FileSource over a set of os.Roots,
// so all origin access is confined by construction: absolute names,
// traversal, and symlink escapes are rejected by the operating-system
// layer, never by string checks of our own. Symlinks may resolve into
// the repository root or into any explicitly allowed path prefix.
package fsorigin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ht4w5/cached/internal/domain"
)

// maxSymlinkHops mirrors Linux's usual symlink chain limit so a loop
// classifies as not-found instead of spinning forever.
const maxSymlinkHops = 40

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
// allowed symlink-target prefix. aliases holds the absolute component
// spellings (configured and canonical) that name this mount's root.
type mount struct {
	root      *os.Root
	canonical []string // canonical absolute components of the mount root
	aliases   [][]string
}

// Origin is a domain.FileSource backed by one repository root plus
// optional allowed symlink-target prefixes.
type Origin struct {
	mounts    []*mount
	rootAlias []string // canonical absolute component path of the root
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

	add := func(prefix string, isRoot bool) error {
		abs, err := filepath.Abs(prefix)
		if err != nil {
			return err
		}
		abs = filepath.Clean(abs)
		r, err := os.OpenRoot(abs)
		if err != nil {
			if isRoot {
				return fmt.Errorf("open origin root %s: %w", prefix, err)
			}
			return fmt.Errorf("open allowed prefix %s: %w", prefix, err)
		}
		canonical := abs
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			canonical = filepath.Clean(resolved)
		}
		aliases := addAliases(nil, abs, canonical)
		if idx, ok := byCanonical[canonical]; ok {
			_ = r.Close()
			o.mounts[idx].aliases = addAliasComponents(o.mounts[idx].aliases, aliases...)
			if isRoot {
				o.rootAlias = splitAbs(canonical)
			}
			return nil
		}
		idx := len(o.mounts)
		o.mounts = append(o.mounts, &mount{
			root:      r,
			canonical: splitAbs(canonical),
			aliases:   aliases,
		})
		byCanonical[canonical] = idx
		if isRoot {
			o.rootAlias = splitAbs(canonical)
		}
		return nil
	}

	if err := add(path, true); err != nil {
		o.Close()
		return nil, err
	}
	for _, prefix := range allowedPrefixes {
		if prefix == "" {
			o.Close()
			return nil, fmt.Errorf("open allowed prefix: empty path")
		}
		if err := add(prefix, false); err != nil {
			o.Close()
			return nil, err
		}
	}
	return o, nil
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

// splitAbs splits an absolute cleaned path into its components; the
// filesystem root itself is the empty component list.
func splitAbs(p string) []string {
	p = filepath.Clean(p)
	if p == "/" || p == "." || p == "" {
		return nil
	}
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func sameComponents(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func addAliasComponents(aliases [][]string, more ...[]string) [][]string {
	for _, alias := range more {
		dup := false
		for _, existing := range aliases {
			if sameComponents(existing, alias) {
				dup = true
				break
			}
		}
		if !dup {
			aliases = append(aliases, alias)
		}
	}
	return aliases
}

func addAliases(aliases [][]string, paths ...string) [][]string {
	for _, p := range paths {
		aliases = addAliasComponents(aliases, splitAbs(p))
	}
	return aliases
}

// match reports the longest mount alias that prefixes stack, with the
// stack-relative path inside that mount.
func (o *Origin) match(stack []string) (int, []string, bool) {
	best, bestLen := -1, -1
	for i, m := range o.mounts {
		for _, alias := range m.aliases {
			if len(alias) > len(stack) || len(alias) <= bestLen {
				continue
			}
			ok := true
			for j := range alias {
				if stack[j] != alias[j] {
					ok = false
					break
				}
			}
			if ok {
				best = i
				bestLen = len(alias)
			}
		}
	}
	if best < 0 {
		return -1, nil, false
	}
	return best, stack[bestLen:], true
}

// isAliasPrefix reports whether stack is a proper lexical prefix of some
// allowed mount alias (a path still being built toward an allowed root).
func (o *Origin) isAliasPrefix(stack []string) bool {
	for _, m := range o.mounts {
		for _, alias := range m.aliases {
			if len(stack) >= len(alias) {
				continue
			}
			ok := true
			for j := range stack {
				if stack[j] != alias[j] {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

func (o *Origin) stackAllowed(stack []string) bool {
	if _, _, ok := o.match(stack); ok {
		return true
	}
	return o.isAliasPrefix(stack)
}

// resolve expands symlinks by hand through confined Root operations and
// returns the mount index and root-relative path of the final target.
// Absolute symlink targets are mapped onto an allowed mount alias;
// targets outside every allowed prefix are rejected. The resolver only
// ever Lstat/Readlinks through a mount's os.Root, so the unconfined host
// tree is never touched.
func (o *Origin) resolve(name string) (int, string, error) {
	if strings.HasPrefix(name, "/") {
		return 0, "", fs.ErrNotExist
	}
	// The original URL-relative name must not climb above the root; a
	// symlink target is allowed to climb because it is resolved against
	// the filesystem path it names.
	depth := 0
	for _, c := range strings.Split(name, "/") {
		switch c {
		case "", ".":
		case "..":
			if depth == 0 {
				return 0, "", fs.ErrNotExist
			}
			depth--
		default:
			depth++
		}
	}

	stack := append([]string(nil), o.rootAlias...)
	pending := strings.Split(name, "/")
	hops := 0
	for len(pending) > 0 {
		c := pending[0]
		pending = pending[1:]
		switch c {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return 0, "", fs.ErrNotExist
			}
			stack = stack[:len(stack)-1]
			if !o.stackAllowed(stack) {
				return 0, "", fs.ErrNotExist
			}
			continue
		}

		candidate := make([]string, len(stack)+1)
		copy(candidate, stack)
		candidate[len(stack)] = c
		mi, rel, under := o.match(candidate)
		if !under {
			if !o.isAliasPrefix(candidate) {
				return 0, "", fs.ErrNotExist
			}
			stack = candidate
			continue
		}
		m := o.mounts[mi]
		// Normalize the virtual stack to the mount's canonical spelling:
		// an absolute target may have named the mount through a symlinked
		// configured alias, but relative symlinks inside the mount must
		// resolve from the real filesystem location.
		canonicalCandidate := make([]string, 0, len(m.canonical)+len(rel))
		canonicalCandidate = append(canonicalCandidate, m.canonical...)
		canonicalCandidate = append(canonicalCandidate, rel...)
		if len(rel) == 0 {
			// The candidate is exactly a mount root: always a directory.
			stack = canonicalCandidate
			continue
		}
		relStr := strings.Join(rel, "/")
		fi, err := m.root.Lstat(relStr)
		if err != nil {
			return 0, "", classify(err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return 0, "", fs.ErrNotExist
			}
			target, err := m.root.Readlink(relStr)
			if err != nil {
				return 0, "", classify(err)
			}
			if strings.HasPrefix(target, "/") {
				stack = nil // absolute target restarts at filesystem root
			}
			// A relative target resolves against the link's parent,
			// which is already stack (c was never appended).
			parts := strings.Split(target, "/")
			next := make([]string, 0, len(parts)+len(pending))
			next = append(next, parts...)
			next = append(next, pending...)
			pending = next
			continue
		}
		// Every non-final component must be a directory; preserving
		// trailing empty components makes "file/" fail here too.
		if len(pending) > 0 && !fi.IsDir() {
			return 0, "", fs.ErrNotExist
		}
		stack = canonicalCandidate
	}

	mi, rel, under := o.match(stack)
	if !under {
		return 0, "", fs.ErrNotExist
	}
	return mi, strings.Join(rel, "/"), nil
}

// name maps a root-relative name to os.Root's language. The empty name
// refers to the mount root itself (".").
func name(n string) string {
	if n == "" {
		return "."
	}
	return n
}

func (o *Origin) Open(n string) (domain.File, error) {
	f, err := o.mounts[0].root.Open(name(n))
	if err == nil {
		return file{f}, nil
	}
	if !isEscape(err) {
		return nil, classify(err)
	}
	mi, rel, rerr := o.resolve(n)
	if rerr != nil {
		return nil, rerr
	}
	f, err = o.mounts[mi].root.Open(name(rel))
	if err != nil {
		return nil, classify(err)
	}
	return file{f}, nil
}

func (o *Origin) Stat(n string) (domain.FileStat, error) {
	fi, err := o.mounts[0].root.Stat(name(n))
	if err == nil {
		return statOf(fi), nil
	}
	if !isEscape(err) {
		return domain.FileStat{}, classify(err)
	}
	mi, rel, rerr := o.resolve(n)
	if rerr != nil {
		return domain.FileStat{}, rerr
	}
	fi, err = o.mounts[mi].root.Stat(name(rel))
	if err != nil {
		return domain.FileStat{}, classify(err)
	}
	return statOf(fi), nil
}

func (o *Origin) ReadDir(n string) ([]fs.DirEntry, error) {
	entries, err := readDirAt(o.mounts[0].root, name(n))
	if err == nil {
		return entries, nil
	}
	if !isEscape(err) {
		return nil, classify(err)
	}
	mi, rel, rerr := o.resolve(n)
	if rerr != nil {
		return nil, rerr
	}
	entries, err = readDirAt(o.mounts[mi].root, name(rel))
	if err != nil {
		return nil, classify(err)
	}
	return entries, nil
}

func readDirAt(r *os.Root, rel string) ([]fs.DirEntry, error) {
	f, err := r.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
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
