// Command cached is the entrypoint: it parses CLI flags, loads the YAML
// configuration (flags override it, defaults sit underneath), builds the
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

	"github.com/spf13/pflag"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/identity"
	"github.com/ht4w5/cached/internal/infra/config"
	"github.com/ht4w5/cached/internal/infra/entrylist"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/httpapi"
	"github.com/ht4w5/cached/internal/infra/logging"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/ratelimit"
	"github.com/ht4w5/cached/internal/infra/rules"
)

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

// run parses args, resolves the effective configuration (flag > config
// file > default), composes the service, and serves until ctx is
// canceled.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var (
		configPath string
		listen     string
		root       string
		cacheSize  string
		logLevel   string
		logFormat  string
	)
	fs := pflag.NewFlagSet("cached", pflag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.SortFlags = false
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: cached [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	fs.StringVarP(&configPath, "config", "c", "",
		`path to YAML config (default "`+config.DefaultPath+`" when that file exists)`)
	fs.StringVarP(&listen, "listen", "l", "",
		`listen address: "127.0.0.1:8080" or "unix:/run/cached/cached.sock" (default "127.0.0.1:8080")`)
	fs.StringVarP(&root, "root", "r", "", "repository root directory to serve (required)")
	fs.StringVar(&cacheSize, "cache-size", "",
		`cache cap, e.g. "40GiB" (overrides cache.max_size)`)
	fs.StringVar(&logLevel, "log-level", "", "log level: debug|info|warn|error (default \"info\")")
	fs.StringVar(&logFormat, "log-format", "", "log format: json|console (default \"json\")")
	checkConfig := fs.Bool("check-config", false, "validate the configuration and exit")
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
		fmt.Fprintln(stdout, identity.Summary())
		return 0
	}

	cfg, err := config.Load(configPath, config.CLI{
		Listen:    listen,
		Root:      root,
		CacheSize: cacheSize,
		LogLevel:  logLevel,
		LogFormat: logFormat,
	})
	if err != nil {
		fmt.Fprintln(stderr, "cached:", err)
		return 1
	}

	if *checkConfig {
		for _, warning := range cfg.Warnings {
			fmt.Fprintln(stderr, "cached: warning:", warning)
		}
		fmt.Fprintln(stdout, "config OK")
		return 0
	}

	log, err := logging.New(cfg.Log.Level, cfg.Log.Format, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "cached:", err)
		return 1
	}
	for _, warning := range cfg.Warnings {
		log.Warn().Msg(warning)
	}
	log.Info().
		Str("version", identity.Version()).
		Str("commit", identity.Commit()).
		Str("build_date", identity.BuildDate()).
		Str("dirty", identity.Dirty()).
		Str("go_version", identity.GoVersion()).
		Str("platform", identity.Platform()).
		Int64("max_disk_read_bytes_per_sec", cfg.Cache.MaxDiskReadBytesPerSec).
		Msg("starting")
	if cfg.SourcePath != "" {
		log.Info().
			Str("config_file", cfg.SourcePath).
			Str("listen", cfg.Server.Listen).
			Msg("config loaded")
	}

	origin, err := fsorigin.New(cfg.Server.Root, cfg.Server.AllowedPrefixes...)
	if err != nil {
		fmt.Fprintln(stderr, "cached:", err)
		return 1
	}
	defer origin.Close()

	cache, err := memorycache.New(memorycache.Options{
		Cap:    cfg.Cache.MaxSize, // hard cap: never overridable
		Shards: cfg.Cache.Shards,
		// Reservation-budget safety net: default disabled.
		MaxReservedRatio: cfg.Cache.MaxReservedRatio,
		// Fixed-window minimum-access admission gate: default disabled.
		MinAccesses:  cfg.Cache.MinAccesses,
		AccessWindow: cfg.Cache.AccessWindow,
		// Retention (ADR-0001): window + segmented main space, a
		// frequency sketch with aging, and byte-weightable increments.
		WindowRatio:     cfg.Cache.WindowRatio,
		ProtectedRatio:  cfg.Cache.ProtectedRatio,
		SketchWidthBits: cfg.Cache.SketchWidthBits,
		SketchAgingAdds: cfg.Cache.SketchAgingAdds,
		AdmissionWeight: cfg.Cache.AdmissionWeight,
		// Opt-in integrity mode (ticket 10): per-entry CRC32C at
		// admission, verified by the integrity sweep.
		IntegrityCheck: cfg.Cache.IntegrityCheck,
	})
	if err != nil {
		fmt.Fprintln(stderr, "cached:", err)
		return 1
	}

	// Compile the path rules (ticket 07, ADR-0003) into the runtime
	// matcher array. Load has already validated them — this builds the
	// serving object; an empty list compiles to the no-rules set.
	ruleSet, err := rules.Compile(cfg.Rules)
	if err != nil {
		fmt.Fprintln(stderr, "cached:", err)
		return 1
	}

	// One process-wide origin disk read rate limiter shared by all byte
	// read paths (sync fills, async loaders, BYPASS streams, prefill).
	// Zero disables the limit (nil limiter, no wrapping).
	diskReadLimiter := ratelimit.New(cfg.Cache.MaxDiskReadBytesPerSec)

	// Autoindex (ticket 08): listings ride the same cache machinery as
	// files, with their rules matched as path_type: dir.
	files := app.NewFileServerWithAutoIndex(origin, cache, cfg.Cache.MaxEntrySize, cfg.Cache.SyncFillMax, cfg.Cache.RevalidateTTL, ruleSet, cfg.Autoindex.Mode, app.WithDiskReadLimiter(diskReadLimiter))

	// Optional restart prefill (entry list): enabled only when a path is
	// configured. The store persists only origin-file keys; the runtime
	// loads and prefills them in the background while serving normally.
	var entryList *app.EntryList
	if cfg.Cache.EntryListPath != "" {
		entryList = app.NewEntryList(files, entrylist.New(cfg.Cache.EntryListPath), app.EntryListOptions{
			Interval: cfg.Cache.EntryListInterval,
		}, log)
	}

	// The process metrics (ticket 09): the middleware wrapping the
	// main handler records each completed request's latency by
	// decision; the admin listener's /metrics exposes it with the
	// cache's aggregates.
	m := httpapi.NewMetrics(cache, diskReadLimiter)

	servers := []app.Server{
		httpapi.New(
			m.Middleware(httpapi.NewHandler(files)),
			httpapi.Options{
				ListenAddr:     cfg.Server.Listen,
				UnixSocketMode: cfg.Server.UnixSocketMode,
				H2C:            cfg.HTTP.H2C, // h2c (prior knowledge) + HTTP/1.1 on one listener
				ReadTimeout:    cfg.HTTP.ReadTimeout,
				WriteTimeout:   cfg.HTTP.WriteTimeout, // 0 = unlimited: large slow downloads must not be cut
				IdleTimeout:    cfg.HTTP.IdleTimeout,
				MaxHeaderBytes: cfg.HTTP.MaxHeaderBytes,
			},
		),
	}

	// The admin listener (ticket 09): a second server hosting /healthz,
	// /metrics, and /api/* — omitted disables it entirely. It rises and
	// falls with the main listener through the same lifecycle.
	if cfg.Admin.Listen != "" {
		servers = append(servers, httpapi.New(
			httpapi.NewAdmin(files, cache, origin, cfg, m, log),
			httpapi.Options{
				ListenAddr:     cfg.Admin.Listen,
				ReadTimeout:    cfg.HTTP.ReadTimeout,
				WriteTimeout:   cfg.HTTP.WriteTimeout,
				IdleTimeout:    cfg.HTTP.IdleTimeout,
				MaxHeaderBytes: cfg.HTTP.MaxHeaderBytes,
			},
		))
		log.Info().Str("addr", cfg.Admin.Listen).Msg("admin listening")
	}

	// One lifecycle for every listener: bind all or nothing, serve
	// concurrently, drain under the one shared deadline.
	srv := app.NewMultiServer(servers...)

	// The self-audit sweeps (ticket 10, GLOSSARY: Reconcile) ride the
	// same lifecycle: started with the servers on their configured
	// cadences (drift always; checksum verification when the opt-in
	// integrity mode is on), stopped before the loaders drain so no
	// sweep ticks behind a shutdown. A fully disabled configuration
	// (zero intervals, mode off) is a no-op start.
	stopSweeps := app.NewSweeper(cache, log, app.SweeperOptions{
		ReconcileInterval: cfg.Cache.ReconcileInterval,
		IntegrityCheck:    cfg.Cache.IntegrityCheck,
		IntegrityInterval: cfg.Cache.IntegrityInterval,
	}).Start(ctx)

	// Start the background prefill before serving; it never blocks
	// listening/readiness and is canceled with ctx on shutdown.
	var stopEntryList func()
	if entryList != nil {
		stopEntryList = entryList.Start(ctx)
	}

	// Stop background loaders after the HTTP servers have drained:
	// request goroutines are the only spawners, so no new fill can
	// start from here, and every in-flight one is cancelled (the spec's
	// "cancel async fills") — its reservation unwinds through the
	// fill pipeline's release path, never delaying the shutdown on a
	// stalled origin read.
	stopLoaders := files.Shutdown

	if err := app.Run(ctx, log, srv, app.RunOptions{ShutdownTimeout: cfg.HTTP.ShutdownTimeout}); err != nil {
		log.Error().Err(err).Msg("startup failed")
		if stopEntryList != nil {
			stopEntryList()
		}
		stopSweeps()
		stopLoaders()
		return 1
	}
	if stopEntryList != nil {
		stopEntryList()
	}
	stopSweeps()
	stopLoaders()
	if entryList != nil {
		// Final snapshot after the servers drained and loaders/prefill
		// stopped: the cache state is stable. Errors are logged inside
		// SaveFinal; a prefill interrupted mid-pass skips the save so
		// the previous list is preserved.
		_ = entryList.SaveFinal()
	}
	return 0
}
