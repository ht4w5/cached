// entrylist.go is the restart prefill runtime: load the persisted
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
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/domain"
)

// EntryListOptions tunes the restart prefill runtime.
type EntryListOptions struct {
	// Interval enables periodic entry-list snapshots; zero disables
	// them (graceful shutdown still saves the final snapshot).
	Interval time.Duration

	// PrefillBytesPerSec caps the aggregate origin read rate during
	// prefill; zero disables pacing. Negative values normalize to zero.
	PrefillBytesPerSec int64
}

// EntryList coordinates background prefill and entry-list snapshots.
type EntryList struct {
	files       *FileServer
	store       domain.EntryListStore
	log         zerolog.Logger
	opts        EntryListOptions
	prefillDone atomic.Bool
	loadFailed  atomic.Bool
}

// NewEntryList builds the runtime over one serving stack and store.
func NewEntryList(files *FileServer, store domain.EntryListStore, opts EntryListOptions, log zerolog.Logger) *EntryList {
	if opts.PrefillBytesPerSec < 0 {
		opts.PrefillBytesPerSec = 0
	}
	return &EntryList{files: files, store: store, log: log, opts: opts}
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
// prefillDone false so SaveFinal skips overwriting the old list; an
// unreadable list sets loadFailed and disables every save instead.
func (e *EntryList) run(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	path := e.store.Path()
	keys, err := e.store.Load()
	switch {
	case err == nil:
		e.log.Info().Str("path", path).Int("entries", len(keys)).Msg("entry list loaded")
	case errors.Is(err, domain.ErrEntryListNotFound):
		e.log.Info().Str("path", path).Msg("entry list not found; starting cold")
		keys = nil
	default:
		e.loadFailed.Store(true)
		e.log.Warn().Err(err).Str("path", path).
			Msg("entry list unreadable; starting cold (entry-list saves disabled until the file is fixed or removed)")
		return
	}

	total := len(keys)
	if total > 0 {
		e.files.cache.RecordPrefillStart(total)
		e.log.Info().
			Int("total_entries", total).
			Int64("rate_bytes_per_sec", e.opts.PrefillBytesPerSec).
			Msg("prefill started")
	}

	start := time.Now()
	var totals prefillTotals
	processed := 0
	interrupted := false
	for _, key := range keys {
		if ctx.Err() != nil {
			interrupted = true
			break
		}
		attempt := e.prefillAttempt(ctx, key)
		if attempt.aborted {
			interrupted = true
			break
		}
		processed++
		totals.add(attempt.result, attempt.bytes)
		e.files.cache.RecordPrefillResult(attempt.result, attempt.bytes)
	}

	remaining := total - processed
	if total > 0 {
		e.files.cache.RecordPrefillStop()
	}
	complete := !interrupted && processed == total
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
			Int("loaded", totals.loaded).
			Int64("bytes", totals.bytes).
			Int("skipped", totals.skipped).
			Int("failed", totals.failed).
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

// prefillTotals accumulates one pass's counts for the completion log.
type prefillTotals struct {
	loaded  int
	skipped int
	failed  int
	bytes   int64
}

func (t *prefillTotals) add(kind domain.PrefillResult, bytes int64) {
	switch kind {
	case domain.PrefillLoadedResult:
		t.loaded++
		t.bytes += bytes
	case domain.PrefillSkippedResult:
		t.skipped++
	case domain.PrefillFailedResult:
		t.failed++
	}
}

// prefillAttempt is one key's prefill result, or aborted when context
// cancellation interrupted the fill mid-key.
type prefillAttempt struct {
	result  domain.PrefillResult
	bytes   int64
	aborted bool
}

// prefillAttempt resolves one key under the current policy (via the
// FileServer's own decision path), then prefills it under the rate
// limit and cancellation. Per-key causes are debug logs; the pass
// summary carries the counts.
func (e *EntryList) prefillAttempt(ctx context.Context, key string) prefillAttempt {
	cand := e.files.openPrefillCandidate(key)
	if cand.err != nil {
		e.log.Debug().Err(cand.err).Str("key", key).Str("reason", cand.reason).Msg("prefill failed")
		return prefillAttempt{result: domain.PrefillFailedResult}
	}
	if cand.reason != "" {
		e.log.Debug().Str("key", key).Str("reason", cand.reason).Msg("prefill skipped")
		return prefillAttempt{result: domain.PrefillSkippedResult}
	}

	f := cand.file
	pf := &pacedPrefillFile{
		File:        &cancelableFile{File: f, ctx: ctx},
		ctx:         ctx,
		bytesPerSec: e.opts.PrefillBytesPerSec,
	}
	entry, stored, err := e.files.cache.Prefill(key, pf)
	_ = f.Close()
	if err != nil {
		if ctx.Err() != nil {
			return prefillAttempt{aborted: true}
		}
		e.log.Debug().Err(err).Str("key", key).Str("reason", "prefill_failed").Msg("prefill failed")
		return prefillAttempt{result: domain.PrefillFailedResult}
	}
	if !stored {
		e.log.Debug().Str("key", key).Str("reason", "not_stored").Msg("prefill skipped")
		return prefillAttempt{result: domain.PrefillSkippedResult}
	}
	return prefillAttempt{result: domain.PrefillLoadedResult, bytes: entry.Size}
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
// (a fast restart mid-prefill would otherwise truncate the old list) or
// when the existing list was unreadable at startup.
func (e *EntryList) SaveFinal() error {
	path := e.store.Path()
	if e.loadFailed.Load() {
		e.log.Info().Str("path", path).Msg("entry list save skipped: entry list unreadable")
		return nil
	}
	if !e.prefillDone.Load() {
		e.log.Info().Str("path", path).Msg("entry list save skipped: prefill incomplete")
		return nil
	}
	return e.saveSnapshot("final", true)
}

// saveSnapshot writes one atomic snapshot of the cache's current
// origin-file key list, recording save failures for observation and
// logging them without crashing the process.
func (e *EntryList) saveSnapshot(reason string, successAtInfo bool) error {
	path := e.store.Path()
	keys := e.files.cache.EntryListKeys()
	if err := e.store.Save(keys); err != nil {
		e.files.cache.RecordEntryListSaveError()
		e.log.Error().Err(err).Str("path", path).Str("save", reason).Msg("entry list save failed")
		return err
	}
	ev := e.log.Debug()
	if successAtInfo {
		ev = e.log.Info()
	}
	ev.Str("path", path).Int("entries", len(keys)).Str("save", reason).Msg("entry list saved")
	return nil
}

// compile-time reminder that the paced file is a domain.File.
var _ domain.File = (*pacedPrefillFile)(nil)
