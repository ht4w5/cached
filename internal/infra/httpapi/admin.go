// admin.go is the control plane (ticket 09): a second listener hosting
// /healthz, /metrics, and /api/* — force refresh, evict, flush, the
// retention dump, the stats snapshot, and the effective-config dump.
// JSON everywhere, a zerolog request log on the router. No
// authentication in v1: the private-mirror-VLAN stance — the deploy
// slice's README will warn to bind loopback or a Unix socket on
// shared hosts.

package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/identity"
	"github.com/ht4w5/cached/internal/infra/config"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/ratelimit"
)

// Admin is the admin API and metrics handler: an http.Handler for the
// admin listener (an httpapi.Server built with Options{ListenAddr:
// config.Admin.Listen}).
type Admin struct {
	files   *app.FileServer
	cache   *memorycache.Cache
	src     domain.FileSource
	cfg     *config.Config
	metrics *Metrics
	log     zerolog.Logger
	router  http.Handler
}

// NewAdmin wires the control plane. files executes the refresh action
// through the normal fill pipeline (GLOSSARY: Refresh); cache provides
// eviction, flush, the entries dump, the stats snapshot, and the
// per-shard gauges; src answers /healthz's root reachability; cfg is
// the effective runtime configuration /api/config dumps; metrics
// serves /metrics and the latency summary; log rides the admin router.
func NewAdmin(files *app.FileServer, cache *memorycache.Cache, src domain.FileSource, cfg *config.Config, m *Metrics, log zerolog.Logger) *Admin {
	a := &Admin{
		files:   files,
		cache:   cache,
		src:     src,
		cfg:     cfg,
		metrics: m,
		log:     log,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", a.requireGet(a.handleHealthz))
	mux.HandleFunc("/metrics", a.requireGet(a.handleMetrics))
	mux.HandleFunc("/api/config", a.requireGet(a.handleConfig))
	mux.HandleFunc("/api/stats", a.requireGet(a.handleStats))
	mux.HandleFunc("/api/entries", a.requireGet(a.handleEntries))
	mux.HandleFunc("/api/refresh", a.requirePost(a.handleRefresh))
	mux.HandleFunc("/api/evict", a.requirePost(a.handleEvict))
	mux.HandleFunc("/api/flush", a.requirePost(a.handleFlush))
	mux.HandleFunc("/", a.handleNotFound)
	a.router = a.logRequests(mux)
	return a
}

// ServeHTTP routes one admin request.
func (a *Admin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.router.ServeHTTP(w, r)
}

// --- plumbing: method enforcement, JSON rendering, request log ---

// requireGet and requirePost enforce an endpoint's method with a JSON
// 405 and an Allow header, so every admin response is JSON.
func (a *Admin) requireGet(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", http.MethodGet)
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h(w, r)
	}
}

func (a *Admin) requirePost(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		h(w, r)
	}
}

// writeJSON renders one admin response as indented JSON.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// writeJSONError renders one admin error response.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// logRequests is the admin router's request log (zerolog): one line
// per request with method, path, status, and duration — the control
// plane gets the same observability discipline as the serving plane.
func (a *Admin) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		a.log.Info().
			Str("method", r.Method).
			Str("path", r.URL.RequestURI()).
			Int("status", rec.status).
			Dur("duration", time.Since(start)).
			Msg("admin request")
	})
}

// statusRecorder captures the response status for the request log.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// --- endpoints ---

// handleHealthz answers readiness: the origin root is reachable
// through the open root handle — the mirror is mounted and the
// process can serve. Anything else is a 503 for the load balancer.
func (a *Admin) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if _, err := a.src.Stat(""); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleNotFound answers every unknown path with a JSON 404.
func (a *Admin) handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeJSONError(w, http.StatusNotFound, "not found")
}

// --- /api/entries ---

// entrySorts are the ranked orders /api/entries accepts, descending in
// the named quantity (GLOSSARY: the retention analyst's dump — what
// the policy keeps versus the request distribution).
const (
	sortBytes  = "bytes"  // body bytes served from the entry
	sortHits   = "hits"   // completed HIT responses
	sortSize   = "size"   // stored bytes
	sortRecent = "recent" // last access, newest first
)

// defaultEntriesLimit is the dump's default row count; the retention
// analyst raises it deliberately for full exports.
const defaultEntriesLimit = 100

// handleEntries dumps the stored entries: key, size, hits, bytes
// served, retention segment, times, and age in seconds since
// admission (age_seconds, spec story 30's "age"), ranked by ?sort=
// bytes|hits|size|recent (default bytes, descending) and truncated to
// ?limit=N (default 100). The dump is a snapshot for analysis, not a
// live view.
func (a *Admin) handleEntries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	sortKey := q.Get("sort")
	if sortKey == "" {
		sortKey = sortBytes
	}
	limit := defaultEntriesLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			writeJSONError(w, http.StatusBadRequest, "invalid limit: want a positive integer")
			return
		}
		limit = n
	}

	dumps := a.cache.Entries()
	// Key-ascending base order, so equal ranks resolve identically on
	// every dump.
	sort.Slice(dumps, func(i, j int) bool { return dumps[i].Key < dumps[j].Key })
	less := func(i, j int) bool { return false }
	switch sortKey {
	case sortBytes:
		less = func(i, j int) bool { return dumps[i].BytesServed > dumps[j].BytesServed }
	case sortHits:
		less = func(i, j int) bool { return dumps[i].Hits > dumps[j].Hits }
	case sortSize:
		less = func(i, j int) bool { return dumps[i].Size > dumps[j].Size }
	case sortRecent:
		less = func(i, j int) bool { return dumps[i].LastAccess.After(dumps[j].LastAccess) }
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid sort: want bytes, hits, size, or recent")
		return
	}
	sort.SliceStable(dumps, less)

	total := len(dumps)
	if len(dumps) > limit {
		dumps = dumps[:limit]
	}
	entries := make([]entryJSON, 0, len(dumps))
	for _, d := range dumps {
		// Integer seconds since admission (spec story 30's "age"),
		// floored at zero — the admission is always in the past, but a
		// wall-clock step back must never surface as a negative age.
		age := time.Since(d.Admitted)
		if age < 0 {
			age = 0
		}
		entries = append(entries, entryJSON{
			Key:         d.Key,
			Size:        d.Size,
			Hits:        d.Hits,
			BytesServed: d.BytesServed,
			Segment:     string(d.Segment),
			ModTime:     d.ModTime.UTC().Format(time.RFC3339),
			LastAccess:  d.LastAccess.UTC().Format(time.RFC3339),
			AgeSeconds:  int64(age / time.Second),
		})
	}
	writeJSON(w, http.StatusOK, entriesResponseJSON{
		Sort:     sortKey,
		Limit:    limit,
		Total:    total,
		Returned: len(entries),
		Entries:  entries,
	})
}

// entriesResponseJSON is the /api/entries envelope: what was ranked,
// how, and how much of it.
type entriesResponseJSON struct {
	Sort     string      `json:"sort"`
	Limit    int         `json:"limit"`
	Total    int         `json:"total"`
	Returned int         `json:"returned"`
	Entries  []entryJSON `json:"entries"`
}

// entryJSON is one stored entry in the dump: the identity, size, and
// hit-path stats of a cached file, the retention segment holding it,
// its times as RFC 3339, and its age as whole seconds since admission
// (age_seconds, spec story 30's "age" — additive to the original
// fields, so existing consumers keep decoding).
type entryJSON struct {
	Key         string `json:"key"`
	Size        int64  `json:"size"`
	Hits        int64  `json:"hits"`
	BytesServed int64  `json:"bytes_served"`
	Segment     string `json:"segment"`
	ModTime     string `json:"modtime"`
	LastAccess  string `json:"last_access"`
	AgeSeconds  int64  `json:"age_seconds"`
}

// --- /api/refresh, /api/evict, /api/flush ---

// handleRefresh force-revalidates one cached path (GLOSSARY: Refresh):
// changed -> evict + refill through the normal pipeline; unchanged ->
// the stored entry is confirmed; not cached -> no-op. ?path=<rel>,
// with or without the leading slash; a trailing slash addresses the
// directory's listing (spec story 29's "one path" covers listings —
// GLOSSARY: an Entry is a cached origin file or listing). Returns
// immediately either way.
func (a *Admin) handleRefresh(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeJSONError(w, http.StatusBadRequest, "missing path: /api/refresh?path=<rel>")
		return
	}
	status, err := a.files.Refresh(path)
	if err != nil {
		if errors.Is(err, app.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, refreshJSON{Path: path, Status: string(status)})
}

// refreshJSON is the /api/refresh response.
type refreshJSON struct {
	Path   string `json:"path"`
	Status string `json:"status"` // refreshed | refreshing | not_cached
}

// handleEvict drops the one entry stored under ?path=<rel>: a file
// path addresses the file's key, a path with a trailing slash the
// listing entry (GLOSSARY: an Entry is a cached origin file or
// listing — files never end in "/", and the 301 machinery guarantees
// the slash form for directories). A path that matches nothing
// simply reports evicted: false.
func (a *Admin) handleEvict(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeJSONError(w, http.StatusBadRequest, "missing path: /api/evict?path=<rel>")
		return
	}
	writeJSON(w, http.StatusOK, evictJSON{Path: path, Evicted: a.cache.Evict(cacheKey(path))})
}

// evictJSON is the /api/evict response.
type evictJSON struct {
	Path    string `json:"path"`
	Evicted bool   `json:"evicted"`
}

// handleFlush drops every stored entry: maintenance without a
// restart. In-flight fills complete on their own (a loader may
// re-add its entry right after); nothing counts as an eviction.
func (a *Admin) handleFlush(w http.ResponseWriter, r *http.Request) {
	a.cache.Flush()
	writeJSON(w, http.StatusOK, map[string]bool{"flushed": true})
}

// cacheKey maps a ?path= value to the cache's key form: the
// root-relative origin name for a file, tolerating the leading slash
// operators naturally paste from a URL path; the synthetic listing
// key (domain.ListingKey) for a path with a trailing slash — the
// form the 301 machinery guarantees for directories, so a listing is
// addressable without a second parameter.
func cacheKey(path string) string {
	if strings.HasSuffix(path, "/") {
		return domain.ListingKey(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/"))
	}
	return strings.TrimPrefix(path, "/")
}

// --- /metrics and /api/stats ---

// handleMetrics serves the Prometheus exposition: bounded aggregates
// refreshed from one cache snapshot per scrape, plus the per-request
// latency histogram the main handler's middleware records.
func (a *Admin) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	a.metrics.WriteExposition(w)
}

// handleStats snapshots the counters (/api/stats): serving decisions
// and hit ratio, bytes served from cache and disk, the memory
// accounting, fills by mode, the rule-decision counters, restart
// prefill observation, and the per-decision latency summary.
func (a *Admin) handleStats(w http.ResponseWriter, r *http.Request) {
	st := a.cache.Stats()

	total := st.Hits + st.Misses + st.Bypasses + st.Stales
	ratio := 0.0
	if total > 0 {
		ratio = float64(st.Hits) / float64(total)
	}

	writeJSON(w, http.StatusOK, statsJSON{
		Hits:     st.Hits,
		Misses:   st.Misses,
		Bypasses: st.Bypasses,
		Stales:   st.Stales,

		HitRatio: ratio,

		BytesServed: bytesServedJSON{
			Cache: st.BytesServedFromCache,
			Disk:  st.BytesServedFromDisk,
		},

		Entries:        st.Entries,
		AccountedBytes: st.AccountedBytes,
		ReservedBytes:  st.ReservedBytes,
		Evictions:      st.Evictions,

		Fills: fillsJSON{
			Sync:  st.SyncFills,
			Async: st.AsyncFills,
		},

		RuleDecisions: ruleDecisionsJSON{
			NeverBypass:      st.RuleNeverBypasses,
			ForcedAdmission:  st.RuleForcedAdmissions,
			ForcedFill:       st.RuleForcedFills,
			AlwaysCapRefusal: st.RuleAlwaysCapRefusals,
		},

		AdmissionGated:     st.AdmissionGated,
		ReservationRefused: st.ReservationRefusals,

		DiskRead: a.metrics.diskRead.Stats(),

		Prefill: prefillStatsJSON{
			Active:     st.PrefillActive,
			Total:      st.PrefillTotal,
			Remaining:  st.PrefillRemaining,
			Loaded:     st.PrefillLoaded,
			Bytes:      st.PrefillBytes,
			Skipped:    st.PrefillSkipped,
			Failed:     st.PrefillFailed,
			SaveErrors: st.EntryListSaveErrors,
		},

		Latency: a.metrics.LatencySummary(),
	})
}

// statsJSON is the /api/stats response.
type statsJSON struct {
	Hits     int64 `json:"hits"`
	Misses   int64 `json:"misses"`
	Bypasses int64 `json:"bypasses"`
	Stales   int64 `json:"stales"`

	// HitRatio is the share of all completed responses answered as
	// HIT: hits / (hits + misses + bypasses + stales).
	HitRatio float64 `json:"hit_ratio"`

	BytesServed bytesServedJSON `json:"bytes_served"`

	Entries        int64 `json:"entries"`
	AccountedBytes int64 `json:"accounted_bytes"`
	ReservedBytes  int64 `json:"reserved_bytes"`
	Evictions      int64 `json:"evictions"`

	Fills fillsJSON `json:"fills"`

	RuleDecisions ruleDecisionsJSON `json:"rule_decisions"`

	// AdmissionGated counts BYPASS responses withheld by the fixed-window
	// minimum-access gate (no fill, reservation, or loader ran).
	AdmissionGated int64 `json:"admission_gated"`

	// ReservationRefused counts fills refused by the optional per-shard
	// reservation-budget safety net before any committed entry was
	// evicted (the request streams BYPASS; the hard cap was not the
	// binding constraint).
	ReservationRefused int64 `json:"reservation_refused"`

	// DiskRead reports the process-wide origin disk read rate limit:
	// configured limit and limiter observation counters. All zero with
	// limit=0 when the limit is disabled.
	DiskRead ratelimit.Stats `json:"disk_read"`

	// Prefill reports restart prefill observation: whether the background
	// pass is active, its list size/remaining keys, and loaded/skipped/
	// failed/save-error counters. All zero with active=false when the
	// entry list is disabled.
	Prefill prefillStatsJSON `json:"prefill"`

	Latency map[string]LatencyStat `json:"latency"`
}

// prefillStatsJSON is the nested /api/stats prefill object.
type prefillStatsJSON struct {
	Active     bool  `json:"active"`
	Total      int64 `json:"total"`
	Remaining  int64 `json:"remaining"`
	Loaded     int64 `json:"loaded"`
	Bytes      int64 `json:"bytes"`
	Skipped    int64 `json:"skipped"`
	Failed     int64 `json:"failed"`
	SaveErrors int64 `json:"save_errors"`
}

type bytesServedJSON struct {
	Cache int64 `json:"cache"` // body bytes delivered from RAM (HIT/MISS/STALE)
	Disk  int64 `json:"disk"`  // body bytes streamed from the origin (BYPASS)
}

type fillsJSON struct {
	Sync  int64 `json:"sync"`
	Async int64 `json:"async"`
}

type ruleDecisionsJSON struct {
	NeverBypass      int64 `json:"never_bypass"`
	ForcedAdmission  int64 `json:"forced_admission"`
	ForcedFill       int64 `json:"forced_fill"`
	AlwaysCapRefusal int64 `json:"always_cap_refusal"`
}

// --- /api/config ---

// handleConfig dumps the effective runtime configuration: what this
// process actually serves under right now, including the compiled
// rules (config is restart-only in v1, so the dump is the running
// truth, and --check-config validates the same source).
func (a *Admin) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.configDump())
}

// configJSON is the /api/config response: every effective value,
// human-formatted — durations as Go duration text ("0s" means
// unlimited where that is the semantic), sizes in bytes, the socket
// mode in octal.
type configJSON struct {
	Server     serverJSON   `json:"server"`
	HTTP       httpJSON     `json:"http"`
	Admin      adminJSON    `json:"admin"`
	Cache      cacheJSON    `json:"cache"`
	Log        logJSON      `json:"log"`
	Identity   identityJSON `json:"identity"`
	Rules      []ruleJSON   `json:"rules"`
	ConfigFile string       `json:"config_file,omitempty"`
}

// identityJSON is the build/runtime identity of the running binary:
// linker-injected version, commit, build date, and dirty flag, plus
// the Go version and platform it was built for.
type identityJSON struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	Dirty     string `json:"dirty"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
}

type serverJSON struct {
	Listen          string   `json:"listen"`
	Root            string   `json:"root"`
	AllowedPrefixes []string `json:"allowed_prefixes"`
	UnixSocketMode  string   `json:"unix_socket_mode"`
}

type httpJSON struct {
	H2C             bool   `json:"h2c"`
	ReadTimeout     string `json:"read_timeout"`
	WriteTimeout    string `json:"write_timeout"`
	IdleTimeout     string `json:"idle_timeout"`
	MaxHeaderBytes  int64  `json:"max_header_bytes"`
	ShutdownTimeout string `json:"shutdown_timeout"`
}

type adminJSON struct {
	Listen string `json:"listen"` // empty: the admin listener is disabled
}

type cacheJSON struct {
	MaxSize          int64   `json:"max_size"`
	MaxEntrySize     int64   `json:"max_entry_size"`
	MaxReservedRatio float64 `json:"max_reserved_ratio"`
	SyncFillMax      int64   `json:"sync_fill_max"`
	MinAccesses      int     `json:"min_accesses"`
	AccessWindow     string  `json:"access_window"`
	Shards           int     `json:"shards"`
	WindowRatio      float64 `json:"window_ratio"`
	ProtectedRatio   float64 `json:"protected_ratio"`
	SketchWidthBits  int     `json:"sketch_width_bits"`
	SketchAgingAdds  uint64  `json:"sketch_aging_adds"`
	AdmissionWeight  string  `json:"admission_weight"`
	RevalidateTTL    string  `json:"revalidate_ttl"`

	// Self-audit sweeps (ticket 10): durations as Go duration text,
	// with the same zero semantics as the config keys (0s = the sweep
	// is disabled).
	ReconcileInterval string `json:"reconcile_interval"`
	IntegrityCheck    bool   `json:"integrity_check"`
	IntegrityInterval string `json:"integrity_interval"`

	// Restart prefill / entry-list persistence.
	EntryListPath          string `json:"entry_list_path"`
	EntryListInterval      string `json:"entry_list_interval"`
	MaxDiskReadBytesPerSec int64  `json:"max_disk_read_bytes_per_sec"`
}

type logJSON struct {
	Level  string `json:"level"`
	Format string `json:"format"`
}

// ruleJSON is one compiled rule as the dump reports it: the match
// conditions (exactly as compiled at startup — regexes shown as their
// patterns) and the aspect overrides, unset aspects omitted.
type ruleJSON struct {
	Match      ruleMatchJSON `json:"match"`
	Cache      string        `json:"cache,omitempty"`
	Revalidate *string       `json:"revalidate,omitempty"`
	Fill       string        `json:"fill,omitempty"`
}

type ruleMatchJSON struct {
	PathExact  string `json:"path_exact,omitempty"`
	PathPrefix string `json:"path_prefix,omitempty"`
	PathSuffix string `json:"path_suffix,omitempty"`
	PathRegex  string `json:"path_regex,omitempty"`
	PathGlob   string `json:"path_glob,omitempty"`
	SizeAbove  *int64 `json:"size_above,omitempty"`
	SizeBelow  *int64 `json:"size_below,omitempty"`
	PathType   string `json:"path_type,omitempty"`
}

// configDump renders the effective runtime configuration and its
// compiled rules.
func (a *Admin) configDump() configJSON {
	cfg := a.cfg
	dump := configJSON{
		Server: serverJSON{
			Listen:          cfg.Server.Listen,
			Root:            cfg.Server.Root,
			AllowedPrefixes: append([]string{}, cfg.Server.AllowedPrefixes...),
			UnixSocketMode:  fmt.Sprintf("%04o", cfg.Server.UnixSocketMode),
		},
		HTTP: httpJSON{
			H2C:             cfg.HTTP.H2C,
			ReadTimeout:     cfg.HTTP.ReadTimeout.String(),
			WriteTimeout:    cfg.HTTP.WriteTimeout.String(),
			IdleTimeout:     cfg.HTTP.IdleTimeout.String(),
			MaxHeaderBytes:  int64(cfg.HTTP.MaxHeaderBytes),
			ShutdownTimeout: cfg.HTTP.ShutdownTimeout.String(),
		},
		Admin: adminJSON{
			Listen: cfg.Admin.Listen,
		},
		Cache: cacheJSON{
			MaxSize:          cfg.Cache.MaxSize,
			MaxEntrySize:     cfg.Cache.MaxEntrySize,
			MaxReservedRatio: cfg.Cache.MaxReservedRatio,
			SyncFillMax:      cfg.Cache.SyncFillMax,
			MinAccesses:      cfg.Cache.MinAccesses,
			AccessWindow:     cfg.Cache.AccessWindow.String(),
			Shards:           cfg.Cache.Shards,
			WindowRatio:      cfg.Cache.WindowRatio,
			ProtectedRatio:   cfg.Cache.ProtectedRatio,
			SketchWidthBits:  cfg.Cache.SketchWidthBits,
			SketchAgingAdds:  cfg.Cache.SketchAgingAdds,
			AdmissionWeight:  string(cfg.Cache.AdmissionWeight),
			RevalidateTTL:    cfg.Cache.RevalidateTTL.String(),

			ReconcileInterval: cfg.Cache.ReconcileInterval.String(),
			IntegrityCheck:    cfg.Cache.IntegrityCheck,
			IntegrityInterval: cfg.Cache.IntegrityInterval.String(),

			EntryListPath:          cfg.Cache.EntryListPath,
			EntryListInterval:      cfg.Cache.EntryListInterval.String(),
			MaxDiskReadBytesPerSec: cfg.Cache.MaxDiskReadBytesPerSec,
		},
		Log: logJSON{
			Level:  cfg.Log.Level,
			Format: cfg.Log.Format,
		},
		Identity: identityJSON{
			Name:      identity.Name(),
			Version:   identity.Version(),
			Commit:    identity.Commit(),
			BuildDate: identity.BuildDate(),
			Dirty:     identity.Dirty(),
			GoVersion: identity.GoVersion(),
			Platform:  identity.Platform(),
		},
		Rules:      make([]ruleJSON, 0, len(cfg.Rules)),
		ConfigFile: cfg.SourcePath,
	}
	for _, spec := range cfg.Rules {
		dump.Rules = append(dump.Rules, ruleJSON{
			Match: ruleMatchJSON{
				PathExact:  spec.Match.PathExact,
				PathPrefix: spec.Match.PathPrefix,
				PathSuffix: spec.Match.PathSuffix,
				PathRegex:  spec.Match.PathRegex,
				PathGlob:   spec.Match.PathGlob,
				SizeAbove:  spec.Match.SizeAbove,
				SizeBelow:  spec.Match.SizeBelow,
				PathType:   string(spec.Match.PathType),
			},
			Cache: string(spec.Aspects.Cache),
			Fill:  string(spec.Aspects.Fill),
		})
		if rv := spec.Aspects.Revalidate; rv.Set {
			revalidate := ""
			switch {
			case rv.Never:
				revalidate = "never"
			default:
				revalidate = rv.Window.String()
			}
			dump.Rules[len(dump.Rules)-1].Revalidate = &revalidate
		}
	}
	return dump
}
