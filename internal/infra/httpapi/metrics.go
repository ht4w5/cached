// metrics.go is the process metric set (ticket 09): bounded-
// cardinality aggregates only — the labels are serving decisions,
// byte sources, fill modes, rule-decision kinds, and shard indexes;
// nothing is ever labeled per file (that analysis belongs to
// /api/entries). Two recording paths meet here:
//
//   - event-time: the main handler's middleware (Metrics.Middleware)
//     records each completed request's duration by decision — the
//     histogram, plus the fixed windows behind /api/stats' latency
//     summary;
//   - scrape-time: every other series refreshes from one cache
//     snapshot per scrape — the cache's own atomics are the single
//     source of truth for decisions, bytes, fills, evictions, rule
//     decisions, and accounting, so /metrics can never drift from
//     /api/stats.
//
// The registry is a private metrics.Set, not the process-global one:
// every process has exactly one Metrics, and tests build theirs
// without colliding.

package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictoriaMetrics/metrics"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/identity"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/ratelimit"
)

// latencyBuckets bounds the request-latency histogram: 0.25ms to ~8.2s
// in powers of two — RAM hits land in the first buckets, disk streams
// in the last, and the +Inf bucket (with _sum/_count) carries longer
// downloads.
var latencyBuckets = metrics.ExponentialBuckets(0.00025, 2, 16)

// latencyWindowSize is how many recent observations each decision's
// latency window keeps: enough to summarize a burst, small enough that
// one burst never owns the summary forever.
const latencyWindowSize = 1024

// servingDecisions is the decision set, in the fixed order /api/stats
// and the metrics labels use.
var servingDecisions = []domain.Decision{
	domain.DecisionHit, domain.DecisionMiss, domain.DecisionBypass, domain.DecisionStale,
}

// decisionLabel is a decision's metric-label form: the decision
// value lowercased, as the spec fixes the histogram labels (user
// story 24: "labeled by decision (hit|miss|bypass|stale)"). The
// Cached-Status header carries the GLOSSARY value verbatim; only the
// Prometheus labels use the lowercase form.
func decisionLabel(d domain.Decision) string {
	return strings.ToLower(string(d))
}

// LatencyStat is one decision's latency summary as /api/stats reports
// it: the observation count, plus mean and quantiles over the most
// recent latencyWindowSize observations.
type LatencyStat struct {
	Count      int64   `json:"count"`
	AvgSeconds float64 `json:"avg_seconds"`
	P50Seconds float64 `json:"p50_seconds"`
	P95Seconds float64 `json:"p95_seconds"`
	P99Seconds float64 `json:"p99_seconds"`
}

// metricSnapshot is the one cache snapshot a scrape refreshes every
// scrape-time series from.
type metricSnapshot struct {
	stats    domain.Stats
	usage    []domain.ShardUsage
	diskRead ratelimit.Stats
}

// Metrics is the process metric set. Construct exactly one per cache
// (cmd/cached does) and wrap the main handler with its Middleware.
type Metrics struct {
	cache    *memorycache.Cache
	diskRead *ratelimit.Limiter
	set      *metrics.Set

	// Event-time (Middleware): latency by decision, and the windows
	// behind /api/stats' latency summary.
	durations map[domain.Decision]*metrics.PrometheusHistogram
	windows   map[domain.Decision]*latencyWindow

	// Scrape-time (refresh): counters Set from the snapshot — the
	// exposition type stays counter while the values stay the cache's
	// own atomics.
	responses          map[domain.Decision]*metrics.Counter
	bytesCache         *metrics.Counter
	bytesDisk          *metrics.Counter
	evictions          *metrics.Counter
	fills              map[domain.FillMode]*metrics.Counter
	ruleDecision       map[domain.RuleDecisionKind]*metrics.Counter
	reconcileDrift     *metrics.Counter // ticket 10: shards found drifted
	integrityFailed    *metrics.Counter // ticket 10: corrupted entries evicted
	admissionGated     *metrics.Counter // fixed-window minimum-access gate bypasses
	reservationRefused *metrics.Counter // reservation-budget safety-net refusals

	// Restart prefill observation (entry list): counters refreshed from
	// the same Stats snapshot; the active/keys/remaining gauges read the
	// stashed snapshot via snapGauge.
	prefillLoaded       *metrics.Counter
	prefillBytes        *metrics.Counter
	prefillSkipped      *metrics.Counter
	prefillFailed       *metrics.Counter
	entryListSaveErrors *metrics.Counter

	// Disk read rate limit observation, refreshed from the limiter's own
	// atomics in the same snapshot as the cache stats.
	diskReadBytes     *metrics.Counter
	diskReadThrottled *metrics.Counter
	diskReadWaitSecs  *metrics.FloatCounter

	// snap is the snapshot the scrape-time gauges read.
	snap atomic.Pointer[metricSnapshot]
}

// NewMetrics registers every series cached exposes — the decision,
// byte, fill, rule-decision, and accounting aggregates refreshed from
// one snapshot per scrape, plus ticket 10's sweep counters (drift and
// opt-in integrity failures) refreshing the same way. Per-shard
// gauges are one pair per configured shard, bounded by cache.shards.
func NewMetrics(cache *memorycache.Cache, diskRead *ratelimit.Limiter) *Metrics {
	m := &Metrics{
		cache:        cache,
		diskRead:     diskRead,
		set:          metrics.NewSet(),
		durations:    make(map[domain.Decision]*metrics.PrometheusHistogram, len(servingDecisions)),
		windows:      make(map[domain.Decision]*latencyWindow, len(servingDecisions)),
		responses:    make(map[domain.Decision]*metrics.Counter, len(servingDecisions)),
		fills:        make(map[domain.FillMode]*metrics.Counter, 2),
		ruleDecision: make(map[domain.RuleDecisionKind]*metrics.Counter, 4),
	}

	for _, d := range servingDecisions {
		label := fmt.Sprintf("{decision=%q}", decisionLabel(d))
		m.durations[d] = m.set.NewPrometheusHistogramExt("cached_request_duration_seconds"+label, latencyBuckets)
		m.windows[d] = &latencyWindow{}
		m.responses[d] = m.set.NewCounter("cached_responses_total" + label)
	}

	m.bytesCache = m.set.NewCounter(`cached_bytes_served_total{source="cache"}`)
	m.bytesDisk = m.set.NewCounter(`cached_bytes_served_total{source="disk"}`)
	m.evictions = m.set.NewCounter("cached_evictions_total")
	m.fills[domain.FillSync] = m.set.NewCounter(`cached_fills_total{mode="sync"}`)
	m.fills[domain.FillAsync] = m.set.NewCounter(`cached_fills_total{mode="async"}`)

	for _, kind := range []domain.RuleDecisionKind{
		domain.RuleNeverBypass, domain.RuleForcedAdmission,
		domain.RuleForcedFill, domain.RuleAlwaysCapRefusal,
	} {
		// The label is `kind`, not `decision`: these counters label
		// GLOSSARY rule-decision kinds, leaving `decision` to the serving
		// decisions (hit|miss|bypass|stale) the responses and latency
		// series carry.
		m.ruleDecision[kind] = m.set.NewCounter(fmt.Sprintf("cached_rule_decisions_total{kind=%q}", kind))
	}

	// Accounting state: gauges read the stashed snapshot, refreshed
	// once per scrape by refresh().
	m.set.NewGauge("cached_entries", m.snapGauge(func(s *metricSnapshot) float64 { return float64(s.stats.Entries) }))
	m.set.NewGauge("cached_accounted_bytes", m.snapGauge(func(s *metricSnapshot) float64 { return float64(s.stats.AccountedBytes) }))
	m.set.NewGauge("cached_reserved_bytes", m.snapGauge(func(s *metricSnapshot) float64 { return float64(s.stats.ReservedBytes) }))

	// Restart prefill gauges: state, list size, and keys not yet
	// processed, from the same one-snapshot-per-scrape stash.
	m.set.NewGauge("cached_prefill_active", m.snapGauge(func(s *metricSnapshot) float64 {
		if s.stats.PrefillActive {
			return 1
		}
		return 0
	}))
	m.set.NewGauge("cached_prefill_keys", m.snapGauge(func(s *metricSnapshot) float64 { return float64(s.stats.PrefillTotal) }))
	m.set.NewGauge("cached_prefill_remaining", m.snapGauge(func(s *metricSnapshot) float64 { return float64(s.stats.PrefillRemaining) }))

	// Disk read rate limit gauges, from the same stashed snapshot.
	m.set.NewGauge("cached_disk_read_limit_bytes_per_sec", m.snapGauge(func(s *metricSnapshot) float64 {
		return float64(s.diskRead.LimitBytesPerSec)
	}))
	m.set.NewGauge("cached_disk_read_waiting", m.snapGauge(func(s *metricSnapshot) float64 {
		return float64(s.diskRead.Waiting)
	}))
	for i := range cache.Usage() { // the shard count is fixed at construction
		m.set.NewGauge(fmt.Sprintf("cached_shard_accounted_bytes{shard=\"%d\"}", i),
			m.snapGauge(func(s *metricSnapshot) float64 { return float64(s.usage[i].Accounted) }))
		m.set.NewGauge(fmt.Sprintf("cached_shard_reserved_bytes{shard=\"%d\"}", i),
			m.snapGauge(func(s *metricSnapshot) float64 { return float64(s.usage[i].Reserved) }))
	}

	// Build identity: one constant-cardinality series carrying the
	// linker-injected build facts and derived runtime facts.
	m.set.NewGauge(fmt.Sprintf("cached_build_info{version=%q,commit=%q,build_date=%q,dirty=%q,go_version=%q,platform=%q}",
		identity.Version(), identity.Commit(), identity.BuildDate(),
		identity.Dirty(), identity.GoVersion(), identity.Platform()),
		func() float64 { return 1 })

	// Fixed-window minimum-access gate: below-threshold BYPASS responses.
	m.admissionGated = m.set.NewCounter("cached_admission_gated_total")

	// Reservation-budget safety net: fills refused before evicting any
	// committed entry because a shard's in-flight budget was reached.
	m.reservationRefused = m.set.NewCounter("cached_reservation_refused_total")

	// Ticket 10's sweep metrics (accounting drift, opt-in integrity
	// failures), pre-registered at zero since ticket 09 so scrapes
	// stay stable; since ticket 10 they refresh from the same snapshot
	// as every other scrape-time series.
	m.reconcileDrift = m.set.NewCounter("cached_reconcile_drift_total")
	m.integrityFailed = m.set.NewCounter("cached_integrity_failures_total")

	// Restart prefill and entry-list save observation, pre-registered at
	// zero and refreshed from the same Stats snapshot.
	m.prefillLoaded = m.set.NewCounter("cached_prefill_loaded_total")
	m.prefillBytes = m.set.NewCounter("cached_prefill_bytes_total")
	m.prefillSkipped = m.set.NewCounter("cached_prefill_skipped_total")
	m.prefillFailed = m.set.NewCounter("cached_prefill_failed_total")
	m.entryListSaveErrors = m.set.NewCounter("cached_entry_list_save_errors_total")

	// Disk read rate limit counters, pre-registered at zero.
	m.diskReadBytes = m.set.NewCounter("cached_disk_read_bytes_total")
	m.diskReadThrottled = m.set.NewCounter("cached_disk_read_throttled_reads_total")
	m.diskReadWaitSecs = m.set.NewFloatCounter("cached_disk_read_wait_seconds_total")

	return m
}

// snapGauge adapts one snapshot field into a gauge callback that reads
// the stash (zero before the first scrape).
func (m *Metrics) snapGauge(f func(*metricSnapshot) float64) func() float64 {
	return func() float64 {
		if s := m.snap.Load(); s != nil {
			return f(s)
		}
		return 0
	}
}

// ObserveRequest records one completed main-handler request: its
// serving decision (GLOSSARY: HIT/MISS/BYPASS/STALE) and total
// duration. Decisions outside the set — errors, which carry no
// Cached-Status — are ignored.
func (m *Metrics) ObserveRequest(d domain.Decision, dur time.Duration) {
	h, ok := m.durations[d]
	if !ok {
		return
	}
	seconds := dur.Seconds()
	h.Update(seconds)
	m.windows[d].observe(seconds)
}

// Middleware wraps the main handler with the per-request observation:
// after the response completes, the decision the handler announced in
// its Cached-Status header and the request's total duration feed the
// latency histogram (and the /api/stats windows). The wrap sits
// outside the handler — one small seam, the serving path untouched.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if d := domain.Decision(w.Header().Get("Cached-Status")); d != "" {
			m.ObserveRequest(d, time.Since(start))
		}
	})
}

// refresh snapshots the cache once and brings every scrape-time series
// up to date: counters are Set to the snapshot's monotonic aggregates,
// and the snapshot is stashed for the gauges.
func (m *Metrics) refresh() {
	st := m.cache.Stats()
	usage := m.cache.Usage()
	diskRead := m.diskRead.Stats()
	m.snap.Store(&metricSnapshot{stats: st, usage: usage, diskRead: diskRead})

	m.responses[domain.DecisionHit].Set(uint64(st.Hits))
	m.responses[domain.DecisionMiss].Set(uint64(st.Misses))
	m.responses[domain.DecisionBypass].Set(uint64(st.Bypasses))
	m.responses[domain.DecisionStale].Set(uint64(st.Stales))

	m.bytesCache.Set(uint64(st.BytesServedFromCache))
	m.bytesDisk.Set(uint64(st.BytesServedFromDisk))
	m.evictions.Set(uint64(st.Evictions))
	m.fills[domain.FillSync].Set(uint64(st.SyncFills))
	m.fills[domain.FillAsync].Set(uint64(st.AsyncFills))

	m.ruleDecision[domain.RuleNeverBypass].Set(uint64(st.RuleNeverBypasses))
	m.ruleDecision[domain.RuleForcedAdmission].Set(uint64(st.RuleForcedAdmissions))
	m.ruleDecision[domain.RuleForcedFill].Set(uint64(st.RuleForcedFills))
	m.ruleDecision[domain.RuleAlwaysCapRefusal].Set(uint64(st.RuleAlwaysCapRefusals))

	// Fixed-window minimum-access gate bypasses, from the same snapshot.
	m.admissionGated.Set(uint64(st.AdmissionGated))

	// Reservation-budget refusals, from the same snapshot so /metrics
	// never drifts from /api/stats.
	m.reservationRefused.Set(uint64(st.ReservationRefusals))

	// The sweeps' findings, from the same snapshot as everything
	// else — the cache's atomics stay the single source of truth.
	m.reconcileDrift.Set(uint64(st.ReconcileDrifts))
	m.integrityFailed.Set(uint64(st.IntegrityFailures))

	// Restart prefill / entry-list save counters, same snapshot.
	m.prefillLoaded.Set(uint64(st.PrefillLoaded))
	m.prefillBytes.Set(uint64(st.PrefillBytes))
	m.prefillSkipped.Set(uint64(st.PrefillSkipped))
	m.prefillFailed.Set(uint64(st.PrefillFailed))
	m.entryListSaveErrors.Set(uint64(st.EntryListSaveErrors))

	// Disk read rate limit observation, from the limiter's snapshot.
	m.diskReadBytes.Set(uint64(diskRead.BytesTotal))
	m.diskReadThrottled.Set(uint64(diskRead.ThrottledReads))
	m.diskReadWaitSecs.Set(diskRead.WaitSecondsTotal)
}

// DiskReadStats returns the limiter's observation snapshot (nil-safe:
// disabled limits report zeros with LimitBytesPerSec 0).
func (m *Metrics) DiskReadStats() ratelimit.Stats {
	return m.diskRead.Stats()
}

// WriteExposition refreshes the scrape-time series from one snapshot
// and writes the whole set in Prometheus text format.
func (m *Metrics) WriteExposition(w io.Writer) {
	m.refresh()
	m.set.WritePrometheus(w)
}

// LatencySummary reports each decision's latency window for /api/stats.
// All four decisions are always present, zero-valued before traffic.
func (m *Metrics) LatencySummary() map[string]LatencyStat {
	out := make(map[string]LatencyStat, len(m.windows))
	for d, w := range m.windows {
		out[decisionLabel(d)] = w.summary()
	}
	return out
}

// latencyWindow keeps the most recent latencyWindowSize observations
// of one decision: a fixed-memory ring that /api/stats summarizes on
// demand.
type latencyWindow struct {
	mu   sync.Mutex
	vals [latencyWindowSize]float64
	next int
	n    int // observations held (<= latencyWindowSize)
}

func (lw *latencyWindow) observe(v float64) {
	lw.mu.Lock()
	lw.vals[lw.next] = v
	lw.next = (lw.next + 1) % latencyWindowSize
	if lw.n < latencyWindowSize {
		lw.n++
	}
	lw.mu.Unlock()
}

// summary computes count, mean, and quantiles over the window (order
// is irrelevant — the values are re-sorted). An empty window reports
// zeros.
func (lw *latencyWindow) summary() LatencyStat {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if lw.n == 0 {
		return LatencyStat{}
	}
	sorted := make([]float64, lw.n)
	copy(sorted, lw.vals[:lw.n])
	sort.Float64s(sorted)

	var sum float64
	for _, v := range sorted {
		sum += v
	}
	pick := func(q float64) float64 {
		return sorted[int(q*float64(len(sorted)-1))]
	}
	return LatencyStat{
		Count:      int64(lw.n),
		AvgSeconds: sum / float64(lw.n),
		P50Seconds: pick(0.50),
		P95Seconds: pick(0.95),
		P99Seconds: pick(0.99),
	}
}
