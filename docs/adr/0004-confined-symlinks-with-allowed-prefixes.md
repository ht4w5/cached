# Confined symlinks with allowed prefixes

Origin reads normally use one `os.Root` over `server.root`, which rejects absolute symlinks even when
they point back inside the root. Mirrors commonly use absolute links (`/data/mirrors/<name> ->
/spool0/<name>/`), so symlinks must be followed without giving up escape confinement.

`fsorigin` keeps one `os.Root` per confined directory tree: the repository root plus every configured
absolute `server.allowed_prefixes` entry. A request path still starts at the root and is never allowed
to climb above it. When the fast path hits an `os.Root` escape error (an absolute symlink), a
component-wise resolver expands the chain using only the mount's own `Lstat`/`Readlink` operations and
maps absolute targets onto the canonical spelling of an allowed mount. Every final `Open`, `Stat`, and
`ReadDir` still runs through `os.Root` for the selected mount, so a target outside all allowed prefixes
is 404 by construction at the OS layer; path logic only selects the mount and relative name.

Absolute targets whose spelling traverses an unrelated symlinked ancestor are canonicalized with
`filepath.EvalSymlinks` solely to map them to an allowed mount (metadata lookup; content still opens
through a mount `os.Root`). A concurrent symlink change between resolution and the final confined open
can only redirect within the selected allowed mount or fail; it cannot escape. Allowed prefixes are
restart-only configuration and are reported by `/api/config`.
