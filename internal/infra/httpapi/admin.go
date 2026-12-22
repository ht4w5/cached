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
	"fmt"
	"net/http"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/config"
	"github.com/ht4w5/cached/internal/infra/memorycache"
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
// accounting, fills by mode, the rule-decision counters, and the
// per-decision latency summary.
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

	Latency map[string]LatencyStat `json:"latency"`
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
	Server     serverJSON `json:"server"`
	HTTP       httpJSON   `json:"http"`
	Admin      adminJSON  `json:"admin"`
	Cache      cacheJSON  `json:"cache"`
	Log        logJSON    `json:"log"`
	Rules      []ruleJSON `json:"rules"`
	ConfigFile string     `json:"config_file,omitempty"`
}

type serverJSON struct {
	Listen         string `json:"listen"`
	Root           string `json:"root"`
	UnixSocketMode string `json:"unix_socket_mode"`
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
	MaxSize         int64   `json:"max_size"`
	MaxEntrySize    int64   `json:"max_entry_size"`
	SyncFillMax     int64   `json:"sync_fill_max"`
	Shards          int     `json:"shards"`
	WindowRatio     float64 `json:"window_ratio"`
	ProtectedRatio  float64 `json:"protected_ratio"`
	SketchWidthBits int     `json:"sketch_width_bits"`
	AdmissionWeight string  `json:"admission_weight"`
	RevalidateTTL   string  `json:"revalidate_ttl"`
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
			Listen:         cfg.Server.Listen,
			Root:           cfg.Server.Root,
			UnixSocketMode: fmt.Sprintf("%04o", cfg.Server.UnixSocketMode),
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
			MaxSize:         cfg.Cache.MaxSize,
			MaxEntrySize:    cfg.Cache.MaxEntrySize,
			SyncFillMax:     cfg.Cache.SyncFillMax,
			Shards:          cfg.Cache.Shards,
			WindowRatio:     cfg.Cache.WindowRatio,
			ProtectedRatio:  cfg.Cache.ProtectedRatio,
			SketchWidthBits: cfg.Cache.SketchWidthBits,
			AdmissionWeight: string(cfg.Cache.AdmissionWeight),
			RevalidateTTL:   cfg.Cache.RevalidateTTL.String(),
		},
		Log: logJSON{
			Level:  cfg.Log.Level,
			Format: cfg.Log.Format,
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
