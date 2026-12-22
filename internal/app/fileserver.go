// Package app holds the serving use cases and the runtime lifecycle of
// cached. fileserver.go depends only on the domain; the composition of
// concrete infra happens in cmd/cached.
package app

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/ht4w5/cached/internal/domain"
)

// ErrNotFound reports a URL path that does not resolve to a servable
// origin file: missing, a directory (autoindex is off in this slice), or
// rejected by origin confinement.
var ErrNotFound = errors.New("not found")

// ServeFile is one resolved origin file, ready to be handed to
// http.ServeContent: Name drives Content-Type detection, ModTime drives
// Last-Modified and conditional requests, and Content is a seekable
// stream over the origin bytes.
type ServeFile struct {
	Name    string
	ModTime time.Time
	Size    int64
	Content domain.File
}

// FileServer is the serving-path use case: resolve a request path against
// the origin. In this slice every response streams from the origin; the
// in-memory cache and its admission policy arrive later.
type FileServer struct {
	src domain.FileSource
}

// NewFileServer builds a use case over one origin.
func NewFileServer(src domain.FileSource) *FileServer {
	return &FileServer{src: src}
}

// ServePath resolves the request URL path (which always begins with "/")
// and opens the origin file it names. The returned error matches
// ErrNotFound when the path is not servable.
func (s *FileServer) ServePath(ctx context.Context, urlPath string) (ServeFile, error) {
	name := strings.TrimPrefix(urlPath, "/")
	f, err := s.src.Open(name)
	if err != nil {
		return ServeFile{}, fmt.Errorf("%w: %s", ErrNotFound, urlPath)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return ServeFile{}, fmt.Errorf("stat origin %s: %w", urlPath, err)
	}
	if st.IsDir {
		f.Close()
		return ServeFile{}, fmt.Errorf("%w: %s is a directory", ErrNotFound, urlPath)
	}
	return ServeFile{
		Name:    path.Base(name),
		ModTime: st.ModTime,
		Size:    st.Size,
		Content: f,
	}, nil
}
