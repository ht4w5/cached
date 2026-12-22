// Command cached is the entrypoint: it parses CLI flags, builds the
// logger, composes the origin, serving use case, and HTTP listener, and
// runs the lifecycle until SIGINT/SIGTERM.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/httpapi"
	"github.com/ht4w5/cached/internal/infra/logging"
)

// version is overridable at build time with
// -ldflags "-X main.version=<git describe>".
var version = "dev"

const defaultListenAddr = "127.0.0.1:8080"

func main() {
	os.Exit(mainExit())
}

// mainExit wires OS signals to the lifecycle and returns the process exit
// code: 0 for normal operation and any graceful stop, non-zero when the
// server cannot start.
func mainExit() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, os.Args[1:], os.Stdout, os.Stderr)
}

// run parses args, composes the service, and serves until ctx is
// canceled. In this slice CLI flags drive everything; YAML configuration
// and its flags arrive with the config foundation.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var (
		listen    string
		root      string
		logLevel  string
		logFormat string
	)
	fs := pflag.NewFlagSet("cached", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.SortFlags = false
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: cached [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	fs.StringVarP(&listen, "listen", "l", defaultListenAddr,
		`listen address: "127.0.0.1:8080" or "unix:/run/cached/cached.sock"`)
	fs.StringVarP(&root, "root", "r", "", "repository root directory to serve (required)")
	fs.StringVar(&logLevel, "log-level", "info", "log level: debug|info|warn|error")
	fs.StringVar(&logFormat, "log-format", "json", "log format: json|console")
	showVer := fs.BoolP("version", "v", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return 0 // usage was printed by the flag set
		}
		fmt.Fprintln(stderr, "cached:", err)
		fs.Usage() // show the operator what the valid flags are
		return 1
	}

	if *showVer {
		fmt.Fprintln(stdout, "cached version "+version)
		return 0
	}
	if root == "" {
		fmt.Fprintln(stderr, "cached: --root is required")
		return 1
	}

	log, err := logging.New(logLevel, logFormat, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "cached:", err)
		return 1
	}

	origin, err := fsorigin.New(root)
	if err != nil {
		fmt.Fprintln(stderr, "cached:", err)
		return 1
	}
	defer origin.Close()

	srv := httpapi.New(
		httpapi.NewHandler(app.NewFileServer(origin)),
		httpapi.Options{
			ListenAddr:     listen,
			H2C:            true, // h2c (prior knowledge) + HTTP/1.1 on one listener
			ReadTimeout:    30 * time.Second,
			WriteTimeout:   0, // unlimited: large slow downloads must not be cut
			IdleTimeout:    120 * time.Second,
			MaxHeaderBytes: 16 << 10,
		},
	)

	if err := app.Run(ctx, log, srv, app.RunOptions{ShutdownTimeout: 30 * time.Second}); err != nil {
		log.Error().Err(err).Msg("startup failed")
		return 1
	}
	return 0
}
