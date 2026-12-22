package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Options configures the main listener.
type Options struct {
	// ListenAddr is either a TCP address ("127.0.0.1:8080") or a Unix
	// socket path prefixed with "unix:" ("unix:/run/cached/cached.sock").
	ListenAddr string

	// UnixSocketMode is applied to the socket file after listen, so the
	// frontend's user can connect across restarts regardless of umask.
	// Zero defaults to 0660. Unix listen only.
	UnixSocketMode fs.FileMode

	// H2C accepts unencrypted HTTP/2 (prior knowledge) alongside HTTP/1.1
	// on the same listener, via native net/http protocol selection.
	H2C bool

	ReadTimeout    time.Duration
	WriteTimeout   time.Duration // 0 = unlimited: large slow downloads
	IdleTimeout    time.Duration
	MaxHeaderBytes int
}

// Server owns the main listener. Its lifecycle is Listen (bind, applying
// the Unix socket conventions), Serve (accept until shutdown), Shutdown
// (drain active downloads within a deadline, then force-close).
type Server struct {
	srv  *http.Server
	ln   net.Listener
	opts Options
}

// New builds the server around h.
func New(h http.Handler, opts Options) *Server {
	if opts.UnixSocketMode == 0 {
		opts.UnixSocketMode = 0o660
	}
	srv := &http.Server{
		Handler:        h,
		ReadTimeout:    opts.ReadTimeout,
		WriteTimeout:   opts.WriteTimeout,
		IdleTimeout:    opts.IdleTimeout,
		MaxHeaderBytes: opts.MaxHeaderBytes,
	}
	if opts.H2C {
		p := new(http.Protocols)
		p.SetHTTP1(true)
		p.SetUnencryptedHTTP2(true)
		srv.Protocols = p
	}
	return &Server{srv: srv, opts: opts}
}

// Listen binds the configured address. For Unix sockets a stale socket
// file left by a crash is unlinked first; a path occupied by anything
// other than a socket is refused rather than clobbered.
func (s *Server) Listen() (net.Addr, error) {
	if path, ok := strings.CutPrefix(s.opts.ListenAddr, "unix:"); ok {
		return s.listenUnix(path)
	}
	ln, err := net.Listen("tcp", s.opts.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", s.opts.ListenAddr, err)
	}
	s.ln = ln
	return ln.Addr(), nil
}

func (s *Server) listenUnix(path string) (net.Addr, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&fs.ModeSocket == 0 {
			return nil, fmt.Errorf("unix listen path %s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("unlink stale socket %s: %w", path, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("inspect unix listen path %s: %w", path, err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", path, err)
	}
	if err := os.Chmod(path, s.opts.UnixSocketMode); err != nil {
		ln.Close()
		return nil, fmt.Errorf("chmod socket %s to %o: %w", path, s.opts.UnixSocketMode, err)
	}
	s.ln = ln
	return ln.Addr(), nil
}

// Serve accepts connections until Shutdown or Close, returning nil after
// a normal shutdown. It must be called after Listen.
func (s *Server) Serve() error {
	if s.ln == nil {
		return errors.New("httpapi: Serve called before Listen")
	}
	err := s.srv.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops accepting and drains active transfers until ctx expires,
// then force-closes whatever remains, so the drain is bounded even for
// slow multi-GiB downloads. Returns the drain outcome: nil when fully
// drained, ctx.Err() when the deadline forced a close.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.srv.Shutdown(ctx)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		// Deadline exceeded (or worse): cut the remaining transfers.
		s.srv.Close()
		return err
	}
	return nil
}

// Close immediately closes the listener and all active connections.
func (s *Server) Close() error {
	err := s.srv.Close()
	if s.ln != nil {
		s.ln.Close() // covers the window before Serve registered the listener
	}
	return err
}
