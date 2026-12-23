// bench_test.go is the verification slice's performance evidence
// (ticket 11, PLAN "Verification"): benchmarks for the hit path, the
// miss path, and the rules scan, plus allocation-budget and
// magnitude-ratio assertions — a failing assertion beats a decorative
// report. The stack is composed directly (no httptest.Server) so the
// allocation measurements see no background goroutines; responses are
// served into a discard writer whose ReadFrom keeps the body copy
// allocation-free, isolating what the serving path itself allocates.
//
// The measured numbers (allocs/op, ns/op, B/op) are recorded in
// docs/verification.md and the ticket file; the bounds asserted here
// are those numbers plus a safety margin, so a regression that
// doubles the hit path's allocations or makes a miss cheaper than a
// hit fails the suite instead of sliding by.

package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/rules"
)

// benchStack is a directly composed serving stack over a generated
// fixture: hit.txt (small, sync territory) and miss.bin (4MiB, a sync
// fill whose cost is the origin read). The handler is exercised
// handler-to-handler — no listener, no background goroutines.
type benchStack struct {
	files   *app.FileServer
	handler http.Handler
	cache   *memorycache.Cache
	root    string
}

// benchOptions tunes the benchmark stack. Zero values keep the
// production defaults: every hit revalidates (revalidate_ttl 0), every
// miss fills synchronously.
type benchOptions struct {
	cap           int64
	maxEntrySize  int64
	syncFillMax   int64
	revalidateTTL time.Duration
	ruleSet       domain.RuleSet
}

// hitPath and missPath are the fixture paths the budgets measure.
const (
	benchHitPath  = "/hit.txt"
	benchMissPath = "/miss.bin"
)

// newBenchStack builds the stack over a fresh fixture. It takes
// testing.TB so the plain tests share it with the benchmarks.
func newBenchStack(tb testing.TB, o benchOptions) *benchStack {
	tb.Helper()
	if o.cap == 0 {
		// 256MiB over 32 shards leaves an 8MiB per-shard quota, so the
		// 4MiB miss fixture actually fills (a quota the fill cannot
		// reserve turns the miss into a silent BYPASS — exactly what the
		// miss assertions must not measure).
		o.cap = 256 << 20
	}
	if o.maxEntrySize == 0 {
		o.maxEntrySize = 1 << 30 // everything under the cutoff
	}
	if o.syncFillMax == 0 {
		o.syncFillMax = 1 << 30 // every miss fills synchronously
	}
	root := tb.TempDir()
	write := func(rel string, size int) {
		tb.Helper()
		buf := make([]byte, size)
		for i := range buf {
			buf[i] = byte(i) // deterministic, incompressible-enough content
		}
		if err := os.WriteFile(filepath.Join(root, rel), buf, 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	write("hit.txt", 1000)
	write("miss.bin", 4<<20)

	origin, err := fsorigin.New(root)
	if err != nil {
		tb.Fatalf("fsorigin.New: %v", err)
	}
	tb.Cleanup(func() { origin.Close() })
	cache, err := memorycache.New(memorycache.Options{Cap: o.cap, Shards: 32})
	if err != nil {
		tb.Fatalf("memorycache.New: %v", err)
	}
	files := app.NewFileServer(origin, cache, o.maxEntrySize, o.syncFillMax, o.revalidateTTL, o.ruleSet)
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = files.Shutdown(ctx)
	})
	return &benchStack{
		files:   files,
		handler: NewHandler(files),
		cache:   cache,
		root:    root,
	}
}

// warm fills the cache for one path with a single request.
func (s *benchStack) warm(tb testing.TB, urlPath string) {
	tb.Helper()
	f, err := s.files.ServePath(context.Background(), urlPath)
	if err != nil {
		tb.Fatalf("warm %s: %v", urlPath, err)
	}
	if f.Decision != domain.DecisionMiss {
		tb.Fatalf("warm %s: decision %s, want MISS", urlPath, f.Decision)
	}
	f.Close()
	s.files.Served(&f, f.Size)
}

// discardRW is a response writer that measures without allocating:
// the header map is built once and reused, Write counts, and ReadFrom
// drains the body through io.Discard's pooled buffer. What remains in
// the alloc counts is what the serving path itself does.
type discardRW struct {
	h      http.Header
	status int
	body   int64
}

func newDiscardRW() *discardRW {
	return &discardRW{h: make(http.Header, 16)}
}

func (w *discardRW) Header() http.Header { return w.h }

func (w *discardRW) Write(p []byte) (int, error) {
	w.body += int64(len(p))
	return len(p), nil
}

func (w *discardRW) WriteHeader(code int) { w.status = code }

func (w *discardRW) ReadFrom(r io.Reader) (int64, error) {
	n, err := io.Copy(io.Discard, r)
	w.body += n
	return n, err
}

// benchRequest builds the reusable GET for urlPath. The handler never
// mutates a request, so one request serves every iteration.
func benchRequest(urlPath string) *http.Request {
	return httptest.NewRequest(http.MethodGet, urlPath, nil)
}

// serve runs one request through the real handler into w, returning
// the response's decision.
func (s *benchStack) serve(w http.ResponseWriter, r *http.Request) domain.Decision {
	s.handler.ServeHTTP(w, r)
	return domain.Decision(w.Header().Get("Cached-Status"))
}

// --- benchmarks: the numbers the assertions below pin ---

// BenchmarkServeHit is the full serving hit at the HTTP seam: cache
// lookup, rule match, revalidation stat (the default window — every
// hit revalidates), response construction, and ServeContent into a
// discard writer.
func BenchmarkServeHit(b *testing.B) {
	st := newBenchStack(b, benchOptions{})
	st.warm(b, benchHitPath)
	w := newDiscardRW()
	r := benchRequest(benchHitPath)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if d := st.serve(w, r); d != domain.DecisionHit {
			b.Fatalf("decision %s, want HIT", d)
		}
	}
}

// BenchmarkServeHitWindowArmed is the hit with the revalidation window
// armed (cache.revalidate_ttl > 0): the pure RAM path — no origin
// stat, no disk work, the allocation-tight shape the PLAN targets.
func BenchmarkServeHitWindowArmed(b *testing.B) {
	st := newBenchStack(b, benchOptions{revalidateTTL: time.Hour})
	st.warm(b, benchHitPath)
	w := newDiscardRW()
	r := benchRequest(benchHitPath)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if d := st.serve(w, r); d != domain.DecisionHit {
			b.Fatalf("decision %s, want HIT", d)
		}
	}
}

// BenchmarkServeHitRules20 is BenchmarkServeHitWindowArmed with a
// realistic 20-rule list configured: every hit scans all twenty rules
// (no match), so the delta against BenchmarkServeHitWindowArmed is
// the matcher scan's cost on the serving path.
func BenchmarkServeHitRules20(b *testing.B) {
	st := newBenchStack(b, benchOptions{
		revalidateTTL: time.Hour,
		ruleSet:       mustRules(b, benchRealisticRules()),
	})
	st.warm(b, benchHitPath)
	w := newDiscardRW()
	r := benchRequest(benchHitPath)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if d := st.serve(w, r); d != domain.DecisionHit {
			b.Fatalf("decision %s, want HIT", d)
		}
	}
}

// BenchmarkServeMiss is the cold miss at the HTTP seam: lookup miss,
// origin stat, a full 4MiB origin read into the cache, and the
// response served from RAM. The origin read dominates — the benchmark
// the ratio assertions compare against the hit.
func BenchmarkServeMiss(b *testing.B) {
	st := newBenchStack(b, benchOptions{})
	w := newDiscardRW()
	r := benchRequest(benchMissPath)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		st.cache.Evict(benchMissPath[1:]) // every iteration a true miss
		b.StartTimer()
		if d := st.serve(w, r); d != domain.DecisionMiss {
			b.Fatalf("decision %s, want MISS", d)
		}
	}
}

// BenchmarkServeBypass is the streamed miss (BYPASS): a file over the
// admission cutoff, opened and streamed by ServeContent without
// touching the cache — the disk-serving latency the decision-labeled
// histogram separates from the hit path.
func BenchmarkServeBypass(b *testing.B) {
	st := newBenchStack(b, benchOptions{maxEntrySize: 1 << 10}) // everything over the cutoff
	w := newDiscardRW()
	r := benchRequest(benchMissPath)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if d := st.serve(w, r); d != domain.DecisionBypass {
			b.Fatalf("decision %s, want BYPASS", d)
		}
	}
}

// BenchmarkServeContentBaseline is net/http's own floor under the
// same writer and body size: one pre-opened bytes.Reader per op over
// the same 1000 bytes, served by http.ServeContent directly. The
// delta between this and BenchmarkServeHitWindowArmed is what
// cached adds on top of net/http — the number the docs record as the
// serving-path overhead.
func BenchmarkServeContentBaseline(b *testing.B) {
	buf := make([]byte, 1000)
	for i := range buf {
		buf[i] = byte(i)
	}
	mod := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	w := newDiscardRW()
	r := benchRequest(benchHitPath)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		http.ServeContent(w, r, "hit.txt", mod, bytes.NewReader(buf))
	}
}

// --- assertions: budgets that fail the suite when regressed ---

// TestHitPathAllocBudget pins the hit path's allocation tightness
// (PLAN: hit-path target ≤ 1 alloc/op, headers only). With the
// revalidation window armed the pure RAM hit allocates exactly the
// read-only body view (the bytes.Reader) — everything else on the
// lookup/match/respond path is allocation-free, which is what keeps a
// hot mirror's hit rate from feeding the garbage collector. The
// revalidating hit (the default window) additionally pays the origin
// stat's os.FileInfo; its budget covers that.
func TestHitPathAllocBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts are inflated under -race")
	}
	st := newBenchStack(t, benchOptions{revalidateTTL: time.Hour})
	st.warm(t, benchHitPath)
	ctx := context.Background()

	allocs := testing.AllocsPerRun(1000, func() {
		f, err := st.files.ServePath(ctx, benchHitPath)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		st.files.Served(&f, f.Size)
	})
	if allocs > 1 {
		t.Fatalf("hit path (window armed): %.0f allocs/op, want ≤ 1", allocs)
	}

	// The default window's hit revalidates with an origin stat; the
	// budget covers the stat's FileInfo plus the body view.
	st = newBenchStack(t, benchOptions{})
	st.warm(t, benchHitPath)
	allocs = testing.AllocsPerRun(1000, func() {
		f, err := st.files.ServePath(ctx, benchHitPath)
		if err != nil {
			t.Fatal(err)
		}
		if f.Decision != domain.DecisionHit {
			t.Fatalf("decision %s, want HIT", f.Decision)
		}
		f.Close()
		st.files.Served(&f, f.Size)
	})
	if allocs > 5 {
		t.Fatalf("hit path (revalidating): %.0f allocs/op, want ≤ 5 (1 body view + the origin stat's os.FileInfo internals)", allocs)
	}
}

// TestHitServingAllocBudget pins the full HTTP serving hit: the use
// case path plus ServeContent's headers (ETag, Last-Modified's time
// formatting, Content-Type) into a discard writer. The budget is the
// measured count plus margin; what it guards against is per-request
// growth — a header slice, a formatted string per request, a wrapper
// that escapes — doubling the serving path's allocations.
func TestHitServingAllocBudget(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts are inflated under -race")
	}
	st := newBenchStack(t, benchOptions{revalidateTTL: time.Hour})
	st.warm(t, benchHitPath)
	w := newDiscardRW()
	r := benchRequest(benchHitPath)

	allocs := testing.AllocsPerRun(1000, func() {
		if d := st.serve(w, r); d != domain.DecisionHit {
			t.Fatalf("decision %s, want HIT", d)
		}
	})
	if allocs > 10 {
		t.Fatalf("HTTP serving hit: %.0f allocs/op, want ≤ 10", allocs)
	}
}

// TestMissDominatedByOriginRead proves the miss path's cost is the
// origin read, not cache bookkeeping: a 4MiB sync-fill miss must
// allocate orders of magnitude more bytes (the entry value) and spend
// orders of magnitude more time (the read + copy) than a hit on the
// same stack. A miss that approaches a hit's cost would mean the fill
// stopped reading (a correctness bug) or started serving stale
// bookkeeping (a policy bug).
func TestMissDominatedByOriginRead(t *testing.T) {
	st := newBenchStack(t, benchOptions{})
	st.warm(t, benchHitPath)
	ctx := context.Background()
	name := benchMissPath[1:]

	// Bytes: the miss's allocations are dominated by the 4MiB entry
	// value; the hit's are the read-only view and response metadata.
	// The decision check keeps the measurement honest: a reservation
	// refusal would turn the miss into a BYPASS and quietly void the
	// comparison.
	missBytes := perOpAllocatedBytes(func() {
		f, err := st.files.ServePath(ctx, benchMissPath)
		if err != nil {
			t.Fatal(err)
		}
		if f.Decision != domain.DecisionMiss {
			t.Fatalf("decision %s, want MISS", f.Decision)
		}
		f.Close()
		st.files.Served(&f, f.Size)
		st.cache.Evict(name)
	})
	hitBytes := perOpAllocatedBytes(func() {
		f, err := st.files.ServePath(ctx, benchHitPath)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		st.files.Served(&f, f.Size)
	})
	if missBytes < 100*hitBytes {
		t.Fatalf("miss allocates %d B/op vs hit %d B/op — miss is not dominated by the origin read (want ≥ 100×)",
			missBytes, hitBytes)
	}

	// Time: the miss reads and stores the whole file; the hit is a
	// lookup plus (window armed would be tighter, but the default's
	// stat is also cheap) a stat. A ratio under 5× means the hit path
	// regressed into origin-read territory.
	missOps := perOpDuration(func() {
		f, err := st.files.ServePath(ctx, benchMissPath)
		if err != nil {
			t.Fatal(err)
		}
		if f.Decision != domain.DecisionMiss {
			t.Fatalf("decision %s, want MISS", f.Decision)
		}
		f.Close()
		st.files.Served(&f, f.Size)
		st.cache.Evict(name)
	})
	hitOps := perOpDuration(func() {
		f, err := st.files.ServePath(ctx, benchHitPath)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		st.files.Served(&f, f.Size)
	})
	if missOps < 5*hitOps {
		t.Fatalf("miss takes %v/op vs hit %v/op — miss is not dominated by the origin read (want ≥ 5×)",
			missOps, hitOps)
	}
	t.Logf("miss %d B/op, %v/op; hit %d B/op, %v/op — ratio %d× bytes, %.0f× time",
		missBytes, missOps, hitBytes, hitOps, missBytes/hitBytes, float64(missOps)/float64(hitOps))
}

// TestRulesScanNegligible proves a realistic 20-rule list's scan cost
// is noise next to the serving hit: every request pays the scan, so
// the matcher must stay a linear, allocation-free check. The
// comparison runs against the default-window serving hit — the hit
// path as production configures it (every hit revalidates with an
// origin stat) — and the measured ratio is recorded in
// docs/verification.md together with the armed-window worst case.
func TestRulesScanNegligible(t *testing.T) {
	if raceEnabled {
		t.Skip("timing ratios are too distorted under -race to be meaningful")
	}
	set := mustRules(t, benchRealisticRules())
	noMatch := "/definitely/not/covered/by/any/rule/file.bin"

	// The scan itself must not allocate: a matcher that allocates
	// would tax every request twice.
	if allocs := testing.AllocsPerRun(1000, func() {
		set.Match(noMatch, 12345, domain.PathTypeFile)
	}); allocs > 0 {
		t.Fatalf("rules scan allocates %.0f/op, want 0", allocs)
	}

	// And it must be negligible next to the serving hit: the default
	// window's hit (lookup, scan, stat, serve) is the production hit
	// path; the scan is a small fraction of it.
	st := newBenchStack(t, benchOptions{ruleSet: set})
	st.warm(t, benchHitPath)
	w := newDiscardRW()
	r := benchRequest(benchHitPath)
	scan := perOpDuration(func() { set.Match(noMatch, 12345, domain.PathTypeFile) })
	hit := perOpDuration(func() {
		if d := st.serve(w, r); d != domain.DecisionHit {
			t.Fatalf("decision %s, want HIT", d)
		}
	})
	if scan*4 > hit {
		t.Fatalf("20-rule scan %v/op vs serving hit %v/op — not negligible (want scan ≤ hit/4)", scan, hit)
	}
	t.Logf("20-rule scan %v/op vs serving hit %v/op", scan, hit)
}

// --- helpers ---

// perOpAllocatedBytes reports the bytes one op allocates, from the
// total-allocations delta around n runs (n amortizes one-off events
// like a sketch halving).
func perOpAllocatedBytes(op func()) int64 {
	const n = 32
	op() // warm-up outside the window
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < n; i++ {
		op()
	}
	runtime.ReadMemStats(&after)
	return int64(after.TotalAlloc-before.TotalAlloc) / n
}

// perOpDuration reports the median duration of one op over n runs
// (the median shrugs off the scheduler's occasional outlier).
func perOpDuration(op func()) time.Duration {
	const n = 65 // odd: a true median
	runs := make([]time.Duration, n)
	for i := range runs {
		start := time.Now()
		op()
		runs[i] = time.Since(start)
	}
	for i := 1; i < len(runs); i++ { // insertion sort, n is small
		for j := i; j > 0 && runs[j] < runs[j-1]; j-- {
			runs[j], runs[j-1] = runs[j-1], runs[j]
		}
	}
	return runs[n/2]
}

// benchRealisticRules builds a 20-rule list shaped like a production
// mirror's: metadata prefixes pinned or frozen, archive suffixes
// classified, a couple of regexes and globs for the odd layouts, size
// bounds for the admission cutoffs. Order matters (first match wins),
// so the specific exception precedes the broad prefix. No rule matches
// the bench paths — every request pays the full 20-rule scan, the
// worst case.
func benchRealisticRules() []domain.Rule {
	above := func(n int64) *int64 { return &n }
	below := func(n int64) *int64 { return &n }
	return []domain.Rule{
		{Match: domain.MatchSpec{PathExact: "/dists/stable/Release"}, Aspects: domain.Aspects{Cache: domain.CacheAlways}},
		{Match: domain.MatchSpec{PathPrefix: "/dists/"}}, // no aspects: size bounds below still decide
		{Match: domain.MatchSpec{PathPrefix: "/pool/", PathType: domain.PathTypeDir}, Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Window: time.Minute}}},
		{Match: domain.MatchSpec{PathSuffix: ".iso", SizeAbove: above(2 << 30)}, Aspects: domain.Aspects{Cache: domain.CacheNever}},
		{Match: domain.MatchSpec{PathSuffix: ".iso", SizeBelow: below(2 << 30)}},
		{Match: domain.MatchSpec{PathSuffix: ".deb"}},
		{Match: domain.MatchSpec{PathSuffix: ".rpm"}},
		{Match: domain.MatchSpec{PathSuffix: ".tmp"}, Aspects: domain.Aspects{Cache: domain.CacheNever}},
		{Match: domain.MatchSpec{PathGlob: "/pool/*/*.deb"}},
		{Match: domain.MatchSpec{PathGlob: "/dists/*/Release"}},
		{Match: domain.MatchSpec{PathGlob: "/iso/*.iso"}, Aspects: domain.Aspects{Fill: domain.FillSync}},
		{Match: domain.MatchSpec{PathRegex: `^/mirror-(eu|us)/`}},
		{Match: domain.MatchSpec{PathRegex: `^/snapshot-[0-9]{4}/`}, Aspects: domain.Aspects{Revalidate: domain.RevalidateOverride{Set: true, Never: true}}},
		{Match: domain.MatchSpec{PathPrefix: "/iso/"}},
		{Match: domain.MatchSpec{PathExact: "/favicon.ico"}, Aspects: domain.Aspects{Cache: domain.CacheNever}},
		{Match: domain.MatchSpec{PathExact: "/robots.txt"}},
		{Match: domain.MatchSpec{PathSuffix: ".sha256"}},
		{Match: domain.MatchSpec{SizeAbove: above(1 << 30)}, Aspects: domain.Aspects{Fill: domain.FillAsync}},
		{Match: domain.MatchSpec{SizeBelow: below(4096), PathSuffix: ".json"}},
		{Match: domain.MatchSpec{PathPrefix: "/logs/"}},
	}
}

// mustRules compiles specs, failing the test on an invalid pattern
// (the same fail-fast the composition root applies at startup).
func mustRules(tb testing.TB, specs []domain.Rule) domain.RuleSet {
	tb.Helper()
	set, err := rules.Compile(specs)
	if err != nil {
		tb.Fatalf("rules.Compile: %v", err)
	}
	return set
}
