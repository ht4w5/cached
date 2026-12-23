package fsorigin

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
)

// maxSymlinkHops mirrors Linux's usual symlink chain limit so a loop
// classifies as not-found instead of spinning forever.
const maxSymlinkHops = 40

// components is an absolute filesystem path split into its components;
// the filesystem root itself is the empty component list.
type components []string

// splitAbsPath splits an absolute cleaned path into its components.
func splitAbsPath(p string) components {
	p = filepath.Clean(p)
	if p == "/" || p == "." || p == "" {
		return nil
	}
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil
	}
	return components(strings.Split(p, "/"))
}

func (c components) String() string {
	return strings.Join(c, "/")
}

func (c components) hasPrefix(prefix components) bool {
	if len(prefix) > len(c) {
		return false
	}
	return slices.Equal(c[:len(prefix)], prefix)
}

func (c components) equal(other components) bool {
	return slices.Equal(c, other)
}

func appendComponents(a, b components) components {
	out := make(components, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	return out
}

func appendComponent(a components, component string) components {
	out := make(components, len(a)+1)
	copy(out, a)
	out[len(a)] = component
	return out
}

// mountTarget is one resolved location: a mount index plus the path
// relative to that mount's root.
type mountTarget struct {
	mount int
	rel   components
}

func (t mountTarget) relativePath() string {
	return t.rel.String()
}

// addAliasComponents appends only aliases not already present.
func addAliasComponents(aliases []components, more ...components) []components {
	for _, alias := range more {
		dup := false
		for _, existing := range aliases {
			if existing.equal(alias) {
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

func addAliases(aliases []components, paths ...string) []components {
	for _, p := range paths {
		aliases = addAliasComponents(aliases, splitAbsPath(p))
	}
	return aliases
}

// matchMount reports the longest mount alias that prefixes path, with the
// path-relative components inside that mount.
func (o *Origin) matchMount(path components) (mountTarget, bool) {
	best := mountTarget{mount: -1}
	bestLen := -1
	for i, m := range o.mounts {
		for _, alias := range m.aliases {
			if len(alias) > len(path) || len(alias) <= bestLen {
				continue
			}
			if !path.hasPrefix(alias) {
				continue
			}
			best = mountTarget{mount: i, rel: path[len(alias):]}
			bestLen = len(alias)
		}
	}
	if best.mount < 0 {
		return mountTarget{}, false
	}
	return best, true
}

// isAliasPrefix reports whether path is a proper lexical prefix of some
// allowed mount alias: a path still being built toward an allowed root.
func (o *Origin) isAliasPrefix(path components) bool {
	for _, m := range o.mounts {
		for _, alias := range m.aliases {
			if len(path) >= len(alias) {
				continue
			}
			if alias.hasPrefix(path) {
				return true
			}
		}
	}
	return false
}

func (o *Origin) startsWithAlias(path components) bool {
	_, ok := o.matchMount(path)
	return ok
}

func (o *Origin) pathAllowed(path components) bool {
	return o.startsWithAlias(path) || o.isAliasPrefix(path)
}

// resolveSymlinks expands symlinks by hand through confined Root
// operations and returns the mount and root-relative path of the final
// target. Absolute symlink targets map onto an allowed mount alias;
// targets outside every allowed prefix are rejected. Apart from
// filepath.EvalSymlinks translating an unrelated absolute target spelling
// to a canonical path (metadata only), the resolver only ever
// Lstat/Readlinks through a mount's os.Root and never opens unconfined
// host content.
func (o *Origin) resolveSymlinks(input string) (mountTarget, error) {
	if strings.HasPrefix(input, "/") {
		return mountTarget{}, fs.ErrNotExist
	}
	if !relativeDepthOK(input) {
		return mountTarget{}, fs.ErrNotExist
	}

	resolved := append(components(nil), o.canonicalRoot...)
	remaining := strings.Split(input, "/")
	hops := 0
	for len(remaining) > 0 {
		component := remaining[0]
		remaining = remaining[1:]
		switch component {
		case "", ".":
			continue
		case "..":
			if len(resolved) == 0 {
				return mountTarget{}, fs.ErrNotExist
			}
			resolved = resolved[:len(resolved)-1]
			// A temporarily outside prefix is safe: no filesystem access
			// happens until the path matches an allowed mount again.
			if !o.pathAllowed(resolved) {
				return mountTarget{}, fs.ErrNotExist
			}
			continue
		}

		candidate := appendComponent(resolved, component)
		target, underMount := o.matchMount(candidate)
		if !underMount {
			if !o.isAliasPrefix(candidate) {
				return mountTarget{}, fs.ErrNotExist
			}
			resolved = candidate
			continue
		}
		m := o.mounts[target.mount]
		// Normalize to the mount's canonical spelling: an absolute target
		// may name the mount through a symlinked configured alias, but
		// relative symlinks inside the mount resolve from its real path.
		canonical := appendComponents(m.canonical, target.rel)
		if len(target.rel) == 0 {
			// The candidate is exactly a mount root: always a directory.
			resolved = canonical
			continue
		}
		relStr := target.rel.String()
		fi, err := m.root.Lstat(relStr)
		if err != nil {
			return mountTarget{}, classify(err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return mountTarget{}, fs.ErrNotExist
			}
			linkTarget, err := m.root.Readlink(relStr)
			if err != nil {
				return mountTarget{}, classify(err)
			}
			var targetParts []string
			if strings.HasPrefix(linkTarget, "/") {
				resolved = nil // absolute target restarts at filesystem root
				targetParts = o.absoluteTargetParts(linkTarget)
			} else {
				// A relative target resolves against the link's parent,
				// which is already resolved (component was never appended).
				targetParts = strings.Split(linkTarget, "/")
			}
			next := make([]string, 0, len(targetParts)+len(remaining))
			next = append(next, targetParts...)
			next = append(next, remaining...)
			remaining = next
			continue
		}
		// Every non-final component must be a directory; preserving
		// trailing empty components makes "file/" fail here too.
		if len(remaining) > 0 && !fi.IsDir() {
			return mountTarget{}, fs.ErrNotExist
		}
		resolved = canonical
	}

	target, ok := o.matchMount(resolved)
	if !ok {
		return mountTarget{}, fs.ErrNotExist
	}
	return target, nil
}

// relativeDepthOK rejects a URL-relative input that lexically climbs
// above the repository root. Symlink targets are allowed to climb because
// they resolve against the filesystem path they name.
func relativeDepthOK(input string) bool {
	depth := 0
	for _, component := range strings.Split(input, "/") {
		switch component {
		case "", ".":
		case "..":
			if depth == 0 {
				return false
			}
			depth--
		default:
			depth++
		}
	}
	return true
}

// absoluteTargetParts returns the raw components of an absolute symlink
// target. Targets already spelled under an allowed alias keep their raw
// components so the confined component walk below handles nested symlinks
// and "."/".." with real filesystem semantics. Targets using an unrelated
// symlinked ancestor are canonicalized first so a physically allowed
// destination is not rejected for its spelling.
func (o *Origin) absoluteTargetParts(target string) []string {
	raw := strings.Split(target, "/")
	if o.startsWithAlias(lexicalComponents(target)) {
		return raw
	}
	if canonical, err := filepath.EvalSymlinks(target); err == nil {
		return strings.Split(canonical, "/")
	}
	return raw
}

// lexicalComponents drops empty and "." separators while preserving
// ".." for the resolver to apply sequentially.
func lexicalComponents(path string) components {
	parts := strings.Split(path, "/")
	out := make(components, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		out = append(out, part)
	}
	return out
}
