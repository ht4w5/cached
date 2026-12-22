// Sweeper tests: the periodic self-audit loops' own behavior — cadence,
// findings-to-logs propagation, and the start/stop lifecycle — against
// a scripted Auditor double at the domain seam. The sweeps' detection
// logic lives in memorycache and is tested there; these tests pin the
// scheduling contract the composition root relies on.

package app

import (
	"bytes"
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/domain"
)

// fakeAuditor scripts the sweeps' findings: every Reconcile call
// returns the scripted drift, every VerifyIntegrity call the scripted
// corruptions, and both count their invocations.
type fakeAuditor struct {
	drift      []domain.DriftFinding
	corruption []domain.IntegrityFinding

	reconciles atomic.Int64
	verifies   atomic.Int64
}

func (f *fakeAuditor) Reconcile() []domain.DriftFinding {
	f.reconciles.Add(1)
	return f.drift
}

func (f *fakeAuditor) VerifyIntegrity() []domain.IntegrityFinding {
	f.verifies.Add(1)
	return f.corruption
}

// newSweeperLog builds a zerolog logger over a buffer the tests assert
// against.
func newSweeperLog() (zerolog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return zerolog.New(&buf), &buf
}

func TestSweeperRunsReconcileOnItsCadence(t *testing.T) {
	// A positive reconcile interval schedules the drift sweep: over a
	// comfortably long window the auditor is called repeatedly, and a
	// drift finding becomes an error log naming the shard, the
	// counter's claim, and the recomputed truth.
	auditor := &fakeAuditor{drift: []domain.DriftFinding{
		{Shard: 7, Counted: 4096, Actual: 4000},
	}}
	log, logbuf := newSweeperLog()
	s := NewSweeper(auditor, log, SweeperOptions{ReconcileInterval: 5 * time.Millisecond})

	stop := s.Start(context.Background())
	time.Sleep(150 * time.Millisecond)
	stop() // waits for Run's exit: no log write can race the reads below

	if got := auditor.reconciles.Load(); got < 3 {
		t.Errorf("reconcile calls = %d, want at least 3 over the window", got)
	}
	out := logbuf.String()
	if !strings.Contains(out, `"level":"error"`) {
		t.Errorf("drift finding was not logged at error level: %q", out)
	}
	for _, want := range []string{"drift", `"shard":7`, `"counted_bytes":4096`, `"actual_bytes":4000`} {
		if !strings.Contains(out, want) {
			t.Errorf("drift log missing %s: %q", want, out)
		}
	}
}

func TestSweeperLogsIntegrityFailuresAsWarnings(t *testing.T) {
	// The integrity sweep runs only with the mode on: its cadence is
	// its own, and a corrupted entry becomes a warn log naming the key
	// and size. (Eviction already happened by the time the finding
	// reaches the sweeper — the cache owns that, and its tests pin it.)
	auditor := &fakeAuditor{corruption: []domain.IntegrityFinding{
		{Key: "dists/Release", Size: 512},
	}}
	log, logbuf := newSweeperLog()
	s := NewSweeper(auditor, log, SweeperOptions{
		IntegrityCheck:    true,
		IntegrityInterval: 5 * time.Millisecond,
	})

	stop := s.Start(context.Background())
	time.Sleep(150 * time.Millisecond)
	stop() // waits for Run's exit: no log write can race the reads below

	if got := auditor.verifies.Load(); got < 3 {
		t.Errorf("verify calls = %d, want at least 3 over the window", got)
	}
	if got := auditor.reconciles.Load(); got != 0 {
		t.Errorf("reconcile calls = %d, want 0 (no reconcile interval configured)", got)
	}
	out := logbuf.String()
	if !strings.Contains(out, `"level":"warn"`) {
		t.Errorf("integrity finding was not logged at warn level: %q", out)
	}
	for _, want := range []string{"corrupted", `"key":"dists/Release"`, `"size":512`} {
		if !strings.Contains(out, want) {
			t.Errorf("integrity log missing %s: %q", want, out)
		}
	}
}

func TestSweeperSkipsIntegrityWhenModeIsOff(t *testing.T) {
	// Opt-in means opt-in: an integrity interval alone, without the
	// mode, never schedules the verification sweep.
	auditor := &fakeAuditor{}
	log, _ := newSweeperLog()
	s := NewSweeper(auditor, log, SweeperOptions{
		ReconcileInterval: 5 * time.Millisecond,
		IntegrityInterval: 5 * time.Millisecond, // no IntegrityCheck
	})

	ctx, cancel := context.WithCancel(context.Background())
	go s.Run(ctx)
	time.Sleep(100 * time.Millisecond)
	cancel()

	if got := auditor.verifies.Load(); got != 0 {
		t.Errorf("verify calls = %d, want 0 (integrity mode is off)", got)
	}
	if got := auditor.reconciles.Load(); got == 0 {
		t.Error("reconcile calls = 0, want the configured reconcile sweep running")
	}
}

func TestSweeperWithoutSweepsRunsNothing(t *testing.T) {
	// Zero intervals disable their sweeps (the documented config
	// semantic): Run stays parked until canceled and never touches
	// the auditor.
	auditor := &fakeAuditor{}
	log, _ := newSweeperLog()
	s := NewSweeper(auditor, log, SweeperOptions{})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if got := auditor.reconciles.Load() + auditor.verifies.Load(); got != 0 {
		t.Errorf("sweep calls = %d, want 0 (every sweep is disabled)", got)
	}
}

func TestSweeperStartStopsWithTheLifecycle(t *testing.T) {
	// The composition root's lifecycle contract: Start runs the enabled
	// sweeps on a goroutine (and logs that they started, with their
	// cadences), the returned stop cancels and waits, and a disabled
	// configuration is a no-op start.
	auditor := &fakeAuditor{}
	log, logbuf := newSweeperLog()

	// Disabled: nothing starts, stop is a no-op.
	idle := NewSweeper(auditor, log, SweeperOptions{})
	if idle.Enabled() {
		t.Error("Enabled with no sweeps configured = true, want false")
	}
	idle.Start(context.Background())()

	// Enabled: the sweeps run, then stop returns only once Run has.
	s := NewSweeper(auditor, log, SweeperOptions{
		ReconcileInterval: 5 * time.Millisecond,
		IntegrityCheck:    true,
		IntegrityInterval: 7 * time.Millisecond,
	})
	if !s.Enabled() {
		t.Fatal("Enabled with both sweeps configured = false, want true")
	}
	stop := s.Start(context.Background())
	time.Sleep(100 * time.Millisecond)
	stop() // must return without hanging: Run is done before it does

	if got := auditor.reconciles.Load(); got == 0 {
		t.Error("reconcile calls = 0, want the started sweep running")
	}
	if got := auditor.verifies.Load(); got == 0 {
		t.Error("verify calls = 0, want the started sweep running")
	}
	out := logbuf.String()
	// zerolog's default DurationFieldUnit is the millisecond, so the
	// cadences log as plain ms counts.
	for _, want := range []string{
		`"message":"reconcile sweep started"`, `"interval":5`,
		`"message":"integrity sweep started"`, `"interval":7`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("start log missing %s: %q", want, out)
		}
	}

	// A second stop is safe to call (composition roots may defer it
	// while also calling it inline).
	stop()
}
