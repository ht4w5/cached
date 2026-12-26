// index.go is the autoindex slice (ticket 08, GLOSSARY: Listing): the
// renderers and the directory-listing serving flow. One concept — a
// generated listing is content like any other: it is stored as an
// entry under a synthetic key, admitted, accounted, coalesced, and
// revalidated by the same machinery as origin files; the only new
// primitives are the renderers and the directory read behind them.
// The freshness validator differs in exactly one way: a listing's
// truth is the directory's mtime (adds and removes bump it; an
// in-place edit of a listed file may lag until then — cosmetic, and
// accepted by the spec, because actual file GETs are always correct).
package app

import (
	"bytes"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

// NewFileServerWithAutoIndex is NewFileServer with the autoindex mode
// (autoindex.mode) fixed: html and json answer directory requests with
// a generated listing (json byte-compatible with nginx's
// autoindex_format json, so existing scrapers keep working), off keeps
// the pre-autoindex behavior — directories 404. The mode is static for
// the whole server; listings ride the same cache, rules, and
// revalidation windows as files, with their rules matched as
// path_type: dir.
func NewFileServerWithAutoIndex(src domain.FileSource, cache domain.Cache, maxEntrySize, syncFillMax int64, revalidateTTL time.Duration, rules domain.RuleSet, mode domain.IndexMode, opts ...FileServerOption) *FileServer {
	s := NewFileServer(src, cache, maxEntrySize, syncFillMax, revalidateTTL, rules, opts...)
	switch mode {
	case domain.IndexHTML, domain.IndexJSON:
		s.indexMode = mode
	default: // off, and any future value, stays the conservative 404
		s.indexMode = domain.IndexOff
	}
	return s
}

// dirListingRequest answers one listing request in its trailing-slash
// form: the generated listing served from cache like a file — lookup,
// revalidation on the directory's mtime, and a refill through the same
// singleflight and reserve-before-read admission on a miss — with the
// matched path_type: dir rule aspects applying throughout (a
// `revalidate: never` rule freezes listing freshness without touching
// files under the prefix; `cache: never` regenerates per request and
// never stores; `cache: always` forces a listing past the admission
// cutoff, never past the hard cap). The response's ETag and
// Last-Modified are the directory's own mtime and the listing's size.
func (s *FileServer) dirListingRequest(name, urlPath string) (ServeFile, error) {
	key := domain.ListingKey(name)
	if s.rules.Never(urlPath, domain.PathTypeDir) {
		s.cache.RecordRuleDecision(domain.RuleNeverBypass)
		return s.generateListing(name, urlPath) // pure BYPASS: no lookup, no store, no fill task
	}

	// Record this listing request's access once for the fixed-window
	// gate before lookup/fill work; hits count too for future windows.
	gateAllowed := s.cache.RecordAccess(key)

	if entry, ok := s.cache.Lookup(key); ok {
		return s.serveListingEntry(name, urlPath, key, entry)
	}
	return s.fillListing(name, urlPath, domain.DecisionMiss, gateAllowed)
}

// serveListingEntry answers one request that found the listing cached,
// under the aspects its rule resolves — the entry size (the rendered
// listing's length) is in hand, so size-bound rules decide without
// extra IO.
func (s *FileServer) serveListingEntry(name, urlPath, key string, entry *domain.Entry) (ServeFile, error) {
	aspects := s.rules.Match(urlPath, entry.Size, domain.PathTypeDir)
	if aspects.Cache == domain.CacheNever {
		// Unreachable while config is restart-only (a never rule never
		// stores, a restart clears the cache) — kept for totality, like
		// the file path: evict, regenerate, do not store.
		s.cache.Evict(key)
		s.cache.RecordRuleDecision(domain.RuleNeverBypass)
		return s.generateListing(name, urlPath)
	}
	fresh, err := s.revalidateListing(name, entry, aspects)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// The origin lost the directory: the listing describes
			// nothing servable anymore.
			s.cache.Evict(key)
			return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
		}
		return ServeFile{}, fmt.Errorf("revalidate listing %s: %w", urlPath, err)
	}
	if fresh {
		return s.listingFromEntry(entry, domain.DecisionHit), nil
	}
	// The directory changed: evict the old listing and regenerate
	// a NEW entry, answering with fresh bytes as STALE. Like a stale
	// file refill this is not a new miss admission: the access was
	// recorded once at request entry and the path was already admitted,
	// so the gate is waived.
	s.cache.Evict(key)
	return s.fillListing(name, urlPath, domain.DecisionStale, true)
}

// revalidateListing guards one cached listing against its directory:
// a cheap stat compares the directory's mtime against the entry's
// (add/remove bumps it). The window logic is the file path's
// (windowFresh, fileserver.go — the matched rule's `revalidate:`
// aspect, else the global TTL); `never` skips even the directory
// stat, freezing listing freshness (the operator's contract: an
// immutable tree stays immutable).
func (s *FileServer) revalidateListing(name string, entry *domain.Entry, aspects domain.Aspects) (bool, error) {
	if aspects.Revalidate.Never {
		return true, nil
	}
	if s.windowFresh(aspects, entry) {
		return true, nil
	}
	st, err := s.src.Stat(name)
	if err != nil {
		return false, err
	}
	if !st.IsDir || !st.ModTime.Equal(entry.ModTime) {
		return false, nil // the directory changed (or stopped being one)
	}
	entry.MarkValidated(time.Now())
	return true, nil
}

// listingResult is one listing generation inside the singleflight
// window: a stored entry when the fill admitted it, or the rendered
// bytes served uncached (BYPASS) when it did not — a `cache: never`
// rule, the admission cutoff, or a hard-cap refusal. Waiters share
// whichever the leader produced.
type listingResult struct {
	entry   *domain.Entry
	modTime time.Time
	listing []byte
}

// renderedListing is one stat + rendered directory sweep used both by
// the gated miss pre-check (listings resolve size-bound rules from the
// rendered length) and by the normal fill path.
type renderedListing struct {
	modTime time.Time
	listing []byte
}

// renderListingForFill stats the directory and renders listed content
// with the fill path's error semantics.
func (s *FileServer) renderListingForFill(name, urlPath string) (renderedListing, error) {
	st, err := s.src.Stat(name)
	if err != nil {
		return renderedListing{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
	}
	if !st.IsDir {
		return renderedListing{}, fmt.Errorf("%w: %s is not a directory", ErrNotFound, urlPath)
	}
	listing, err := s.renderListing(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return renderedListing{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
		}
		return renderedListing{}, fmt.Errorf("render listing %s: %w", urlPath, err)
	}
	return renderedListing{modTime: st.ModTime, listing: listing}, nil
}

// fillListing generates and stores one listing for a miss (or a stale
// hit): the per-key singleflight dedupes concurrent renders of the
// same directory, and the store runs through the same
// reserve-before-read pipeline as a file fill (a listing fill is a
// sync fill — the request waits for the render; the `fill:` aspect is
// meaningless for generated content and is not applied). A listing
// over the admission cutoff is served but not stored, unless
// `cache: always` forced it. There is no streaming fallback: the
// render IS the origin read, so a failed render answers 404 (the
// directory vanished or is no longer a directory) or surfaces as an
// error, never as a second origin attempt.
//
// The minimum-access gate applies to listing misses like file misses:
// when the path is below threshold it is rendered to resolve size-bound
// rules, then served BYPASS without entering the fill singleflight,
// reserving bytes, or counting a fill. `cache: never`, the cutoff, and
// `cache: always` keep their existing precedence over the gate.
func (s *FileServer) fillListing(name, urlPath string, decision domain.Decision, gateAllowed bool) (ServeFile, error) {
	key := domain.ListingKey(name)

	// Closed gate on a new miss: render first (listings match size-bound
	// rules by rendered length) and apply the same rule ordering as the
	// file fill path before rejecting. An `always` rule overrides the
	// gate and hands the rendered bytes to the fill below so it is not
	// rendered a second time.
	var rendered *renderedListing
	if decision == domain.DecisionMiss && !gateAllowed {
		r, err := s.renderListingForFill(name, urlPath)
		if err != nil {
			return ServeFile{}, err
		}
		aspects := s.rules.Match(urlPath, int64(len(r.listing)), domain.PathTypeDir)
		if aspects.Cache == domain.CacheNever {
			s.cache.RecordRuleDecision(domain.RuleNeverBypass)
			return s.bypassListing(listingResult{modTime: r.modTime, listing: r.listing}), nil
		}
		if aspects.Cache != domain.CacheAlways && int64(len(r.listing)) > s.maxEntrySize {
			return s.bypassListing(listingResult{modTime: r.modTime, listing: r.listing}), nil
		}
		if aspects.Cache != domain.CacheAlways {
			s.cache.RecordAdmissionGated()
			return s.bypassListing(listingResult{modTime: r.modTime, listing: r.listing}), nil
		}
		rendered = &r
	}

	v, err, _ := s.fills.sync.Do(key, func() (any, error) {
		if entry, ok := s.cache.Lookup(key); ok {
			return listingResult{entry: entry}, nil // filled between the miss and the window
		}
		r := renderedListing{}
		if rendered != nil {
			r = *rendered
		} else {
			var rerr error
			r, rerr = s.renderListingForFill(name, urlPath)
			if rerr != nil {
				return nil, rerr
			}
		}
		aspects := s.rules.Match(urlPath, int64(len(r.listing)), domain.PathTypeDir)
		if aspects.Cache == domain.CacheNever {
			s.cache.RecordRuleDecision(domain.RuleNeverBypass)
			return listingResult{modTime: r.modTime, listing: r.listing}, nil
		}
		if aspects.Cache != domain.CacheAlways && int64(len(r.listing)) > s.maxEntrySize {
			return listingResult{modTime: r.modTime, listing: r.listing}, nil // over the cutoff: serve, never store
		}
		entry, stored, ferr := s.fillEntry(key, &listingFile{
			Reader:  bytes.NewReader(r.listing),
			size:    int64(len(r.listing)),
			modTime: r.modTime, // the listing's Last-Modified/ETag source
		}, fillPlan{admitForced: aspects.Cache == domain.CacheAlways})
		s.cache.RecordFill(domain.FillSync)
		if ferr != nil {
			return nil, ferr
		}
		if !stored {
			return listingResult{modTime: r.modTime, listing: r.listing}, nil
		}
		return listingResult{entry: entry}, nil
	})
	if err != nil {
		return ServeFile{}, err // ErrNotFound → 404; anything else surfaces (500)
	}
	res := v.(listingResult)
	if res.entry != nil {
		return s.listingFromEntry(res.entry, decision), nil
	}
	return s.bypassListing(res), nil
}

// generateListing renders one listing uncached (BYPASS): the `cache:
// never` path — every request sweeps the directory and nothing is
// stored.
func (s *FileServer) generateListing(name, urlPath string) (ServeFile, error) {
	st, err := s.src.Stat(name)
	if err != nil {
		return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
	}
	if !st.IsDir {
		return ServeFile{}, fmt.Errorf("%w: %s is not a directory", ErrNotFound, urlPath)
	}
	listing, err := s.renderListing(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
		}
		return ServeFile{}, fmt.Errorf("render listing %s: %w", urlPath, err)
	}
	return s.bypassListing(listingResult{modTime: st.ModTime, listing: listing}), nil
}

// listingFromEntry builds a RAM response over a stored listing. The
// name drives Content-Type by mode (index.json / index.html); the ETag
// and Last-Modified are the directory's mtime recorded at the fill.
func (s *FileServer) listingFromEntry(entry *domain.Entry, decision domain.Decision) ServeFile {
	f := fromEntry(entry, decision)
	f.Name = s.listingName()
	return f
}

// bypassListing builds a BYPASS response over freshly rendered bytes.
func (s *FileServer) bypassListing(res listingResult) ServeFile {
	return ServeFile{
		Name:     s.listingName(),
		ModTime:  res.modTime,
		Size:     int64(len(res.listing)),
		ETag:     domain.ETag(res.modTime, int64(len(res.listing))),
		Decision: domain.DecisionBypass,
		Content:  bytes.NewReader(res.listing),
	}
}

// listingName is the file name that drives Content-Type detection for
// listings (ServeContent sniffs by extension).
func (s *FileServer) listingName() string {
	if s.indexMode == domain.IndexJSON {
		return "index.json"
	}
	return "index.html"
}

// listingFile adapts rendered listing bytes to domain.File, so the
// generated content stores through the same reserve-before-read Fill
// pipeline as an origin file: Fill stats the adapter (the directory's
// mtime becomes the entry's ModTime, the listing's length its size
// and ETag input) and reads the bytes back.
type listingFile struct {
	*bytes.Reader
	size    int64
	modTime time.Time
}

var _ domain.File = (*listingFile)(nil)

func (f listingFile) Stat() (domain.FileStat, error) {
	return domain.FileStat{Size: f.size, ModTime: f.modTime}, nil
}

func (listingFile) Close() error { return nil }

// renderListing reads one directory and renders it in the configured
// mode. Dotfiles are hidden (nginx behavior: hidden from listings,
// still served on direct GET); everything else is classified,
// sorted, and formatted per mode.
func (s *FileServer) renderListing(name string) ([]byte, error) {
	entries, err := s.readDirEntries(name)
	if err != nil {
		return nil, err
	}
	if s.indexMode == domain.IndexJSON {
		return renderJSONListing(entries), nil
	}
	return renderHTMLListing(name, entries), nil
}

// listingEntry is one row of a listing.
type listingEntry struct {
	name    string
	isDir   bool
	other   bool // neither directory nor readable file (e.g. a dangling symlink)
	size    int64
	modTime time.Time
}

// readDirEntries sweeps one directory into classified listing rows:
// dotfiles are skipped, plain files and directories take their
// readdir metadata, and other readdir kinds (symlinks and specials)
// are resolved with one origin stat — the in-root symlink a mirror
// uses for its `current/` state lists as the directory it points to,
// exactly like nginx follows it; a stat that fails (dangling, or an
// escape the origin confinement rejects) lists as an unsized "other"
// row rather than vanishing. Rows sort like nginx's listings:
// directories first, then everything else, each block byte-wise by
// name — uppercase sorts before lowercase.
func (s *FileServer) readDirEntries(name string) ([]listingEntry, error) {
	dirEntries, err := s.src.ReadDir(name)
	if err != nil {
		return nil, err
	}
	entries := make([]listingEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		entryName := de.Name()
		if strings.HasPrefix(entryName, ".") {
			continue // nginx hides dotfiles from listings
		}
		le := listingEntry{name: entryName}
		if info, ierr := de.Info(); ierr == nil {
			le.modTime = info.ModTime()
		}
		switch {
		case de.IsDir():
			le.isDir = true
		case de.Type().IsRegular():
			if info, ierr := de.Info(); ierr == nil {
				le.size = info.Size()
			}
		default: // symlink or special: classify like nginx, by following it
			if st, serr := s.src.Stat(path.Join(name, entryName)); serr == nil && st.IsDir {
				le.isDir = true
			} else if serr == nil {
				le.size = st.Size
			} else {
				le.other = true
			}
		}
		entries = append(entries, le)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].isDir != entries[j].isDir {
			return entries[i].isDir
		}
		return entries[i].name < entries[j].name
	})
	return entries, nil
}

// renderJSONListing is the nginx autoindex_format json format,
// byte-compatible (user story 20; pinned against the committed
// captures in testdata/autoindex): the array opens with "[", CR, LF;
// entries are joined by ",", CR, LF, the last one is followed by
// CR, LF, and the array closes with "]" — so an empty directory
// lists as "[", CR, LF, "]". Each entry renders as
// `{ "name":..., "type":..., "mtime":... }` with files appending
// `, "size":<bytes>` (unquoted); directories carry no size field,
// mtimes are HTTP-dates, and names escape exactly as nginx's JSON
// escaper does.
func renderJSONListing(entries []listingEntry) []byte {
	var b bytes.Buffer
	b.WriteString("[\r\n")
	for i, e := range entries {
		if i > 0 {
			b.WriteString(",\r\n")
		}
		b.WriteString(`{ "name":"`)
		writeJSONString(&b, e.name)
		b.WriteString(`", "type":"`)
		switch {
		case e.isDir:
			b.WriteString("directory")
		case e.other:
			b.WriteString("other")
		default:
			b.WriteString("file")
		}
		b.WriteString(`", "mtime":"`)
		b.WriteString(e.modTime.UTC().Format(http.TimeFormat))
		b.WriteString(`"`)
		if !e.isDir && !e.other {
			b.WriteString(`, "size":`)
			b.WriteString(strconv.FormatInt(e.size, 10))
		}
		b.WriteString(` }`)
	}
	if len(entries) > 0 {
		b.WriteString("\r\n")
	}
	b.WriteString("]")
	return b.Bytes()
}

// writeJSONString escapes one name exactly as nginx's JSON escaper
// does: the two JSON quotes, the five short control escapes, and
// every other byte below 0x20 as \u00xx (lowercase hex); all other
// bytes — UTF-8 included — pass through raw.
func writeJSONString(b *bytes.Buffer, s string) {
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(b, `\u%04x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
}

// renderHTMLListing is the human listing (autoindex.mode: html):
// bare nginx-style autoindex markup, no CSS — an <hr><pre> page with
// a ../ parent link always first and fixed name, date, and size
// columns. Byte compatibility is not wanted, only the same layout:
// names over 50 characters truncate to 47 plus "..>", the date is
// UTC in nginx's 02-Jan-2006 15:04 form, and the 19-character size
// field holds exact bytes or "-" for directories. Rows link RELATIVE
// to the listing (nginx's behavior, and correct behind any proxy
// prefix): directory rows to the slash form, file rows to the file.
func renderHTMLListing(name string, entries []listingEntry) []byte {
	dirPath := "/" + strings.TrimPrefix(name, "/")
	if dirPath != "/" {
		dirPath += "/" // listings are the slash form
	}
	escapedDir := html.EscapeString(dirPath)
	var b bytes.Buffer
	b.WriteString("<html>\r\n<head><title>Index of ")
	b.WriteString(escapedDir)
	b.WriteString("</title></head>\r\n<body>\r\n<h1>Index of ")
	b.WriteString(escapedDir)
	b.WriteString("</h1><hr><pre><a href=\"../\">../</a>\r\n")
	for _, e := range entries {
		suffix := ""
		if e.isDir {
			suffix = "/"
		}
		href := (&url.URL{Path: e.name + suffix}).String()
		display := e.name + suffix
		width := len([]rune(display))
		truncated := false
		if width > 50 {
			display = string([]rune(display)[:47]) + "..>"
			width = 50
			truncated = true
		}
		b.WriteString("<a href=\"")
		b.WriteString(html.EscapeString(href))
		b.WriteString("\">")
		b.WriteString(html.EscapeString(display))
		b.WriteString("</a>")
		if !truncated && width < 50 {
			b.WriteString(strings.Repeat(" ", 50-width))
		}
		b.WriteByte(' ')
		b.WriteString(e.modTime.UTC().Format("02-Jan-2006 15:04"))
		b.WriteByte(' ')
		if !e.isDir && !e.other {
			fmt.Fprintf(&b, "%19d", e.size)
		} else {
			fmt.Fprintf(&b, "%19s", "-")
		}
		b.WriteString("\r\n")
	}
	b.WriteString("</pre><hr></body>\r\n</html>\r\n")
	return b.Bytes()
}
