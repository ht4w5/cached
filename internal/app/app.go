package app

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/rs/zerolog"
)

// Server is the port httpapi.Server fulfills: everything the runtime
// lifecycle needs from a listener. Run drives it so graceful shutdown
// and exit codes are owned by the application, not the adapter.
type Server interface {
	// Listen binds the configured address and returns it.
	Listen() (net.Addr, error)

	// Serve accepts connections until Shutdown or Close. It returns nil
	// after a normal shutdown.
	Serve() error

	// Shutdown stops accepting and drains active transfers until ctx
	// expires, then force-closes what remains.
	Shutdown(ctx context.Context) error

	// Close immediately stops the listener and all active connections:
	// rollback when a later listener in a group fails to start
	// (MultiServer), or teardown after a fatal serve error.
	Close() error
}

// RunOptions tunes the lifecycle.
type RunOptions struct {
	// ShutdownTimeout bounds the drain of active downloads before
	// remaining connections are force-closed. Zero defaults to 30s.
	ShutdownTimeout time.Duration
}

const defaultShutdownTimeout = 30 * time.Second

// Run listens and serves until ctx is canceled, then drains the server
// within the bounded deadline. It returns nil for every normal stop —
// including a drain that hit its deadline (slow transfers were cut off;
// restarts must not hang or fail) — and an error only when the server
// could not start or died unexpectedly.
func Run(ctx context.Context, log zerolog.Logger, srv Server, opts RunOptions) error {
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = defaultShutdownTimeout
	}

	addr, err := srv.Listen()
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	log.Info().Stringer("addr", addr).Msg("listening")

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()

	select {
	case err := <-serveErr:
		// The server stopped on its own: clean exit or a fatal accept error.
		if err != nil {
			return fmt.Errorf("serve: %w", err)
		}
		return nil

	case <-ctx.Done():
		log.Info().Msg("shutdown signal received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), opts.ShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			// Deadline exceeded: the server force-closed the remaining
			// slow transfers. Not a failure — the process exits cleanly.
			log.Warn().Err(err).Dur("deadline", opts.ShutdownTimeout).Msg("shutdown deadline exceeded; closed remaining connections")
		}
		<-serveErr // let Serve finish before returning
		log.Info().Msg("stopped")
		return nil
	}
}
