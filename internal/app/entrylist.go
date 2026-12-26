// entrylist.go is the restart warm-up runtime: load the persisted
// ordered origin-file key list, prefill those entries from the origin
// in the background (rate-limited, cancellable, respecting current
// rules and the cache's hard cap), and periodically snapshot the
// current key list back to the store. Prefill is not user traffic: it
// bypasses admission/gate accounting and reports its own dedicated
// observation counters. A restart interrupted mid-prefill never
// overwrites the persisted list with a partial subset.

package app

import (
	"context"
	"errors"
	"io/fs"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/domain"
)

// EntryListOptions tunes the restart warm-up runtime.
type EntryListOptions struct {
	// Path is the persisted list path (for logs/diagnostics only; the
	// store owns the actual I/O).
	Path string

	// Interval enables periodic entry-list snapshots; zero disables
	// them (graceful shutdown still saves the final snapshot).
	Interval time.Duration

	// PrefillBytesPerSec caps the aggregate origin read rate during
	// prefill; zero disables pacing.
	PrefillBytesPerSec int64
}

// EntryList coordinates background prefill and entry-list snapshots.
type EntryList struct {
	files       *FileServer
	store       domain.EntryListStore
	log         zerolog.Logger
	opts        EntryListOptions
	rate        int64
	prefillDone atomic.Bool
}

// NewEntryList builds the runtime over one serving stack and store.
func NewEntryList(files *FileServer, store domain.EntryListStore, opts EntryListOptions, log zerolog.Logger) *EntryList {
	rate := opts.PrefillBytesPerSec
	if rate < 0 {
		rate = 0
	}
	return &EntryList{files: files, store: store, log: log, opts: opts, rate: rate}
}

// Start launches the prefill/snapshot goroutine until the returned stop
// cancels and waits for a clean exit (the Sweeper.Start pattern). The
// goroutine never blocks listening or readiness.
func (e *EntryList) Start(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// run loads the list, prefills keys in persisted order, then ticks
// periodic snapshots until canceled. An interrupted prefill leaves
// prefillDone false so SaveFinal skips overwriting the old list.
func (e *EntryList) run(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	keys, err := e.store.Load()
	switch {
	case err == nil:
		e.log.Info().Str("path", e.opts.Path).Int("entries", len(keys)).Msg("entry list loaded")
	case errors.Is(err, domain.ErrEntryListNotFound):
		e.log.Info().Str("path", e.opts.Path).Msg("entry list not found; starting cold")
		keys = nil
	default:
		e.log.Warn().Err(err).Str("path", e.opts.Path).Msg("entry list unreadable; starting cold")
		keys = nil
	}

	total := len(keys)
	if total > 0 {
		e.files.cache.RecordPrefillStart(total)
		e.log.Info().
			Int("total_entries", total).
			Int64("rate_bytes_per_sec", e.rate).
			Msg("prefill started")
	}

	start := time.Now()
	var loaded, skipped, failed int
	var restoredBytes int64
	processed := 0
	for _, key := range keys {
		if ctx.Err() != nil {
			break
		}
		outcome, nbytes := e.prefillKey(ctx, key)
		if outcome == prefillAborted {
			break
		}
		processed++
		switch outcome {
		case prefillLoaded:
			loaded++
			restoredBytes += nbytes
			e.files.cache.RecordPrefillResult(domain.PrefillLoadedResult, nbytes)
		case prefillSkipped:
			skipped++
			e.files.cache.RecordPrefillResult(domain.PrefillSkippedResult, 0)
		case prefillFailed:
			failed++
			e.files.cache.RecordPrefillResult(domain.PrefillFailedResult, 0)
		}
	}

	remaining := total - processed
	if total > 0 {
		e.files.cache.RecordPrefillStop()
	}
	complete := ctx.Err() == nil && remaining == 0
	e.prefillDone.Store(complete)
	dur := time.Since(start)
	if total > 0 {
		ev := e.log.Info()
		if !complete {
			ev = e.log.Warn()
		}
		msg := "prefill finished"
		if !complete {
			msg = "prefill interrupted"
		}
		ev.
			Int("loaded", loaded).
			Int64("bytes", restoredBytes).
			Int("skipped", skipped).
			Int("failed", failed).
			Int("remaining", remaining).
			Dur("duration", dur).
			Msg(msg)
	}
	if !complete {
		return
	}

	if e.opts.Interval <= 0 {
		<-ctx.Done()
		return
	}
	ticker := time.NewTicker(e.opts.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.saveSnapshot("periodic", false)
		}
	}
}

// prefillOutcome is one key's prefill result (or aborted mid-key).
type prefillOutcome uint8

const (
	prefillLoaded prefillOutcome = iota
	prefillSkipped
	prefillFailed
	prefillAborted
)

// prefillKey reproduces the serving path's rule/size decisions for one
// key and, when allowed, prefills it from the confined origin. Causes
// are logged at debug only; the per-pass summary carries the counts.
func (e *EntryList) prefillKey(ctx context.Context, key string) (prefillOutcome, int64) {
	if domain.IsListingKey(key) {
		e.log.Debug().Str("key", key).Str("reason", "synthetic_listing_key").Msg("prefill skipped")
		return prefillSkipped, 0
	}
	s := e.files
	urlPath := "/" + key
	if s.rules.Never(urlPath, domain.PathTypeFile) {
		e.log.Debug().Str("key", key).Str("reason", "cache_never_rule").Msg("prefill skipped")
		return prefillSkipped, 0
	}
	st, err := s.src.Stat(key)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			e.log.Debug().Str("key", key).Str("reason", "origin_missing").Msg("prefill skipped")
			return prefillSkipped, 0
		}
		e.log.Debug().Err(err).Str("key", key).Str("reason", "origin_stat_failed").Msg("prefill failed")
		return prefillFailed, 0
	}
	if st.IsDir {
		e.log.Debug().Str("key", key).Str("reason", "origin_not_a_file").Msg("prefill skipped")
		return prefillSkipped, 0
	}
	aspects := s.rules.Match(urlPath, st.Size, domain.PathTypeFile)
	if aspects.Cache == domain.CacheNever {
		e.log.Debug().Str("key", key).Str("reason", "cache_never_rule").Msg("prefill skipped")
		return prefillSkipped, 0
	}
	if aspects.Cache != domain.CacheAlways && st.Size > s.maxEntrySize {
		e.log.Debug().Str("key", key).Str("reason", "over_max_entry_size").Msg("prefill skipped")
		return prefillSkipped, 0
	}

	f, err := s.src.Open(key)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			e.log.Debug().Str("key", key).Str("reason", "origin_missing").Msg("prefill skipped")
			return prefillSkipped, 0
		}
		e.log.Debug().Err(err).Str("key", key).Str("reason", "origin_open_failed").Msg("prefill failed")
		return prefillFailed, 0
	}
	pf := &pacedPrefillFile{
		File:        &cancelableFile{File: f, ctx: ctx},
		ctx:         ctx,
		bytesPerSec: e.rate,
	}
	entry, stored, err := s.cache.Prefill(key, pf)
	_ = f.Close()
	if err != nil {
		if ctx.Err() != nil {
			return prefillAborted, 0
		}
		e.log.Debug().Err(err).Str("key", key).Str("reason", "prefill_failed").Msg("prefill failed")
		return prefillFailed, 0
	}
	if !stored {
		e.log.Debug().Str("key", key).Str("reason", "not_stored").Msg("prefill skipped")
		return prefillSkipped, 0
	}
	return prefillLoaded, entry.Size
}

// prefillReadChunk bounds one paced prefill read so the limiter paces
// large files smoothly rather than after whole-buffer reads.
const prefillReadChunk = 64 << 10

// pacedPrefillFile wraps an origin file with the prefill byte rate
// limit and context cancellation. A zero rate leaves reads unpaced;
// cancellation while sleeping discards the just-read bytes so the fill
// unwinds through the normal reservation-release path instead of
// committing after shutdown began.
type pacedPrefillFile struct {
	domain.File
	ctx         context.Context
	bytesPerSec int64
}

func (p *pacedPrefillFile) Read(b []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	if p.bytesPerSec > 0 && len(b) > prefillReadChunk {
		b = b[:prefillReadChunk]
	}
	n, err := p.File.Read(b)
	if n > 0 && p.bytesPerSec > 0 {
		wait := time.Duration(float64(n) * float64(time.Second) / float64(p.bytesPerSec))
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-p.ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return 0, p.ctx.Err()
			case <-timer.C:
			}
		}
	}
	return n, err
}

// PrefillDone reports whether the startup prefill pass completed
// naturally (false while it is still running, or if it was interrupted
// by cancellation before finishing).
func (e *EntryList) PrefillDone() bool { return e.prefillDone.Load() }

// SaveFinal snapshots the current entry list after a normal shutdown.
// It refuses to overwrite the persisted list when prefill did not finish
// (a fast restart mid-prefill would otherwise truncate the old list).
func (e *EntryList) SaveFinal() error {
	if !e.prefillDone.Load() {
		e.log.Info().Str("path", e.opts.Path).Msg("entry list save skipped: prefill incomplete")
		return nil
	}
	return e.saveSnapshot("final", true)
}

// saveSnapshot writes one atomic snapshot of the cache's current
// origin-file key list, recording save failures for observation and
// logging them without crashing the process.
func (e *EntryList) saveSnapshot(reason string, successAtInfo bool) error {
	keys := e.files.cache.PrefillKeys()
	if err := e.store.Save(keys); err != nil {
		e.files.cache.RecordEntryListSaveError()
		e.log.Error().Err(err).Str("path", e.opts.Path).Str("save", reason).Msg("entry list save failed")
		return err
	}
	ev := e.log.Debug()
	if successAtInfo {
		ev = e.log.Info()
	}
	ev.Str("path", e.opts.Path).Int("entries", len(keys)).Str("save", reason).Msg("entry list saved")
	return nil
}

// compile-time reminder that the paced file is a domain.File.
var _ domain.File = (*pacedPrefillFile)(nil)
