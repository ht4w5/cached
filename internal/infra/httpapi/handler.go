// Package httpapi adapts the app use cases to HTTP: the main serving
// handler, the h2c/HTTP-1 listener, and graceful shutdown.
package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/ht4w5/cached/internal/app"
)

// Handler adapts the file-serving use case to net/http. Cached bytes
// are served from RAM over read-only views, bypassed files stream from
// the origin, and both get full download semantics (Range, conditional
// GETs, HEAD) via http.ServeContent. Every response carries its
// decision in the Cached-Status header.
type Handler struct {
	files *app.FileServer
}

// NewHandler wraps the serving use case.
func NewHandler(files *app.FileServer) *Handler {
	return &Handler{files: files}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	file, err := h.files.ServePath(r.Context(), r.URL.Path)
	if err != nil {
		if errors.Is(err, app.ErrNotFound) {
			http.Error(w, "not found", http.StatusNotFound)
		} else {
			http.Error(w, "internal server error", http.StatusInternalServerError)
		}
		return
	}
	defer file.Close()

	// The slash-less form of a directory 301-redirects to the slash
	// form (nginx behavior, ticket 08); the query rides along.
	if file.RedirectTo != "" {
		loc := (&url.URL{Path: file.RedirectTo, RawQuery: r.URL.RawQuery}).String()
		http.Redirect(w, r, loc, http.StatusMovedPermanently)
		return
	}

	w.Header().Set("Cached-Status", string(file.Decision))
	// Must be set before ServeContent so If-None-Match and If-Range are
	// evaluated against it.
	w.Header().Set("ETag", file.ETag)

	cw := &countingWriter{ResponseWriter: w}
	http.ServeContent(cw, r, file.Name, file.ModTime, file.Content)
	h.files.Served(&file, cw.body)
}

// countingWriter wraps a ResponseWriter to count the body bytes
// actually delivered (headers excluded), so the bytes-served counters
// reflect what left the process — including shortened ranges and empty
// 304/HEAD bodies — rather than what was asked for.
type countingWriter struct {
	http.ResponseWriter
	body int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.body += int64(n)
	return n, err
}

// ReadFrom keeps the ResponseWriter's io.ReaderFrom fast path reachable
// (net/http's response implements it; it is the sendfile path for
// streamed origin files) while counting through the returned n — the
// counters stay exact and the kernel copy stays available (ticket 03's
// trade-off note, resolved). Without a fast path underneath, a plain
// chunked copy counts the same bytes.
func (w *countingWriter) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		w.body += n
		return n, err
	}
	buf := make([]byte, 32<<10)
	var total int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			wn, werr := w.ResponseWriter.Write(buf[:n])
			total += int64(wn)
			if werr != nil {
				return total, werr
			}
			if wn < n {
				return total, io.ErrShortWrite
			}
		}
		if rerr == io.EOF {
			w.body += total
			return total, nil
		}
		if rerr != nil {
			w.body += total
			return total, rerr
		}
	}
}
