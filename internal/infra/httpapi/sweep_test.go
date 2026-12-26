// Sweep boundary tests (ticket 10): the self-audits observed through
// the HTTP seam — findings counted in the cache's counters surface in
// the /metrics exposition while the sweeps cycle, a corrupted path
// re-fills fresh after its eviction, the effective sweep keys appear
// in the /api/config dump, and a hammering load keeps being served
// while both sweeps run flat out. Injections go through exported
// entry fields the fixture legitimately holds; sweeps are triggered
// through the running Sweeper on fast cadences.

package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/infra/config"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/rules"
)

// sweepFixture is the full two-router stack with the self-audit slices
// wired: the cache is built from the configuration's own cache keys
// (so integrity_check: true really turns the mode on), and the sweeps
// are a Sweeper the test starts on fast cadences once its injections
// are in place. The sweeper logs into its own buffer — the admin
// router's request log goes elsewhere — so a stopped sweep leaves the
// buffer safe to read.
type sweepFixture struct {
	main  *httptest.Server
	admin *httptest.Server
	cache *memorycache.Cache
	files *app.FileServer
	log   *bytes.Buffer
}

// newSweepFixture composes the stack the way cmd/cached does. cfgYAML
// drives the cache section (integrity mode on when the test wants the
// checksum sweep); the sweep cadences stay in the test's hands via
// startSweeper.
func newSweepFixture(t *testing.T, cfgYAML string) *sweepFixture {
	t.Helper()
	root := newFixtureRepo(t)

	var path string
	if cfgYAML != "" {
		path = filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(cfgYAML), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(path, config.CLI{Root: root})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	origin, err := fsorigin.New(root)
	if err != nil {
		t.Fatalf("fsorigin.New: %v", err)
	}
	t.Cleanup(func() { origin.Close() })
	src := &countingSource{FileSource: origin}

	cache, err := memorycache.New(memorycache.Options{
		Cap:              cfg.Cache.MaxSize,
		Shards:           cfg.Cache.Shards,
		MaxReservedRatio: cfg.Cache.MaxReservedRatio,
		WindowRatio:      cfg.Cache.WindowRatio,
		ProtectedRatio:   cfg.Cache.ProtectedRatio,
		SketchWidthBits:  cfg.Cache.SketchWidthBits,
		AdmissionWeight:  cfg.Cache.AdmissionWeight,
		IntegrityCheck:   cfg.Cache.IntegrityCheck,
	})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}

	ruleSet, err := rules.Compile(cfg.Rules)
	if err != nil {
		t.Fatalf("rules.Compile: %v", err)
	}
	files := app.NewFileServer(src, cache, cfg.Cache.MaxEntrySize,
		cfg.Cache.SyncFillMax, cfg.Cache.RevalidateTTL, ruleSet)
	t.Cleanup(func() { stopLoaders(files) })

	m := NewMetrics(cache, nil)
	var logbuf bytes.Buffer // the sweeper's log; startSweeper wraps it

	main := httptest.NewServer(m.Middleware(NewHandler(files)))
	t.Cleanup(main.Close)
	// The admin router's request log must not race the sweep log's
	// readers: it gets a discard logger of its own.
	admin := httptest.NewServer(NewAdmin(files, cache, src, cfg, m, zerolog.New(io.Discard)))
	t.Cleanup(admin.Close)

	return &sweepFixture{
		main:  main,
		admin: admin,
		cache: cache,
		files: files,
		log:   &logbuf,
	}
}

// startSweeper runs the sweeps on the given cadences and returns the
// stop function (also registered as cleanup, and safe to call twice):
// after it returns, the sweep goroutine has exited and the log buffer
// is safe to read.
func (f *sweepFixture) startSweeper(t *testing.T, reconcileEvery, integrityEvery time.Duration) func() {
	t.Helper()
	s := app.NewSweeper(f.cache, zerolog.New(f.log), app.SweeperOptions{
		ReconcileInterval: reconcileEvery,
		IntegrityCheck:    integrityEvery > 0,
		IntegrityInterval: integrityEvery,
	})
	stop := s.Start(context.Background())
	t.Cleanup(stop)
	return stop
}

// sweepCounter scrapes /metrics and returns one named counter's value.
func sweepCounter(t *testing.T, f *sweepFixture, name string) float64 {
	t.Helper()
	_, body := adminGet(t, f.admin.URL+"/metrics")
	return parseExposition(t, body)[name]
}

// waitSweepCounter polls /metrics until the named counter reaches
// wantMin, failing the test if it never does within the deadline.
func waitSweepCounter(t *testing.T, f *sweepFixture, name string, wantMin float64, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if got := sweepCounter(t, f, name); got >= wantMin {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("%s did not reach %v within %v (last scrape: %v)",
				name, wantMin, within, sweepCounter(t, f, name))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// sweepMainGet drives one request through the main serving handler and
// returns the response and body (the admin fixture's mainGet shape,
// kept local so the two fixtures stay independent).
func sweepMainGet(t *testing.T, f *sweepFixture, path string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(f.main.URL + path)
	if err != nil {
		t.Fatalf("main GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read main GET %s body: %v", path, err)
	}
	return resp, buf.String()
}

func TestIntegrityFailuresSurfaceThroughMetrics(t *testing.T) {
	// End to end through the running loop: a corrupted entry is found
	// by the integrity sweep, evicted, warned about, counted in the
	// cache's counters, and visible in the /metrics exposition — and
	// the corrupted path then re-fills fresh origin bytes as a MISS.
	f := newSweepFixture(t, "cache:\n  integrity_check: true\n")

	// Warm the path: the MISS fills the entry (checksum stamped).
	resp, body := sweepMainGet(t, f, "/file.txt")
	if resp.Header.Get("Cached-Status") != "MISS" {
		t.Fatalf("warm GET: status %q, want MISS", resp.Header.Get("Cached-Status"))
	}

	// Corrupt the stored bytes through the entry handle the cache
	// legitimately returned. No sweep is running yet, so nothing races
	// the injection.
	if e, ok := f.cache.Lookup("file.txt"); !ok {
		t.Fatal("lookup after the warm GET: miss, want the filled entry")
	} else {
		e.Bytes[0] ^= 0xff
	}

	stop := f.startSweeper(t, 0, 5*time.Millisecond)
	waitSweepCounter(t, f, "cached_integrity_failures_total", 1, 5*time.Second)
	stop() // sweeps exited: the log buffer below is safe to read

	// The pre-registered counter was wired to the snapshot refresh —
	// and the drift counter stayed zero (the flip changed no bytes'
	// accounting; the eviction released the right amount).
	if got := sweepCounter(t, f, "cached_integrity_failures_total"); got < 1 {
		t.Errorf("cached_integrity_failures_total = %v, want >= 1", got)
	}
	if got := sweepCounter(t, f, "cached_reconcile_drift_total"); got != 0 {
		t.Errorf("cached_reconcile_drift_total = %v, want 0 (the eviction accounted exactly)", got)
	}

	// The warn log names the corrupted key.
	out := f.log.String()
	if !strings.Contains(out, `"level":"warn"`) || !strings.Contains(out, `"key":"file.txt"`) {
		t.Errorf("integrity warn log missing or wrong: %q", out)
	}
	if !strings.Contains(out, "corrupted") {
		t.Errorf("integrity warn log missing the corrupted-entry wording: %q", out)
	}

	// The corrupted entry was evicted: the next GET re-fills from the
	// origin and serves fresh bytes as a MISS.
	resp, body = sweepMainGet(t, f, "/file.txt")
	if resp.Header.Get("Cached-Status") != "MISS" {
		t.Fatalf("GET after eviction: status %q, want MISS", resp.Header.Get("Cached-Status"))
	}
	if len(body) != fileSize {
		t.Errorf("GET after eviction: body length = %d, want the fresh %d", len(body), fileSize)
	}
	if want := fileContent(); body != want {
		t.Error("GET after eviction served bytes that are not the fresh origin content")
	}
}

func TestReconcileDriftSurfacesThroughMetrics(t *testing.T) {
	// End to end through the running loop: a shard whose accounting
	// counter disagrees with the bytes actually stored is reported by
	// the reconcile sweep — an error log naming the drift, and the
	// pre-registered drift counter visible in /metrics.
	f := newSweepFixture(t, "")

	// Warm the path, then desync: the stored value shrinks without the
	// accounting counter hearing about it.
	if resp, _ := sweepMainGet(t, f, "/sub/nested.txt"); resp.Header.Get("Cached-Status") != "MISS" {
		t.Fatalf("warm GET sub/nested.txt: status %q, want MISS", resp.Header.Get("Cached-Status"))
	}
	if e, ok := f.cache.Lookup("sub/nested.txt"); !ok {
		t.Fatal("lookup sub/nested.txt after the warm GET: miss")
	} else {
		e.Bytes = e.Bytes[:5]
	}

	stop := f.startSweeper(t, 5*time.Millisecond, 0)
	waitSweepCounter(t, f, "cached_reconcile_drift_total", 1, 5*time.Second)
	stop() // sweeps exited: the log buffer below is safe to read

	if got := sweepCounter(t, f, "cached_reconcile_drift_total"); got < 1 {
		t.Errorf("cached_reconcile_drift_total = %v, want >= 1", got)
	}
	if got := sweepCounter(t, f, "cached_integrity_failures_total"); got != 0 {
		t.Errorf("cached_integrity_failures_total = %v, want 0 (integrity mode is off)", got)
	}
	out := f.log.String()
	if !strings.Contains(out, `"level":"error"`) || !strings.Contains(out, "drift") {
		t.Errorf("drift error log missing or wrong: %q", out)
	}
	if !strings.Contains(out, `"counted_bytes"`) || !strings.Contains(out, `"actual_bytes"`) {
		t.Errorf("drift error log missing the counted/actual fields: %q", out)
	}
}

func TestSweepCyclesNeverStallServing(t *testing.T) {
	// The lock-discipline contract under load: with both sweeps cycling
	// flat out against an integrity-mode cache, a hammering load keeps
	// being served — every request completes with its full body, none
	// of them anywhere near a stall, and the hammer as a whole makes
	// continuous progress.
	f := newSweepFixture(t, "cache:\n  integrity_check: true\n")

	// Warm both paths so the hammering is HIT-shaped (the revalidate
	// stat rides along, like real serving).
	for _, p := range []string{"/file.txt", "/sub/nested.txt"} {
		sweepMainGet(t, f, p)
	}
	f.startSweeper(t, 2*time.Millisecond, 2*time.Millisecond)

	const (
		workers      = 8
		perWorker    = 150
		wantSlowest  = 500 * time.Millisecond
		wantDeadline = 10 * time.Second
	)
	paths := []string{"/file.txt", "/sub/nested.txt"}
	wantLen := map[string]int{
		paths[0]: fileSize,
		paths[1]: len("nested content"),
	}

	var (
		wg      sync.WaitGroup
		slowest int64 // nanos of the slowest single request
		mu      sync.Mutex
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				path := paths[(w+i)%len(paths)]
				start := time.Now()
				resp, err := http.Get(f.main.URL + path)
				if err != nil {
					t.Errorf("GET %s: %v", path, err)
					return
				}
				var buf bytes.Buffer
				_, readErr := buf.ReadFrom(resp.Body)
				resp.Body.Close()
				dur := time.Since(start)
				if readErr != nil {
					t.Errorf("GET %s: read body: %v", path, readErr)
					return
				}
				if resp.StatusCode != http.StatusOK {
					t.Errorf("GET %s: status = %d, want 200", path, resp.StatusCode)
					return
				}
				if buf.Len() != wantLen[path] {
					t.Errorf("GET %s: body length = %d, want %d", path, buf.Len(), wantLen[path])
					return
				}
				mu.Lock()
				if dur.Nanoseconds() > slowest {
					slowest = dur.Nanoseconds()
				}
				mu.Unlock()
			}
		}(w)
	}

	// Progress assertion: the hammer must complete as a whole — a
	// sweep hogging a shard lock would show up as a stalled hammer,
	// not as microsecond jitter.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wantDeadline):
		t.Fatal("the hammering load stalled while the sweeps cycled")
	}
	if time.Duration(slowest) > wantSlowest {
		t.Errorf("slowest request = %v, want under %v while sweeps cycled",
			time.Duration(slowest), wantSlowest)
	}
}

func TestSweepKeysAppearInConfigDump(t *testing.T) {
	// The effective-config dump reports what is actually running, so
	// the three sweep keys it now carries must surface with their
	// configured values — the operator can verify both sweeps' cadences
	// and the integrity mode without reading the file.
	f := newAdminFixture(t, `
cache:
  reconcile_interval: 45s
  integrity_check: true
  integrity_interval: 2m
`)

	_, body := adminGet(t, f.admin.URL+"/api/config")
	var dump struct {
		Cache struct {
			ReconcileInterval string `json:"reconcile_interval"`
			IntegrityCheck    bool   `json:"integrity_check"`
			IntegrityInterval string `json:"integrity_interval"`
		} `json:"cache"`
	}
	decodeJSON(t, "/api/config", body, &dump)

	if dump.Cache.ReconcileInterval != "45s" {
		t.Errorf("cache.reconcile_interval = %q, want \"45s\"", dump.Cache.ReconcileInterval)
	}
	if !dump.Cache.IntegrityCheck {
		t.Error("cache.integrity_check = false, want the configured true")
	}
	if dump.Cache.IntegrityInterval != "2m0s" {
		t.Errorf("cache.integrity_interval = %q, want \"2m0s\"", dump.Cache.IntegrityInterval)
	}
}
