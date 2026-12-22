// servers.go composes several listeners into one lifecycle (ticket 09:
// the main serving listener plus the admin listener). The group binds
// all or nothing, serves concurrently, and drains under one shared
// deadline — one Run call drives the whole process.

package app

import (
	"context"
	"errors"
	"net"
	"sync"
)

// MultiServer is a group of Servers acting as one: the composition root
// passes it to Run so the admin listener rises and falls with the main
// one instead of needing a second, divergent lifecycle.
type MultiServer struct {
	servers []Server
}

// NewMultiServer groups servers; at least one is required. The first
// server is the primary: its address is what Listen reports (and Run
// logs), and its listener binds first.
func NewMultiServer(servers ...Server) *MultiServer {
	return &MultiServer{servers: servers}
}

// compile-time interface check.
var _ Server = (*MultiServer)(nil)

// Listen binds every server in order, rolling back the already-bound
// ones with Close when a later bind fails, so a failed startup leaves
// nothing listening. The reported address is the primary server's.
func (m *MultiServer) Listen() (net.Addr, error) {
	if len(m.servers) == 0 {
		return nil, errors.New("multiserver: no servers to listen")
	}
	var addr net.Addr
	for i, s := range m.servers {
		a, err := s.Listen()
		if err != nil {
			for j := 0; j < i; j++ {
				_ = m.servers[j].Close() // best-effort rollback
			}
			return nil, err
		}
		if i == 0 {
			addr = a
		}
	}
	return addr, nil
}

// Serve accepts on every server concurrently and returns when all have
// stopped — nil after a normal shutdown. A fatal error from any one
// server is the group's error: the caller exits the process, and the
// remaining listeners close with it.
func (m *MultiServer) Serve() error {
	errs := make(chan error, len(m.servers))
	for _, s := range m.servers {
		go func(s Server) { errs <- s.Serve() }(s)
	}
	for remaining := len(m.servers); remaining > 0; remaining-- {
		if err := <-errs; err != nil {
			return err
		}
	}
	return nil
}

// Shutdown drains every server concurrently under the one shared
// deadline; each server force-closes whatever the deadline catches, so
// a slow one never blocks the others. The outcome is the first drain
// that hit its deadline.
func (m *MultiServer) Shutdown(ctx context.Context) error {
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for _, s := range m.servers {
		wg.Add(1)
		go func(s Server) {
			defer wg.Done()
			err := s.Shutdown(ctx)
			mu.Lock()
			if err != nil && firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
		}(s)
	}
	wg.Wait()
	return firstErr
}

// Close immediately stops every server; the outcome is the first error.
func (m *MultiServer) Close() error {
	var firstErr error
	for _, s := range m.servers {
		if err := s.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
