// Command soak drives the memory-soak verification (ticket 11, PLAN
// "Verification"): it builds and runs the real cached binary against a
// generated fixture repo whose total exceeds the cache cap, hammers
// the serving listener with a mirror-shaped mix (hot metadata, async
// fill territory, a `cache: always` pin, an over-cap `always` refusal,
// and a `cache: never` stream), and samples RSS + /metrics while the
// reconcile and integrity sweeps run on shortened cadences.
//
// The gates it asserts (exit non-zero on any failure):
//
//   - no OOM: the process survives the whole run and exits 0 on SIGTERM;
//   - no drift: cached_reconcile_drift_total == 0 at every scrape;
//   - no corruption: cached_integrity_failures_total == 0 at every
//     scrape (integrity_check is ON, so the claim is meaningful);
//   - the hard cap: accounted + reserved ≤ cap at every scrape;
//   - RSS plateau: RSS stays under the GOMEMLIMIT bound (cap + 2GiB)
//     everywhere and stops growing in the second half (no leak shape);
//   - serving correctness: every response body verified byte-for-byte
//     against a CRC32C computed at fixture-generation time;
//   - coverage: the pin, the cap refusal, the never-bypass, async and
//     sync fills, evictions, and every decision actually occurred.
//
// Scaling (documented for the operator): production's story is a
// 40GiB cap over days of traffic; this run proves the invariant shape
// on a host-sized slice — cap 512MiB (default 32 shards → 16MiB
// per-shard quotas), a 1.9GiB fixture cycling through it, 6MiB entries
// on the async-fill path filled one loader at a time, a 320MiB
// `cache: always` file the cap must refuse forever, and sweep cadences
// shortened from 1m/10m to 2s/5s so a 90s run crosses many of both.
//
// Usage: go run ./scripts/soak [-duration 90s] [-workers 12]
// [-cap-mib 512] [-keep]
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	mrand "math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// castagnoli is the CRC32C table — the same polynomial the integrity
// sweep uses (ADR-0002's checksum choice); verifying bodies with it
// doubles as an external cross-check of that machinery's arithmetic.
var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// sliceBytes is the ranged-request window the hammer uses against the
// big files: full-entry fills still happen in the background loaders,
// while the response bodies stay cheap to stream and verify.
const sliceBytes = 1 << 20

// fixture counts and sizes (total ≈ 1.9GiB against a 512MiB cap):
//
//	meta   160 × 64KiB   sync-fill hot metadata
//	bulk   240 × 6MiB    async-fill territory, admitted then evicted
//	pin      1 × 12MiB   cache: always, over the 8MiB cutoff, pinned
//	huge     1 × 320MiB  cache: always, over the cap — refused forever
//	stream   1 × 96MiB   cache: never — pure BYPASS
const (
	metaFiles  = 160
	metaSize   = 64 << 10
	bulkFiles  = 240
	bulkSize   = 6 << 20
	pinSize    = 12 << 20
	hugeSize   = 320 << 20
	streamSize = 96 << 20
)

// sweep cadences, shortened from the 1m/10m defaults so a 90s run
// crosses dozens of reconcile and several integrity sweeps.
const (
	reconcileInterval = 2 * time.Second
	integrityInterval = 5 * time.Second
	sampleInterval    = 2 * time.Second
)

// minRun is the shortest acceptable run: enough to cross ≥15
// reconcile cadences and ≥6 integrity cadences.
const minRun = 30 * time.Second

// fileTarget is one fixture file the hammer can request.
type fileTarget struct {
	url      string // request path, leading slash
	size     int64
	fullCRC  uint32 // CRC32C of the whole file
	sliceCRC uint32 // CRC32C of the first sliceBytes
	sliced   bool   // request Range slices (size ≥ sliceBytes)
}

// sample is one periodic observation of the running process.
type sample struct {
	at        time.Duration
	rssMiB    float64
	accounted int64
	reserved  int64
	entries   int64
	drift     int64
	integrity int64
}

// soak is one run's state.
type soak struct {
	work     string // scratch dir (removed unless -keep)
	root     string // fixture repo root
	bin      string
	mainAddr string
	adminURL string

	capMiB    int
	gomemMiB  int // the GOMEMLIMIT bound: cap + 2GiB
	duration  time.Duration
	workers   int
	keep      bool
	samples   []sample
	mu        sync.Mutex
	verifies  atomic.Int64 // responses byte-verified against the fixture CRCs
	mismatch  atomic.Int64 // verification failures
	httpErrs  atomic.Int64
	decisions map[string]int64 // header tally, report cross-check
}

func main() {
	s := &soak{decisions: map[string]int64{}}
	fail := []string{}
	defer func() {
		if len(fail) > 0 {
			fmt.Println("\nSOAK FAIL")
			for _, f := range fail {
				fmt.Println("  - " + f)
			}
			os.Exit(1)
		}
		fmt.Println("\nSOAK PASS")
	}()

	var err error
	if fail, err = s.run(); err != nil {
		fail = append(fail, err.Error())
	}
}

// run executes the whole soak and returns the gate failures plus any
// fatal error.
func (s *soak) run() ([]string, error) {
	flags, err := parseFlags(os.Args[1:])
	if err != nil {
		return nil, err
	}
	if err := s.applyFlags(flags); err != nil {
		return nil, err
	}
	fmt.Printf("cached memory soak: cap %dMiB, GOMEMLIMIT %dMiB, %d workers, %v\n",
		s.capMiB, s.gomemMiB, s.workers, s.duration)

	s.work, err = os.MkdirTemp("", "cached-soak-")
	if err != nil {
		return nil, fmt.Errorf("workdir: %w", err)
	}
	if !s.keep {
		defer os.RemoveAll(s.work)
	}
	s.root = filepath.Join(s.work, "repo")

	ports, err := freePorts(2)
	if err != nil {
		return nil, err
	}
	mainPort, adminPort := ports[0], ports[1]
	s.mainAddr = fmt.Sprintf("127.0.0.1:%d", mainPort)
	s.adminURL = fmt.Sprintf("http://127.0.0.1:%d", adminPort)

	if err := s.buildBinary(); err != nil {
		return nil, err
	}
	targets, err := s.generateFixture()
	if err != nil {
		return nil, err
	}
	if err := s.writeConfig(); err != nil {
		return nil, err
	}

	proc, err := s.startServer()
	if err != nil {
		return nil, err
	}
	defer func() {
		if proc != nil && proc.Process != nil {
			_ = proc.Process.Kill() // already reaped on the happy path
		}
	}()

	// Hammer + sample concurrently; the sampler is also the live gate
	// keeper (drift, integrity, accounting, RSS bound).
	gateFail := &gateKeeper{}
	hammerDone := make(chan struct{})
	go func() {
		defer close(hammerDone)
		s.hammer(targets)
	}()
	s.sampleLoop(proc, gateFail)
	<-hammerDone // let in-flight responses finish before shutdown

	final, err := scrape(s.adminURL)
	if err != nil {
		return nil, fmt.Errorf("final scrape: %w", err)
	}

	// Graceful shutdown: SIGTERM, bounded drain, exit 0 — the process
	// must still be a well-behaved citizen after 90s of pressure.
	exited := make(chan error, 1)
	go func() { exited <- proc.Wait() }()
	_ = proc.Process.Signal(syscall.SIGTERM)
	select {
	case werr := <-exited:
		if werr != nil {
			gateFail.add(fmt.Sprintf("process exit: %v (want clean exit 0 after SIGTERM — no OOM, no crash)", werr))
		}
	case <-time.After(45 * time.Second):
		gateFail.add("process did not exit within 45s of SIGTERM")
		_ = proc.Process.Kill()
	}
	proc = nil // reaped; the deferred kill is a no-op

	s.report(final)
	return s.gates(gateFail, final), nil
}

// --- setup ---

// parseFlags parses the soak's -name=value flags (stdlib-only).
func parseFlags(args []string) (map[string]string, error) {
	known := map[string]string{
		"duration": "90s",
		"workers":  "12",
		"cap-mib":  "512",
		"keep":     "false",
	}
	for _, a := range args {
		name, value, ok := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !ok {
			// A bare flag is a boolean: only -keep is one.
			if name != "keep" {
				return nil, fmt.Errorf("flag -%s wants a value (-%s=...)", name, name)
			}
			value = "true"
		}
		if _, isKnown := known[name]; !isKnown {
			return nil, fmt.Errorf("unknown flag -%s (known: duration, workers, cap-mib, keep)", name)
		}
		known[name] = value
	}
	return known, nil
}

// applyFlags validates the flag values onto the run.
func (s *soak) applyFlags(flags map[string]string) error {
	dur, err := time.ParseDuration(flags["duration"])
	if err != nil {
		return fmt.Errorf("-duration: %v", err)
	}
	s.duration = dur
	if s.duration < minRun {
		return fmt.Errorf("-duration must be ≥ %v so the shortened sweep cadences cross several times (got %v)", minRun, s.duration)
	}
	if s.workers, err = strconv.Atoi(flags["workers"]); err != nil || s.workers < 1 {
		return errors.New("-workers must be a positive integer")
	}
	if s.capMiB, err = strconv.Atoi(flags["cap-mib"]); err != nil || s.capMiB < 64 {
		return errors.New("-cap-mib must be an integer ≥ 64 so per-shard quotas can hold the async entries")
	}
	s.keep, _ = strconv.ParseBool(flags["keep"])
	s.gomemMiB = s.capMiB + 2048 // the three-layer scheme: cap < GOMEMLIMIT < host
	return nil
}

// freePorts reserves n ephemeral loopback ports (bind :0, note, close).
func freePorts(n int) ([]int, error) {
	ports := make([]int, 0, n)
	listeners := make([]net.Listener, 0, n)
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()
	for i := 0; i < n; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		listeners = append(listeners, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	return ports, nil
}

// buildBinary compiles the real server binary from the module root
// (the parent of scripts/soak).
func (s *soak) buildBinary() error {
	repo, err := repoRoot()
	if err != nil {
		return err
	}
	s.bin = filepath.Join(s.work, "cached")
	fmt.Printf("building cached (%s)\n", repo)
	cmd := exec.Command("go", "build", "-o", s.bin, "./cmd/cached")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build: %v\n%s", err, out)
	}
	return nil
}

// repoRoot locates the module root from this source file's path, so
// `go run ./scripts/soak` works from any directory.
func repoRoot() (string, error) {
	if env := os.Getenv("CACHED_SOAK_REPO"); env != "" {
		return env, nil
	}
	_, this, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("cannot locate the module root; set CACHED_SOAK_REPO")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(this), "..", "..")), nil
}

// generateFixture writes the repo tree and the per-file CRCs the
// hammer verifies against.
func (s *soak) generateFixture() ([]fileTarget, error) {
	fmt.Printf("generating fixture repo (%s, ~1.9GiB — larger than the cap)\n", s.root)
	targets := make([]fileTarget, 0, metaFiles+bulkFiles+3)
	gen := func(rel string, size int64, seed uint64, sliced bool) error {
		spec, err := genFile(filepath.Join(s.root, rel), size, seed)
		if err != nil {
			return err
		}
		spec.url = "/" + filepath.ToSlash(rel)
		spec.sliced = sliced
		targets = append(targets, spec)
		return nil
	}
	var seed uint64
	next := func() uint64 { seed++; return seed*0x9E3779B97F4A7C15 + 1 }

	for i := 0; i < metaFiles; i++ {
		if err := gen(fmt.Sprintf("meta/m%03d.txt", i), metaSize, next(), false); err != nil {
			return nil, err
		}
	}
	for i := 0; i < bulkFiles; i++ {
		if err := gen(fmt.Sprintf("bulk/b%03d.dat", i), bulkSize, next(), true); err != nil {
			return nil, err
		}
	}
	if err := gen("pinned/critical.iso", pinSize, next(), true); err != nil {
		return nil, err
	}
	if err := gen("huge/toobig.iso", hugeSize, next(), true); err != nil {
		return nil, err
	}
	if err := gen("stream/never.iso", streamSize, next(), true); err != nil {
		return nil, err
	}
	return targets, nil
}

// genFile writes one fixture file of patterned, per-seed-unique bytes
// and returns its request spec with the CRCs the hammer verifies
// against (full body, and the first sliceBytes for ranged requests).
func genFile(path string, size int64, seed uint64) (fileTarget, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fileTarget{}, err
	}
	pattern := make([]byte, 1<<20)
	fillPattern(pattern, seed)

	sliceCRC := crc32.Checksum(pattern[:min64(sliceBytes, size)], castagnoli)
	f, err := os.Create(path)
	if err != nil {
		return fileTarget{}, err
	}
	full := crc32.New(castagnoli)
	written := int64(0)
	for written < size {
		n := min64(int64(len(pattern)), size-written)
		if _, err := f.Write(pattern[:n]); err != nil {
			f.Close()
			return fileTarget{}, err
		}
		full.Write(pattern[:n])
		written += n
	}
	if err := f.Close(); err != nil {
		return fileTarget{}, err
	}
	return fileTarget{size: size, fullCRC: full.Sum32(), sliceCRC: sliceCRC}, nil
}

// fillPattern fills dst with the xorshift stream seeded by seed —
// every fixture file is content-unique, so a server that cross-wires
// two paths fails the hammer's CRC verification.
func fillPattern(dst []byte, seed uint64) {
	x := seed | 1
	for i := range dst {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		dst[i] = byte(x >> 56)
	}
}

// writeConfig renders the soak's YAML: the shortened sweep cadences,
// the integrity mode ON (so the zero-failure claim means something),
// and the rules that pin /pinned/, force-refuse /huge/, and stream
// /stream/.
func (s *soak) writeConfig() error {
	cfg := fmt.Sprintf(`server:
  listen: %q
  root: %q
admin:
  listen: %q
autoindex:
  mode: html
cache:
  max_size: %dMiB
  max_entry_size: 8MiB
  sync_fill_max: 4MiB
  revalidate_ttl: 0s
  reconcile_interval: %s
  integrity_check: true
  integrity_interval: %s
rules:
  - match:
      path_prefix: /pinned/
    cache: always
  - match:
      path_prefix: /huge/
    cache: always
  - match:
      path_prefix: /stream/
    cache: never
log:
  level: info
`, s.mainAddr, s.root, strings.TrimPrefix(s.adminURL, "http://"), s.capMiB,
		reconcileInterval, integrityInterval)
	return os.WriteFile(filepath.Join(s.work, "soak.yaml"), []byte(cfg), 0o644)
}

// startServer launches the binary under GOMEMLIMIT and waits for the
// admin health check.
func (s *soak) startServer() (*exec.Cmd, error) {
	logf, err := os.Create(filepath.Join(s.work, "server.log"))
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(s.bin, "-c", filepath.Join(s.work, "soak.yaml"))
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Env = append(os.Environ(), fmt.Sprintf("GOMEMLIMIT=%dMiB", s.gomemMiB))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	fmt.Printf("started cached (pid %d, GOMEMLIMIT=%dMiB) on %s, admin %s\n",
		cmd.Process.Pid, s.gomemMiB, s.mainAddr, s.adminURL)

	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get(s.adminURL + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return cmd, nil
			}
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			return nil, fmt.Errorf("server did not become healthy within 15s (see %s)", logf.Name())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// --- the hammer ---

// hammer runs the worker fleet until the run deadline. The mix is
// mirror-shaped: hot metadata (sync fills and hits), async-fill bulk
// (BYPASS into HIT with one background loader per key), the pinned
// `always` file, the over-cap `always` file the hard cap must refuse
// forever, the `never` stream, and the html root listing.
func (s *soak) hammer(targets []fileTarget) {
	deadline := time.Now().Add(s.duration)

	var meta, bulk, pinned, huge, stream []fileTarget
	for _, t := range targets {
		switch {
		case strings.HasPrefix(t.url, "/meta/"):
			meta = append(meta, t)
		case strings.HasPrefix(t.url, "/bulk/"):
			bulk = append(bulk, t)
		case strings.HasPrefix(t.url, "/pinned/"):
			pinned = append(pinned, t)
		case strings.HasPrefix(t.url, "/huge/"):
			huge = append(huge, t)
		case strings.HasPrefix(t.url, "/stream/"):
			stream = append(stream, t)
		}
	}

	client := &http.Client{Timeout: 30 * time.Second}
	var wg sync.WaitGroup
	for i := 0; i < s.workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rng := mrand.New(mrand.NewSource(int64(i) + 1))
			for time.Now().Before(deadline) {
				s.oneRequest(client, rng, meta, bulk, pinned, huge, stream)
			}
		}(i)
	}
	wg.Wait()
}

// oneRequest picks and executes a single weighted request, verifying
// the response body against the fixture CRCs.
func (s *soak) oneRequest(client *http.Client, rng *mrand.Rand, meta, bulk, pinned, huge, stream []fileTarget) {
	const (
		wMeta, wBulk, wPin, wHuge, wStream, wListing = 45, 40, 8, 4, 2, 1
	)
	var t fileTarget
	full := false
	switch roll := rng.Intn(wMeta + wBulk + wPin + wHuge + wStream + wListing); {
	case roll < wMeta:
		t = meta[rng.Intn(len(meta))]
		full = true
	case roll < wMeta+wBulk:
		t = bulk[rng.Intn(len(bulk))]
		full = rng.Intn(16) == 0 // usually a ranged slice; sometimes the whole file
	case roll < wMeta+wBulk+wPin:
		t = pinned[rng.Intn(len(pinned))]
		full = rng.Intn(16) == 0
	case roll < wMeta+wBulk+wPin+wHuge:
		t = huge[rng.Intn(len(huge))]
	case roll < wMeta+wBulk+wPin+wHuge+wStream:
		t = stream[rng.Intn(len(stream))]
	default:
		s.getListing(client)
		return
	}

	url := "http://" + s.mainAddr + t.url
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		s.httpErrs.Add(1)
		return
	}
	if t.sliced && !full {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", sliceBytes-1))
	}
	resp, err := client.Do(req)
	if err != nil {
		s.httpErrs.Add(1)
		return
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		s.httpErrs.Add(1)
		return
	}

	wantStatus := http.StatusOK
	if req.Header.Get("Range") != "" {
		wantStatus = http.StatusPartialContent
	}
	if resp.StatusCode != wantStatus {
		s.httpErrs.Add(1)
		return
	}
	want := t.fullCRC
	if len(body) < int(t.size) {
		want = t.sliceCRC
	}
	if crc32.Checksum(body, castagnoli) != want {
		s.mismatch.Add(1)
		fmt.Printf("  CORRUPTION: %s served bytes with CRC %08x, want %08x (decision %s)\n",
			t.url, crc32.Checksum(body, castagnoli), want, resp.Header.Get("Cached-Status"))
		return
	}
	s.verifies.Add(1)
	s.mu.Lock()
	s.decisions[resp.Header.Get("Cached-Status")]++
	s.mu.Unlock()
}

// getListing checks the html root listing: generated, served, and
// shaped like a listing.
func (s *soak) getListing(client *http.Client) {
	resp, err := client.Get("http://" + s.mainAddr + "/")
	if err != nil {
		s.httpErrs.Add(1)
		return
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("Index of /")) {
		s.httpErrs.Add(1)
		return
	}
	s.verifies.Add(1)
}

// --- the sampler and gates ---

// gateKeeper accumulates gate failures with their sample context.
type gateKeeper struct {
	mu   sync.Mutex
	fail []string
}

func (g *gateKeeper) add(msg string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fail = append(g.fail, msg)
}

func (g *gateKeeper) failures() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.fail...)
}

// sampleLoop scrapes /metrics and /proc RSS every sampleInterval until
// the run deadline, enforcing the per-sample gates live so a violation
// is reported with its timestamp, not just discovered at the end.
func (s *soak) sampleLoop(proc *exec.Cmd, gates *gateKeeper) {
	start := time.Now()
	deadline := start.Add(s.duration)
	tick := time.NewTicker(sampleInterval)
	defer tick.Stop()
	for now := range tick.C {
		if now.After(deadline) {
			return
		}
		at := now.Sub(start)
		m, err := scrape(s.adminURL)
		if err != nil {
			gates.add(fmt.Sprintf("t=%v: scrape failed: %v", at.Round(time.Millisecond), err))
			continue
		}
		rss, err := procRSSMiB(proc.Process.Pid)
		if err != nil {
			gates.add(fmt.Sprintf("t=%v: reading RSS failed: %v", at.Round(time.Millisecond), err))
		}

		if v := m["cached_reconcile_drift_total"]; v != 0 {
			gates.add(fmt.Sprintf("t=%v: cached_reconcile_drift_total=%d, want 0", at.Round(time.Millisecond), v))
		}
		if v := m["cached_integrity_failures_total"]; v != 0 {
			gates.add(fmt.Sprintf("t=%v: cached_integrity_failures_total=%d, want 0", at.Round(time.Millisecond), v))
		}
		if acc, res := m["cached_accounted_bytes"], m["cached_reserved_bytes"]; acc+res > int64(s.capMiB)<<20 {
			gates.add(fmt.Sprintf("t=%v: accounted+reserved=%dMiB exceeds the %dMiB cap", at.Round(time.Millisecond), (acc+res)>>20, s.capMiB))
		}
		if int(rss) > s.gomemMiB {
			gates.add(fmt.Sprintf("t=%v: RSS %dMiB over the GOMEMLIMIT bound %dMiB", at.Round(time.Millisecond), int(rss), s.gomemMiB))
		}

		s.mu.Lock()
		s.samples = append(s.samples, sample{
			at: at, rssMiB: rss,
			accounted: m["cached_accounted_bytes"], reserved: m["cached_reserved_bytes"],
			entries: m["cached_entries"],
			drift:   m["cached_reconcile_drift_total"], integrity: m["cached_integrity_failures_total"],
		})
		s.mu.Unlock()
	}
}

// gates evaluates everything that needs the whole run: the plateau
// shape, the coverage of the exercised paths, and the aggregate
// counters, alongside the live-sample failures already collected.
func (s *soak) gates(live *gateKeeper, final map[string]int64) []string {
	fail := live.failures()

	// Correctness: every verified response matched its origin bytes.
	if n := s.mismatch.Load(); n != 0 {
		fail = append(fail, fmt.Sprintf("%d responses served bytes that do not match the origin", n))
	}
	if n := s.httpErrs.Load(); n != 0 {
		fail = append(fail, fmt.Sprintf("%d requests failed (transport or unexpected status)", n))
	}

	// The sweeps really ran (their startup lines are in the log) and
	// the run crossed their cadences repeatedly.
	logBytes, err := os.ReadFile(filepath.Join(s.work, "server.log"))
	if err != nil {
		fail = append(fail, "reading server.log: "+err.Error())
	} else {
		if !bytes.Contains(logBytes, []byte("reconcile sweep started")) {
			fail = append(fail, "the reconcile sweep never started (log has no startup line)")
		}
		if !bytes.Contains(logBytes, []byte("integrity sweep started")) {
			fail = append(fail, "the integrity sweep never started (log has no startup line)")
		}
	}

	// Coverage: the soak must have exercised the paths it claims to
	// prove — a run that only hammered hits proves nothing about
	// fills, pins, or refusals.
	cover := map[string]string{
		`cached_rule_decisions_total{decision="forced_admission"}`:   "the pinned `cache: always` file was never admitted",
		`cached_rule_decisions_total{decision="always_cap_refusal"}`: "the over-cap `cache: always` file was never refused",
		`cached_rule_decisions_total{decision="never_bypass"}`:       "the `cache: never` file was never streamed",
		`cached_fills_total{mode="async"}`:                           "no async fill ever ran",
		`cached_fills_total{mode="sync"}`:                            "no sync fill ever ran",
		`cached_evictions_total`:                                     "no eviction ever happened (no churn — fixture fits the cap?)",
		`cached_responses_total{decision="hit"}`:                     "no HIT ever served",
		`cached_responses_total{decision="miss"}`:                    "no MISS ever served",
		`cached_responses_total{decision="bypass"}`:                  "no BYPASS ever served",
	}
	for key, msg := range cover {
		if final[key] == 0 {
			fail = append(fail, msg+" ("+key+" == 0)")
		}
	}

	// The plateau: RSS bounded everywhere (checked live) and stable
	// in the second half. The Go GC holds memory in a band, not a
	// point — a transient burst ratchets the heap a step and settles
	// (observed: 833MiB flat, one spike, 904MiB flat), so the gate
	// compares medians: settling stays inside the band, while a
	// leak's monotonic growth crosses it.
	if n := len(s.samples); n >= 12 {
		skip := n / 5 // warmup: the cache fills from zero legitimately
		medOf := func(from, to int) float64 {
			vals := make([]float64, 0, to-from)
			for _, smp := range s.samples[from:to] {
				vals = append(vals, smp.rssMiB)
			}
			sort.Float64s(vals)
			return vals[len(vals)/2]
		}
		mid := (skip + n) / 2
		medMid, medLast := medOf(skip, mid), medOf(mid, n)
		band := float64(s.capMiB) / 2
		if medLast > medMid+band {
			fail = append(fail, fmt.Sprintf("RSS did not plateau: mid-run median %.0fMiB, late median %.0fMiB (+%.0fMiB over the %.0fMiB band — leak shape)",
				medMid, medLast, medLast-medMid, band))
		}
		fmt.Printf("RSS plateau: mid-run median %.0fMiB, late median %.0fMiB (band +%.0fMiB)\n", medMid, medLast, band)
	} else {
		fail = append(fail, fmt.Sprintf("only %d samples recorded — run too short for the plateau gate", len(s.samples)))
	}
	return fail
}

// --- plumbing: scrapes, RSS, flags, report ---

// scrape reads and parses the admin /metrics exposition into a
// metric-key → integer map (keys carry their labels verbatim).
func scrape(adminURL string) (map[string]int64, error) {
	resp, err := http.Get(adminURL + "/metrics")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("/metrics status %d", resp.StatusCode)
	}
	m := make(map[string]int64)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		v, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			continue
		}
		m[name] = v
	}
	return m, sc.Err()
}

// procRSSMiB reads one process's resident set from /proc.
func procRSSMiB(pid int) (float64, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			break
		}
		kb, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			return 0, err
		}
		return kb / 1024, nil
	}
	return 0, fmt.Errorf("VmRSS not found in /proc/%d/status", pid)
}

// report prints the run's evidence: the RSS-over-time table (the
// operator-facing artifact recorded in docs/verification.md) and the
// final counters.
func (s *soak) report(final map[string]int64) {
	fmt.Println("\nRSS over time (MiB | accounted+reserved MiB | entries | drift | integrity failures):")
	for _, smp := range s.samples {
		fmt.Printf("  t=%-5v %6.0f  %6.0f  %5d  %d  %d\n",
			smp.at.Round(time.Millisecond), smp.rssMiB,
			float64(smp.accounted+smp.reserved)/(1<<20), smp.entries, smp.drift, smp.integrity)
	}
	fmt.Println("\nfinal counters:")
	for _, key := range []string{
		`cached_responses_total{decision="hit"}`,
		`cached_responses_total{decision="miss"}`,
		`cached_responses_total{decision="bypass"}`,
		`cached_responses_total{decision="stale"}`,
		`cached_fills_total{mode="sync"}`,
		`cached_fills_total{mode="async"}`,
		`cached_evictions_total`,
		`cached_rule_decisions_total{decision="forced_admission"}`,
		`cached_rule_decisions_total{decision="always_cap_refusal"}`,
		`cached_rule_decisions_total{decision="never_bypass"}`,
		`cached_reconcile_drift_total`,
		`cached_integrity_failures_total`,
	} {
		fmt.Printf("  %-58s %d\n", key, final[key])
	}
	fmt.Printf("verified responses: %d (mismatches %d, request failures %d)\n",
		s.verifies.Load(), s.mismatch.Load(), s.httpErrs.Load())
	s.mu.Lock()
	fmt.Printf("hammer decision tally (Cached-Status headers): %v\n", s.decisions)
	s.mu.Unlock()
}

// --- tiny runtime helpers ---

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
