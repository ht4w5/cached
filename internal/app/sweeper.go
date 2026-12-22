// sweeper.go drives the cache's periodic self-audits (ticket 10,
// GLOSSARY: Reconcile — never "scrub", never "gc"): the composition
// root starts the enabled sweeps with the servers and stops them on
// shutdown. The sweeper owns only cadence and consequence — each tick
// calls the cache's Auditor seam, logs every finding (drift as an
// error, a corrupted entry as a warn after the cache already evicted
// it), and leaves all counting to the cache's own Stats counters.

package app

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/domain"
)

// SweeperOptions mirrors the cache configuration's sweep keys.
type SweeperOptions struct {
	// ReconcileInterval is the accounting drift sweep's cadence
	// (cache.reconcile_interval, default 1m). Zero disables the sweep.
	ReconcileInterval time.Duration

	// IntegrityCheck mirrors cache.integrity_check (default off): the
	// cache computes per-entry CRC32C checksums at admission and the
	// integrity sweep verifies them.
	IntegrityCheck bool

	// IntegrityInterval is the checksum verification sweep's cadence
	// (cache.integrity_interval, default 10m — deliberately slower
	// than the reconcile sweep: hashing the whole cache every minute
	// would burn CPU). Zero disables the verification sweep.
	// Meaningful only with IntegrityCheck.
	IntegrityInterval time.Duration
}

// Sweeper schedules the two self-audit sweeps on one goroutine. The
// sweeps themselves are cheap and independent; a shard lock is held
// only briefly inside each (memorycache's contract), so neither sweep
// can make serving wait on the other.
type Sweeper struct {
	cache domain.Auditor
	log   zerolog.Logger
	opts  SweeperOptions
}

// NewSweeper builds the sweeper over one cache's audit seam. A nil
// logger is legal (zerolog's zero value discards) but the composition
// root always passes the process logger.
func NewSweeper(cache domain.Auditor, log zerolog.Logger, opts SweeperOptions) *Sweeper {
	return &Sweeper{cache: cache, log: log, opts: opts}
}

// Enabled reports whether any sweep is scheduled: a sweeper with every
// cadence at zero (or the integrity mode off) runs nothing, and its
// Start is a no-op.
func (s *Sweeper) Enabled() bool {
	if s.opts.ReconcileInterval > 0 {
		return true
	}
	return s.opts.IntegrityCheck && s.opts.IntegrityInterval > 0
}

// Start runs the enabled sweeps on a goroutine until the returned stop
// is called (or the parent context is canceled), logging each sweep's
// cadence as it starts. Stop cancels and waits for a clean exit — the
// shutdown path never leaves a sweep ticking behind it.
func (s *Sweeper) Start(ctx context.Context) (stop func()) {
	if !s.Enabled() {
		return func() {}
	}
	if s.opts.ReconcileInterval > 0 {
		s.log.Info().Dur("interval", s.opts.ReconcileInterval).Msg("reconcile sweep started")
	}
	if s.opts.IntegrityCheck && s.opts.IntegrityInterval > 0 {
		s.log.Info().Dur("interval", s.opts.IntegrityInterval).Msg("integrity sweep started")
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// Run drives both sweeps until ctx is canceled: the reconcile sweep on
// its cadence, the integrity sweep on its own (only with the mode on).
// Run returns when ctx is canceled; both tickers stop with it.
func (s *Sweeper) Run(ctx context.Context) {
	var reconcile, integrity <-chan time.Time
	if s.opts.ReconcileInterval > 0 {
		t := time.NewTicker(s.opts.ReconcileInterval)
		defer t.Stop()
		reconcile = t.C
	}
	if s.opts.IntegrityCheck && s.opts.IntegrityInterval > 0 {
		t := time.NewTicker(s.opts.IntegrityInterval)
		defer t.Stop()
		integrity = t.C
	}
	if reconcile == nil && integrity == nil {
		return // nothing enabled: park until canceled
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-reconcile:
			for _, f := range s.cache.Reconcile() {
				s.log.Error().
					Int("shard", f.Shard).
					Int64("counted_bytes", f.Counted).
					Int64("actual_bytes", f.Actual).
					Msg("reconcile sweep found accounting drift")
			}
		case <-integrity:
			for _, f := range s.cache.VerifyIntegrity() {
				s.log.Warn().
					Str("key", f.Key).
					Int64("size", f.Size).
					Msg("integrity sweep evicted a corrupted entry")
			}
		}
	}
}
