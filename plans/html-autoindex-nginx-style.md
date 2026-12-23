# Refactor HTML autoindex rendering to bare nginx style

## Context

The HTML autoindex listing (`internal/app/index.go`) currently renders a small
custom page with inline `<style>` CSS, a `<table>`, and rows without a parent
link. We want the listing to look like nginx's built-in `autoindex on` HTML
(`autoindex_format html`) — bare HTML, no CSS, `<pre>`-formatted columns — and
to always show a `../` parent link first. JSON listing output and the cache /
revalidation machinery are untouched. Byte compatibility with nginx is not a
requirement, but the markup and layout should closely match nginx's defaults.

## Approach

Rewrite `renderHTMLListing` to emit nginx's bare page shape:

```
<html>\r\n
<head><title>Index of <dir></title></head>\r\n
<body>\r\n
<h1>Index of <dir></h1><hr><pre><a href="../">../</a>\r\n
<a href="<href>"><display name></a><padding> <DD-Mon-YYYY HH:MM> <size>\r\n
...
</pre><hr></body>\r\n
</html>\r\n
```

- **Parent link**: always emit `<a href="../">../</a>` as the first row, at
  every depth including the root. Remove the `../` entry from the directory
  scan (it is not a real child and must not affect JSON output).
- **No styling**: drop `<style>`, the `<table>`, `lang`, and `<meta>` tags;
  plain nginx-style `<hr><pre>` layout only.
- **Names / links**: keep relative links and URL-path escaping for `href`
  (directories get a trailing `/` in the href). Display name is
  HTML-escaped; directories display a trailing `/`.
- **Nginx column layout**: 50-character name field (pad with spaces after the
  link), 16-character UTC date `02-Jan-2006 15:04` (nginx's default GMT,
  `autoindex_localtime off`), and a 19-character right-aligned size field:
  directory rows show `-`, files show their exact byte count (`%19d`).
- **Long names**: mirror nginx's truncation at 50 characters for the visible
  text — truncate to 47 characters plus `..&gt;` inside the link — while the
  `href` keeps the full name. Truncate rune-safely rather than splitting UTF-8
  (the only intentional divergence from nginx's byte-level truncation).
- Update stale comments: `renderHTMLListing` and `domain.IndexHTML` comments
  should describe the bare nginx-style listing instead of "own minimal
  styling"; leave JSON/golden/README notes alone.

## Files to modify

- `internal/app/index.go` — rewrite `renderHTMLListing`; keep
  `readDirEntries`, sorting, dotfile hiding, JSON renderer, and the
  cache/serving flow unchanged.
- `internal/domain/index.go` — update the `IndexHTML` doc comment.
- `internal/infra/httpapi/autoindex_test.go` — update/expand HTML assertions.
- `scripts/e2e.sh` — optionally extend the html phase to check for the `../`
  link and absence of `<style>` (existing `>Zebra.txt</a>` / `>dists/</a>`
  assertions remain valid because padding follows `</a>`).

## Reuse

- `readDirEntries` (internal/app/index.go) — existing directory sweep,
  classification, sorting, and dotfile filtering; no changes needed.
- `renderJSONListing` / `writeJSONString` — untouched; JSON behavior and
  byte-compatible goldens stay as-is.
- Existing HTML escaping approach (`html.EscapeString`) and relative URL
  construction (`url.URL{Path: ...}.String()`) from the current renderer.
- Existing `TestAutoindexHTMLRendersHumanListing` and fixture/HTTP helpers in
  `internal/infra/httpapi/autoindex_test.go`.

## Steps

- [x] Rewrite `renderHTMLListing` in `internal/app/index.go` to the bare
      nginx-style page: CRLF line endings, title/h1 with escaped directory
      path, `<hr><pre><a href="../">../</a>` parent row, then entry rows with
      50-char name field + truncation, UTC date in `02-Jan-2006 15:04`, and
      19-char exact size field (`-` for dirs and unsized "other" rows).
- [x] Remove the CSS/table markup and any now-unused imports.
- [x] Update `IndexHTML` comment in `internal/domain/index.go` and the
      `renderHTMLListing` comment in `internal/app/index.go`.
- [x] Update `TestAutoindexHTMLRendersHumanListing`:
      - assert nginx-style structure (`<html>`, `<title>`, `<h1>`, `<hr><pre>`)
        and that no `<style` is present;
      - assert `../` link is the first row at root and in a subdirectory
        (e.g. `/dists/`);
      - assert directories precede files, rows show `/` for dirs and `-` for
        dir sizes, and the date/size columns appear as expected;
      - keep dotfile-hidden, content-type, cache HIT/MISS, and readdir-count
        assertions.
- [x] Add a focused HTML case (using a temp origin fixture) covering special
      characters escaping in name/href and long-name truncation (`..&gt;`)
      with a full href.
- [x] Extend `scripts/e2e.sh` html checks with the `../` link and no `<style>`.

## Verification

- `go test ./internal/infra/httpapi/ -run Autoindex` and the full
  `go test ./...`.
- `go vet ./...` / `gofmt` check via the repo's usual `make` targets if any.
- Run `scripts/e2e.sh` locally and inspect the rendered root and subdirectory
  HTML manually (curl) to confirm it visually matches nginx's bare listing.
- Confirm JSON golden tests still pass byte-for-byte and no cache/listing
  serving behavior changed.
