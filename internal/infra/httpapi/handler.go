// Package httpapi adapts the app use cases to HTTP: the main serving
// handler, the h2c/HTTP-1 listener, and graceful shutdown.
package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ht4w5/cached/internal/app"
)

// Handler adapts the file-serving use case to net/http. Origin files are
// streamed with full download semantics (Range, conditional GETs, HEAD)
// via http.ServeContent.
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
	defer file.Content.Close()
	w.Header().Set("ETag", ETag(file.ModTime, file.Size))
	http.ServeContent(w, r, file.Name, file.ModTime, file.Content)
}

// ETag returns the strong validator for an origin file: hexadecimal
// mtime and size. Must be set before ServeContent so If-None-Match and
// If-Range are evaluated against it.
func ETag(modTime time.Time, size int64) string {
	return fmt.Sprintf(`"%x-%x"`, modTime.Unix(), size)
}
