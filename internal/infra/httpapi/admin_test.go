package httpapi

// Admin boundary tests (ticket 09): every endpoint's observable
// behavior through the pre-agreed HTTP seam — the real main handler
// (behind the metrics middleware) and the real admin router, both over
// a fixture repository, composed exactly like cmd/cached composes them.
// No private internals: counters are read through /api/stats and
// /metrics, cache state through /api/entries and subsequent main-
// handler GETs.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/identity"
	"github.com/ht4w5/cached/internal/infra/config"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/ratelimit"
	"github.com/ht4w5/cached/internal/infra/rules"
)

// adminFixture is the full two-router stack: the main serving handler
// (wrapped by the metrics middleware) and the admin router, sharing one
// origin, cache, rule set, and metrics registry.
type adminFixture struct {
	main  *httptest.Server
	admin *httptest.Server

	src     *countingSource
	cache   *memorycache.Cache
	files   *app.FileServer
	cfg     *config.Config
	limiter *ratelimit.Limiter
	log     *bytes.Buffer
}

// newAdminFixture composes the stack the way cmd/cached does: the
// configuration (YAML body, or flags and defaults when empty) drives
// the cache, the compiled rules, the autoindex mode, and both routers.
// The fixture repository is the one from handler_test.go.
func newAdminFixture(t *testing.T, cfgYAML string) *adminFixture {
	t.Helper()
	return newAdminFixtureWithClock(t, cfgYAML, nil)
}

// newAdminFixtureWithClock is newAdminFixture with an injectable gate
// clock (nil uses the real time), so window rotations are deterministic.
func newAdminFixtureWithClock(t *testing.T, cfgYAML string, now func() time.Time) *adminFixture {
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
		MinAccesses:      cfg.Cache.MinAccesses,
		AccessWindow:     cfg.Cache.AccessWindow,
		WindowRatio:      cfg.Cache.WindowRatio,
		ProtectedRatio:   cfg.Cache.ProtectedRatio,
		SketchWidthBits:  cfg.Cache.SketchWidthBits,
		AdmissionWeight:  cfg.Cache.AdmissionWeight,
		Now:              now,
	})
	if err != nil {
		t.Fatalf("memorycache.New: %v", err)
	}

	ruleSet, err := rules.Compile(cfg.Rules)
	if err != nil {
		t.Fatalf("rules.Compile: %v", err)
	}
	limiter := ratelimit.New(cfg.Cache.MaxDiskReadBytesPerSec)
	files := app.NewFileServerWithAutoIndex(src, cache, cfg.Cache.MaxEntrySize,
		cfg.Cache.SyncFillMax, cfg.Cache.RevalidateTTL, ruleSet, cfg.Autoindex.Mode,
		app.WithDiskReadLimiter(limiter))
	t.Cleanup(func() { stopLoaders(files) })

	m := NewMetrics(cache, limiter)
	var logbuf bytes.Buffer
	log := zerolog.New(&logbuf)

	main := httptest.NewServer(m.Middleware(NewHandler(files)))
	t.Cleanup(main.Close)
	admin := httptest.NewServer(NewAdmin(files, cache, src, cfg, m, log))
	t.Cleanup(admin.Close)

	return &adminFixture{
		main:    main,
		admin:   admin,
		src:     src,
		cache:   cache,
		files:   files,
		cfg:     cfg,
		limiter: limiter,
		log:     &logbuf,
	}
}

// get performs one GET against the admin router and returns the
// response and body.
func adminGet(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read GET %s body: %v", url, err)
	}
	return resp, buf.String()
}

// post performs one empty-body POST against the admin router.
func adminPost(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Post(url, "", nil)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read POST %s body: %v", url, err)
	}
	return resp, buf.String()
}

// mainGet drives one request through the main serving handler and
// returns the response and body.
func mainGet(t *testing.T, f *adminFixture, path string) (*http.Response, string) {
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

// decodeJSON unmarshals a JSON body into v.
func decodeJSON(t *testing.T, what, body string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("decode %s JSON: %v\nbody: %s", what, err, body)
	}
}

// rewriteFixtureFile changes one origin file's content and mtime, the
// observable stand-in for a repo sync mutating a file in place.
func rewriteFixtureFile(t *testing.T, f *adminFixture, rel, content string) {
	t.Helper()
	root := f.cfg.Server.Root
	if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour).UTC()
	if err := os.Chtimes(filepath.Join(root, rel), future, future); err != nil {
		t.Fatal(err)
	}
}

func TestHealthzReportsReady(t *testing.T) {
	f := newAdminFixture(t, "")

	resp, body := adminGet(t, f.admin.URL+"/healthz")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var got map[string]string
	decodeJSON(t, "/healthz", body, &got)
	if got["status"] != "ok" {
		t.Errorf("/healthz status = %q, want ok", got["status"])
	}
}

func TestAdminUnknownPathIsJSON404(t *testing.T) {
	f := newAdminFixture(t, "")

	resp, body := adminGet(t, f.admin.URL+"/api/nope")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("content type = %q, want JSON", ct)
	}
	var got map[string]string
	decodeJSON(t, "404", body, &got)
	if !strings.Contains(got["error"], "not found") {
		t.Errorf("404 body = %q, want a JSON error", body)
	}
}

func TestAdminWrongMethodIsJSON405(t *testing.T) {
	f := newAdminFixture(t, "")

	// A POST against a GET endpoint: JSON 405 with the Allow header.
	// (The POST endpoints get their own 405 coverage when they land.)
	resp, body := adminPost(t, f.admin.URL+"/api/config")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/config status = %d, want 405", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); allow != http.MethodGet {
		t.Errorf("Allow = %q, want GET", allow)
	}
	var got map[string]string
	decodeJSON(t, "405", body, &got)
	if got["error"] == "" {
		t.Errorf("405 body = %q, want a JSON error", body)
	}
}

func TestAdminRouterLogsRequests(t *testing.T) {
	f := newAdminFixture(t, "")

	adminGet(t, f.admin.URL+"/healthz")

	logged := f.log.String()
	for _, want := range []string{`"method":"GET"`, `"path":"/healthz"`, `"status":200`, "admin request"} {
		if !strings.Contains(logged, want) {
			t.Errorf("admin request log missing %s\nlog: %s", want, logged)
		}
	}
}

func TestAdminConfigDumpIncludesCompiledRules(t *testing.T) {
	f := newAdminFixture(t, `
cache:
  max_size: 4MiB
  entry_list_path: /var/lib/cached/entries.jsonl
  entry_list_interval: 15s
  max_disk_read_bytes_per_sec: 8MiB
admin:
  listen: 127.0.0.1:9090
rules:
  - match: { path_suffix: .iso }
    cache: never
  - match: { path_exact: /repo/neverchanges.tar.gz }
    cache: always
    revalidate: never
  - match: { path_glob: '/debian/pool/main/*' }
    fill: sync
  - match: { path_prefix: /debian/pool/, size_above: 2GiB }
    cache: never
`)

	resp, body := adminGet(t, f.admin.URL+"/api/config")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var dump struct {
		Server struct {
			Listen string `json:"listen"`
			Root   string `json:"root"`
		} `json:"server"`
		HTTP struct {
			H2C             bool   `json:"h2c"`
			ReadTimeout     string `json:"read_timeout"`
			WriteTimeout    string `json:"write_timeout"`
			ShutdownTimeout string `json:"shutdown_timeout"`
		} `json:"http"`
		Admin struct {
			Listen string `json:"listen"`
		} `json:"admin"`
		Cache struct {
			MaxSize                int64  `json:"max_size"`
			SyncFillMax            int64  `json:"sync_fill_max"`
			Shards                 int    `json:"shards"`
			EntryListPath          string `json:"entry_list_path"`
			EntryListInterval      string `json:"entry_list_interval"`
			MaxDiskReadBytesPerSec int64  `json:"max_disk_read_bytes_per_sec"`
		} `json:"cache"`
		Log struct {
			Level string `json:"level"`
		} `json:"log"`
		Identity struct {
			Name      string `json:"name"`
			Version   string `json:"version"`
			Commit    string `json:"commit"`
			BuildDate string `json:"build_date"`
			Dirty     string `json:"dirty"`
			GoVersion string `json:"go_version"`
			Platform  string `json:"platform"`
		} `json:"identity"`
		Rules []struct {
			Match struct {
				PathExact  string `json:"path_exact"`
				PathSuffix string `json:"path_suffix"`
				PathPrefix string `json:"path_prefix"`
				PathGlob   string `json:"path_glob"`
				SizeAbove  *int64 `json:"size_above"`
			} `json:"match"`
			Cache      string  `json:"cache"`
			Revalidate *string `json:"revalidate"`
			Fill       string  `json:"fill"`
		} `json:"rules"`
		ConfigFile string `json:"config_file"`
	}
	decodeJSON(t, "/api/config", body, &dump)

	if dump.Server.Listen != "127.0.0.1:8080" {
		t.Errorf("server.listen = %q, want the default", dump.Server.Listen)
	}
	if dump.Server.Root != f.cfg.Server.Root {
		t.Errorf("server.root = %q, want the fixture root", dump.Server.Root)
	}
	if !dump.HTTP.H2C {
		t.Error("http.h2c = false, want the default true")
	}
	if dump.HTTP.WriteTimeout != "0s" {
		t.Errorf("http.write_timeout = %q, want 0s (unlimited)", dump.HTTP.WriteTimeout)
	}
	if dump.Admin.Listen != "127.0.0.1:9090" {
		t.Errorf("admin.listen = %q, want the configured address", dump.Admin.Listen)
	}
	if dump.Cache.MaxSize != 4<<20 {
		t.Errorf("cache.max_size = %d, want 4MiB", dump.Cache.MaxSize)
	}
	if dump.Cache.Shards != 32 {
		t.Errorf("cache.shards = %d, want the default 32", dump.Cache.Shards)
	}
	if dump.Cache.EntryListPath != "/var/lib/cached/entries.jsonl" {
		t.Errorf("cache.entry_list_path = %q, want configured path", dump.Cache.EntryListPath)
	}
	if dump.Cache.EntryListInterval != "15s" {
		t.Errorf("cache.entry_list_interval = %q, want 15s", dump.Cache.EntryListInterval)
	}
	if dump.Cache.MaxDiskReadBytesPerSec != 8<<20 {
		t.Errorf("cache.max_disk_read_bytes_per_sec = %d, want 8MiB", dump.Cache.MaxDiskReadBytesPerSec)
	}
	if dump.Log.Level != "info" {
		t.Errorf("log.level = %q, want info", dump.Log.Level)
	}
	if dump.Identity.Name != identity.Name() ||
		dump.Identity.Version != identity.Version() ||
		dump.Identity.Commit != identity.Commit() ||
		dump.Identity.BuildDate != identity.BuildDate() ||
		dump.Identity.Dirty != identity.Dirty() ||
		dump.Identity.GoVersion != identity.GoVersion() ||
		dump.Identity.Platform != identity.Platform() {
		t.Errorf("identity = %+v, want the running binary's identity", dump.Identity)
	}
	if dump.ConfigFile == "" {
		t.Error("config_file empty, want the fixture's config path")
	}

	if len(dump.Rules) != 4 {
		t.Fatalf("rules = %d, want 4 (body %s)", len(dump.Rules), body)
	}
	r0 := dump.Rules[0]
	if r0.Match.PathSuffix != ".iso" || r0.Cache != "never" {
		t.Errorf("rules[0] = %+v, want the .iso never rule", r0)
	}
	r1 := dump.Rules[1]
	if r1.Match.PathExact != "/repo/neverchanges.tar.gz" || r1.Revalidate == nil || *r1.Revalidate != "never" {
		t.Errorf("rules[1] = %+v, want the always/never-rewalidate rule", r1)
	}
	r2 := dump.Rules[2]
	if r2.Match.PathGlob != "/debian/pool/main/*" || r2.Fill != "sync" {
		t.Errorf("rules[2] = %+v, want the glob sync rule", r2)
	}
	r3 := dump.Rules[3]
	if r3.Match.SizeAbove == nil || *r3.Match.SizeAbove != 2<<30 {
		t.Errorf("rules[3].size_above = %v, want 2GiB", r3.Match.SizeAbove)
	}
	if r3.Cache != "never" {
		t.Errorf("rules[3].cache = %q, want never", r3.Cache)
	}
}

// driveAdminTraffic produces, through the real main handler, one
// response of every serving decision plus one 404: a sync MISS of
// file.txt, a HIT of it, a never-rule BYPASS of file.bin, a STALE of
// file.txt after an origin change, and a 404 for a missing path. The
// returned byte counts are what every counter test asserts against.
func driveAdminTraffic(t *testing.T, f *adminFixture) {
	t.Helper()

	resp, body := mainGet(t, f, "/file.txt")
	if resp.Header.Get("Cached-Status") != "MISS" || len(body) != fileSize {
		t.Fatalf("first GET: status %q len %d, want MISS of %d", resp.Header.Get("Cached-Status"), len(body), fileSize)
	}
	resp, body = mainGet(t, f, "/file.txt")
	if resp.Header.Get("Cached-Status") != "HIT" || len(body) != fileSize {
		t.Fatalf("second GET: status %q, want HIT", resp.Header.Get("Cached-Status"))
	}
	resp, body = mainGet(t, f, "/file.bin")
	if resp.Header.Get("Cached-Status") != "BYPASS" {
		t.Fatalf("file.bin GET: status %q, want BYPASS under the never rule", resp.Header.Get("Cached-Status"))
	}
	if len(body) != 15 { // "\x00binary\x1fcontent"
		t.Fatalf("file.bin body len = %d, want 15", len(body))
	}
	rewriteFixtureFile(t, f, "file.txt", strings.Repeat("x", 500))
	resp, body = mainGet(t, f, "/file.txt")
	if resp.Header.Get("Cached-Status") != "STALE" || len(body) != 500 {
		t.Fatalf("changed GET: status %q len %d, want STALE of 500", resp.Header.Get("Cached-Status"), len(body))
	}
	resp, _ = mainGet(t, f, "/no-such-file")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing GET: status %d, want 404", resp.StatusCode)
	}
}

// parseExposition reads a Prometheus text exposition into a map from
// the full sample name (labels included) to its value.
func parseExposition(t *testing.T, body string) map[string]float64 {
	t.Helper()
	out := make(map[string]float64)
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, " ")
		if !ok {
			t.Fatalf("malformed exposition line %q", line)
		}
		v, err := strconv.ParseFloat(value, 64)
		if err != nil {
			t.Fatalf("exposition value for %s: %v", name, err)
		}
		out[name] = v
	}
	return out
}

func TestAdminStatsSnapshotCountsEveryDecision(t *testing.T) {
	f := newAdminFixture(t, `
rules:
  - match: { path_suffix: .bin }
    cache: never
`)
	driveAdminTraffic(t, f)

	resp, body := adminGet(t, f.admin.URL+"/api/stats")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var stats struct {
		Hits     int64 `json:"hits"`
		Misses   int64 `json:"misses"`
		Bypasses int64 `json:"bypasses"`
		Stales   int64 `json:"stales"`

		HitRatio float64 `json:"hit_ratio"`

		BytesServed struct {
			Cache int64 `json:"cache"`
			Disk  int64 `json:"disk"`
		} `json:"bytes_served"`

		Entries        int64 `json:"entries"`
		AccountedBytes int64 `json:"accounted_bytes"`
		ReservedBytes  int64 `json:"reserved_bytes"`
		Evictions      int64 `json:"evictions"`

		Fills struct {
			Sync  int64 `json:"sync"`
			Async int64 `json:"async"`
		} `json:"fills"`

		RuleDecisions struct {
			NeverBypass      int64 `json:"never_bypass"`
			ForcedAdmission  int64 `json:"forced_admission"`
			ForcedFill       int64 `json:"forced_fill"`
			AlwaysCapRefusal int64 `json:"always_cap_refusal"`
		} `json:"rule_decisions"`

		ReservationRefused int64 `json:"reservation_refused"`

		Prefill struct {
			Active     bool  `json:"active"`
			Total      int64 `json:"total"`
			Remaining  int64 `json:"remaining"`
			Loaded     int64 `json:"loaded"`
			Bytes      int64 `json:"bytes"`
			Skipped    int64 `json:"skipped"`
			Failed     int64 `json:"failed"`
			SaveErrors int64 `json:"save_errors"`
		} `json:"prefill"`

		Latency map[string]struct {
			Count      int64   `json:"count"`
			AvgSeconds float64 `json:"avg_seconds"`
			P50Seconds float64 `json:"p50_seconds"`
			P95Seconds float64 `json:"p95_seconds"`
			P99Seconds float64 `json:"p99_seconds"`
		} `json:"latency"`
	}
	decodeJSON(t, "/api/stats", body, &stats)

	if stats.Hits != 1 || stats.Misses != 1 || stats.Bypasses != 1 || stats.Stales != 1 {
		t.Errorf("decisions = hit %d miss %d bypass %d stale %d, want 1 1 1 1",
			stats.Hits, stats.Misses, stats.Bypasses, stats.Stales)
	}
	if want := 0.25; stats.HitRatio != want {
		t.Errorf("hit_ratio = %v, want %v (1 of 4 responses was a HIT)", stats.HitRatio, want)
	}
	if want := int64(fileSize + fileSize + 500); stats.BytesServed.Cache != want {
		t.Errorf("bytes served from cache = %d, want %d", stats.BytesServed.Cache, want)
	}
	if stats.BytesServed.Disk != 15 {
		t.Errorf("bytes served from disk = %d, want 15 (the bypassed file.bin)", stats.BytesServed.Disk)
	}
	if stats.Entries != 1 {
		t.Errorf("entries = %d, want 1 (file.txt, refilled)", stats.Entries)
	}
	if want := accountedFor("file.txt", 500); stats.AccountedBytes != want {
		t.Errorf("accounted bytes = %d, want %d", stats.AccountedBytes, want)
	}
	if stats.ReservedBytes != 0 {
		t.Errorf("reserved bytes = %d, want 0 (no fills in flight)", stats.ReservedBytes)
	}
	if stats.Evictions != 0 {
		t.Errorf("evictions = %d, want 0 (invalidations are not pressure evictions)", stats.Evictions)
	}
	if stats.Fills.Sync != 2 || stats.Fills.Async != 0 {
		t.Errorf("fills = sync %d async %d, want 2 0 (the miss and the stale refill)", stats.Fills.Sync, stats.Fills.Async)
	}
	if stats.RuleDecisions.NeverBypass != 1 {
		t.Errorf("never-bypass rule decisions = %d, want 1", stats.RuleDecisions.NeverBypass)
	}
	if stats.RuleDecisions.ForcedAdmission != 0 || stats.RuleDecisions.ForcedFill != 0 || stats.RuleDecisions.AlwaysCapRefusal != 0 {
		t.Errorf("rule decisions = %+v, want the other three zero", stats.RuleDecisions)
	}
	if stats.ReservationRefused != 0 {
		t.Errorf("reservation_refused = %d, want 0 (no budget refusals)", stats.ReservationRefused)
	}
	if stats.Prefill.Active || stats.Prefill.Total != 0 || stats.Prefill.Remaining != 0 ||
		stats.Prefill.Loaded != 0 || stats.Prefill.Bytes != 0 || stats.Prefill.Skipped != 0 ||
		stats.Prefill.Failed != 0 || stats.Prefill.SaveErrors != 0 {
		t.Errorf("prefill stats = %+v, want all zero/inactive when no prefill ran", stats.Prefill)
	}

	// The latency summary: one observation per decision, all four
	// decisions present, zero-valued quantiles nowhere.
	for _, d := range []string{"hit", "miss", "bypass", "stale"} {
		lat, ok := stats.Latency[d]
		if !ok {
			t.Fatalf("latency summary missing the %q decision (got %v)", d, stats.Latency)
		}
		if lat.Count != 1 {
			t.Errorf("latency[%q].count = %d, want 1", d, lat.Count)
		}
		if lat.AvgSeconds <= 0 || lat.P50Seconds <= 0 || lat.P95Seconds <= 0 || lat.P99Seconds <= 0 {
			t.Errorf("latency[%q] = %+v, want positive duration stats", d, lat)
		}
	}
}

func TestMetricsExpositionServesBoundedAggregates(t *testing.T) {
	f := newAdminFixture(t, `
rules:
  - match: { path_suffix: .bin }
    cache: never
`)
	driveAdminTraffic(t, f)

	resp, body := adminGet(t, f.admin.URL+"/metrics")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content type = %q, want the Prometheus text exposition form", ct)
	}
	m := parseExposition(t, body)

	// Decision counters, exactly the traffic driven above.
	buildInfo := fmt.Sprintf(`cached_build_info{version=%q,commit=%q,build_date=%q,dirty=%q,go_version=%q,platform=%q}`,
		identity.Version(), identity.Commit(), identity.BuildDate(),
		identity.Dirty(), identity.GoVersion(), identity.Platform())
	for name, want := range map[string]float64{
		`cached_responses_total{decision="hit"}`:                 1,
		`cached_responses_total{decision="miss"}`:                1,
		`cached_responses_total{decision="bypass"}`:              1,
		`cached_responses_total{decision="stale"}`:               1,
		`cached_bytes_served_total{source="cache"}`:              float64(fileSize + fileSize + 500),
		`cached_bytes_served_total{source="disk"}`:               15,
		`cached_fills_total{mode="sync"}`:                        2,
		`cached_fills_total{mode="async"}`:                       0,
		`cached_evictions_total`:                                 0,
		`cached_rule_decisions_total{kind="never_bypass"}`:       1,
		`cached_rule_decisions_total{kind="forced_admission"}`:   0,
		`cached_rule_decisions_total{kind="forced_fill"}`:        0,
		`cached_rule_decisions_total{kind="always_cap_refusal"}`: 0,
		`cached_reservation_refused_total`:                       0,
		`cached_entries`:                                         1,
		`cached_accounted_bytes`:                                 float64(accountedFor("file.txt", 500)),
		`cached_reserved_bytes`:                                  0,
		`cached_reconcile_drift_total`:                           0, // ticket 10's sweeps, pre-registered at zero
		`cached_integrity_failures_total`:                        0,
		`cached_prefill_active`:                                  0,
		`cached_prefill_keys`:                                    0,
		`cached_prefill_remaining`:                               0,
		`cached_prefill_loaded_total`:                            0,
		`cached_prefill_bytes_total`:                             0,
		`cached_prefill_skipped_total`:                           0,
		`cached_prefill_failed_total`:                            0,
		`cached_entry_list_save_errors_total`:                    0,
		buildInfo:                                                1,
	} {
		if got, ok := m[name]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", name, got, ok, want)
		}
	}

	// The latency histogram: all four decisions present, one
	// observation each, in the classic le-bucket exposition.
	for _, d := range []string{"hit", "miss", "bypass", "stale"} {
		if got, ok := m[fmt.Sprintf(`cached_request_duration_seconds_count{decision=%q}`, d)]; !ok || got != 1 {
			t.Errorf("latency count for decision %q = %v (present %v), want 1", d, got, ok)
		}
		var sawBucket bool
		for name := range m {
			if strings.HasPrefix(name, `cached_request_duration_seconds_bucket{decision="`+d+`"`) {
				sawBucket = true
				break
			}
		}
		if !sawBucket {
			t.Errorf("no le-bucket series for decision %q in the exposition", d)
		}
	}

	// Per-shard gauges: one pair per configured shard, and their sum
	// is the cache's accounted bytes — the accounting never hides
	// across the partition.
	var shardSum float64
	sawShardGauge := false
	for name, v := range m {
		if strings.HasPrefix(name, `cached_shard_accounted_bytes{shard=`) {
			shardSum += v
			sawShardGauge = true
		}
	}
	if !sawShardGauge {
		t.Error("no cached_shard_accounted_bytes series in the exposition")
	}
	if shardSum != float64(accountedFor("file.txt", 500)) {
		t.Errorf("sum of per-shard accounted gauges = %v, want %v", shardSum, float64(accountedFor("file.txt", 500)))
	}
	if _, ok := m[`cached_shard_reserved_bytes{shard="0"}`]; !ok {
		t.Error("no cached_shard_reserved_bytes{shard=\"0\"} series in the exposition")
	}

	// Cardinality is bounded: no series carries a per-file label.
	for _, path := range []string{"file.txt", "file.bin"} {
		for name := range m {
			if strings.Contains(name, path) {
				t.Errorf("per-file series %q in the exposition", name)
			}
		}
	}
}

// getEntries drives the three fixture files into the cache with
// distinct hit counts and returns the decoded /api/entries response
// for one query.
func getEntries(t *testing.T, f *adminFixture, query string) (entriesResponseJSON, string) {
	t.Helper()
	mainGet(t, f, "/file.txt") // MISS
	mainGet(t, f, "/big.bin")  // MISS
	mainGet(t, f, "/sub/nested.txt")
	mainGet(t, f, "/file.txt") // HIT 1
	mainGet(t, f, "/file.txt") // HIT 2
	mainGet(t, f, "/big.bin")  // HIT 1

	resp, body := adminGet(t, f.admin.URL+"/api/entries"+query)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/entries%s: status %d, want 200 (body %q)", query, resp.StatusCode, body)
	}
	var got entriesResponseJSON
	decodeJSON(t, "/api/entries", body, &got)
	return got, body
}

func entryKeys(e []entryJSON) []string {
	keys := make([]string, len(e))
	for i, x := range e {
		keys[i] = x.Key
	}
	return keys
}

func TestAdminEntriesDumpSortsAndLimits(t *testing.T) {
	f := newAdminFixture(t, "")

	// Default: sort=bytes (bytes served, descending), limit=100.
	got, _ := getEntries(t, f, "")
	if got.Sort != "bytes" || got.Limit != 100 {
		t.Errorf("defaults: sort %q limit %d, want bytes 100", got.Sort, got.Limit)
	}
	if got.Total != 3 || got.Returned != 3 {
		t.Fatalf("total %d returned %d, want 3 3", got.Total, got.Returned)
	}
	if keys := entryKeys(got.Entries); !equal(keys, []string{"big.bin", "file.txt", "sub/nested.txt"}) {
		t.Errorf("default order = %v, want bytes-served descending", keys)
	}

	// Per-entry fields, independently recomputed.
	big := got.Entries[0]
	if big.Size != bigSize || big.Hits != 1 || big.BytesServed != bigSize {
		t.Errorf("big.bin entry = %+v, want size %d hits 1 bytes %d", big, bigSize, bigSize)
	}
	if big.Segment != "window" {
		t.Errorf("big.bin segment = %q, want window (a fresh entry)", big.Segment)
	}
	if big.ModTime == "" || big.LastAccess == "" {
		t.Errorf("big.bin times = %q / %q, want RFC3339 modtime and last access", big.ModTime, big.LastAccess)
	}

	var small entryJSON
	for _, e := range got.Entries {
		if e.Key == "file.txt" {
			small = e
		}
	}
	if small.Hits != 2 || small.BytesServed != 2*fileSize {
		t.Errorf("file.txt entry = %+v, want hits 2 bytes %d", small, 2*fileSize)
	}
	if want := fileModTime().Format(time.RFC3339); small.ModTime != want {
		t.Errorf("file.txt modtime = %q, want the fixture's pinned %q", small.ModTime, want)
	}
	if last, err := time.Parse(time.RFC3339, small.LastAccess); err != nil || !last.After(fileModTime()) {
		t.Errorf("file.txt last access = %q (err %v), want a post-admission timestamp", small.LastAccess, err)
	}

	// Every ranked sort, each against an independently known order.
	for q, want := range map[string][]string{
		"?sort=hits":   {"file.txt", "big.bin", "sub/nested.txt"},
		"?sort=size":   {"big.bin", "file.txt", "sub/nested.txt"},
		"?sort=recent": {"big.bin", "file.txt", "sub/nested.txt"}, // big.bin's hit is the newest access so far
	} {
		got, _ := getEntries(t, f, q)
		if keys := entryKeys(got.Entries); !equal(keys, want) {
			t.Errorf("sort %s order = %v, want %v", q, keys, want)
		}
	}

	// Recency tracks the last access, not the admission: one more hit
	// on the coldest file and it leads the recent sort.
	mainGet(t, f, "/sub/nested.txt")
	_, body := adminGet(t, f.admin.URL+"/api/entries?sort=recent")
	var recent entriesResponseJSON
	decodeJSON(t, "/api/entries?sort=recent", body, &recent)
	if keys := entryKeys(recent.Entries); keys[0] != "sub/nested.txt" {
		t.Errorf("recent order after the last hit = %v, want sub/nested.txt first", keys)
	}

	// Limit truncates after the sort.
	got, _ = getEntries(t, f, "?sort=hits&limit=1")
	if got.Total != 3 || got.Returned != 1 || len(got.Entries) != 1 {
		t.Fatalf("limited dump: total %d returned %d len %d, want 3 1 1", got.Total, got.Returned, len(got.Entries))
	}
	if got.Entries[0].Key != "file.txt" {
		t.Errorf("limit=1 head = %q, want file.txt (the hit leader)", got.Entries[0].Key)
	}
}

func TestAdminEntriesRejectsBadSortAndLimit(t *testing.T) {
	f := newAdminFixture(t, "")
	mainGet(t, f, "/file.txt")

	for _, q := range []string{"?sort=bogus", "?limit=0", "?limit=-1", "?limit=abc"} {
		resp, body := adminGet(t, f.admin.URL+"/api/entries"+q)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("GET /api/entries%s: status %d, want 400 (body %q)", q, resp.StatusCode, body)
		}
		var e map[string]string
		decodeJSON(t, "400", body, &e)
		if e["error"] == "" {
			t.Errorf("GET /api/entries%s body = %q, want a JSON error", q, body)
		}
	}
}

func TestAdminEntriesEmptyCacheDumpsEmptyArray(t *testing.T) {
	f := newAdminFixture(t, "")

	resp, body := adminGet(t, f.admin.URL+"/api/entries")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var got entriesResponseJSON
	decodeJSON(t, "/api/entries", body, &got)
	if got.Total != 0 || len(got.Entries) != 0 {
		t.Errorf("empty dump: total %d entries %v, want 0 none", got.Total, got.Entries)
	}
	if !strings.Contains(body, `"entries": [`) || strings.Contains(body, `"entries": null`) {
		t.Errorf("empty dump body = %q, want an empty JSON array, not null", body)
	}
}

func TestAdminEntriesReportAdmissionAge(t *testing.T) {
	// Spec story 30 lists "age" among the dump's facts: an entry
	// records its admission once, at the commit that stores it, and
	// the dump exposes it as age_seconds — whole seconds since
	// admission, additive to the existing fields. The age is decoded
	// through a test-local view with a pointer field so the assertion
	// itself is the red: pre-fix, the field simply is not there.
	f := newAdminFixture(t, "")

	mainGet(t, f, "/file.txt") // MISS: commits one entry

	_, body := adminGet(t, f.admin.URL+"/api/entries")
	var dump struct {
		Entries []struct {
			Key        string `json:"key"`
			AgeSeconds *int64 `json:"age_seconds"`
		} `json:"entries"`
	}
	decodeJSON(t, "/api/entries", body, &dump)
	if len(dump.Entries) != 1 {
		t.Fatalf("dump returned %d entries, want the one committed file", len(dump.Entries))
	}
	if dump.Entries[0].Key != "file.txt" {
		t.Fatalf("dump key = %q, want file.txt", dump.Entries[0].Key)
	}
	if dump.Entries[0].AgeSeconds == nil {
		t.Fatalf("entry has no age_seconds field — the dump must expose the admission age (spec story 30): %s", body)
	}
	if *dump.Entries[0].AgeSeconds < 0 {
		t.Errorf("fresh entry age_seconds = %d, want a non-negative count", *dump.Entries[0].AgeSeconds)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAPIRefreshUncachedPathIsNoOp(t *testing.T) {
	f := newAdminFixture(t, "")

	// A path that exists on the origin but was never cached, and one
	// that does not exist at all: both not_cached, and neither fills
	// anything (no store, no origin read).
	opens := f.src.opens.Load()
	for _, path := range []string{"file.txt", "/file.txt", "no-such-file"} {
		resp, body := adminPost(t, f.admin.URL+"/api/refresh?path="+urlQueryEscape(path))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("refresh %q: status %d, want 200 (body %q)", path, resp.StatusCode, body)
		}
		var got refreshJSON
		decodeJSON(t, "/api/refresh", body, &got)
		if got.Status != "not_cached" {
			t.Errorf("refresh %q status = %q, want not_cached", path, got.Status)
		}
	}
	if st := f.cache.Stats(); st.Entries != 0 || st.SyncFills != 0 || st.AsyncFills != 0 {
		t.Errorf("uncached refresh did work: entries %d fills %d/%d, want none", st.Entries, st.SyncFills, st.AsyncFills)
	}
	if f.src.opens.Load() != opens {
		t.Errorf("uncached refresh opened the origin %d times, want 0", f.src.opens.Load()-opens)
	}

	// The path parameter is required.
	resp, body := adminPost(t, f.admin.URL+"/api/refresh")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("refresh without path: status %d, want 400 (body %q)", resp.StatusCode, body)
	}
}

func TestAPIRefreshUnchangedPathConfirmsEntry(t *testing.T) {
	// revalidate_ttl batches per-hit stats, so the refresh's forced
	// revalidation is observable: the entry's window re-arms and the
	// next hit skips its stat.
	f := newAdminFixture(t, `
cache:
  revalidate_ttl: 1h
`)

	mainGet(t, f, "/file.txt") // MISS: one stat from the fill
	stats := f.src.stats.Load()

	resp, body := adminPost(t, f.admin.URL+"/api/refresh?path=file.txt")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var got refreshJSON
	decodeJSON(t, "/api/refresh", body, &got)
	if got.Status != "refreshed" {
		t.Fatalf("unchanged refresh status = %q, want refreshed", got.Status)
	}

	// The forced revalidation stat happened (and nothing re-filled).
	if n := f.src.stats.Load(); n != stats+1 {
		t.Errorf("origin stats after refresh = %d, want %d (the forced revalidation)", n, stats+1)
	}
	st := f.cache.Stats()
	if st.SyncFills != 1 || st.Entries != 1 {
		t.Errorf("unchanged refresh refilled: fills %d entries %d, want the original 1/1", st.SyncFills, st.Entries)
	}

	// The confirmed entry serves as a HIT, and the freshness window
	// (re-armed by the refresh) lets that hit skip its own stat.
	r, body := mainGet(t, f, "/file.txt")
	if r.Header.Get("Cached-Status") != "HIT" || len(body) != fileSize {
		t.Fatalf("GET after refresh: %q, want HIT without origin work", r.Header.Get("Cached-Status"))
	}
	if n := f.src.stats.Load(); n != stats+1 {
		t.Errorf("origin stats after the post-refresh hit = %d, want %d (the hit skipped its revalidation)", n, stats+1)
	}
}

func TestAPIRefreshChangedSmallPathRefillsSynchronously(t *testing.T) {
	f := newAdminFixture(t, "")

	mainGet(t, f, "/file.txt") // MISS, one origin open from the fill
	opens := f.src.opens.Load()

	rewriteFixtureFile(t, f, "file.txt", strings.Repeat("x", 500))
	resp, body := adminPost(t, f.admin.URL+"/api/refresh?path=/file.txt")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var got refreshJSON
	decodeJSON(t, "/api/refresh", body, &got)
	if got.Status != "refreshed" {
		t.Fatalf("changed sync refresh status = %q, want refreshed", got.Status)
	}

	// The refill re-read the origin once.
	if n := f.src.opens.Load(); n != opens+1 {
		t.Errorf("origin opens after refresh = %d, want %d (one refill read)", n, opens+1)
	}
	if st := f.cache.Stats(); st.SyncFills != 2 {
		t.Errorf("sync fills = %d, want 2 (the miss and the refresh refill)", st.SyncFills)
	}

	// The next request HITs with the new bytes: refresh already did
	// the work, no STALE detour for the client.
	r, body := mainGet(t, f, "/file.txt")
	if r.Header.Get("Cached-Status") != "HIT" || len(body) != 500 {
		t.Fatalf("GET after refresh: status %q len %d, want HIT of 500 new bytes",
			r.Header.Get("Cached-Status"), len(body))
	}
}

func TestAPIRefreshChangedLargePathRefillsInBackground(t *testing.T) {
	// sync_fill_max 1KiB puts big.bin (256KiB) in async territory.
	f := newAdminFixture(t, `
cache:
  sync_fill_max: 1KiB
`)

	// Fill big.bin through the normal pipeline and wait for the
	// background loader.
	mainGet(t, f, "/big.bin")
	pollUntil(t, 2*time.Second, "background fill of big.bin", func() bool {
		r, _ := mainGet(t, f, "/big.bin")
		return r.Header.Get("Cached-Status") == "HIT"
	})

	rewriteFixtureFile(t, f, "big.bin", strings.Repeat("y", 300*1024))
	resp, body := adminPost(t, f.admin.URL+"/api/refresh?path=big.bin")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var got refreshJSON
	decodeJSON(t, "/api/refresh", body, &got)
	if got.Status != "refreshing" {
		t.Fatalf("changed async refresh status = %q, want refreshing (returned immediately)", got.Status)
	}

	// The background refill lands; the next request then HITs the new
	// bytes.
	pollUntil(t, 2*time.Second, "background refresh refill of big.bin", func() bool {
		r, body := mainGet(t, f, "/big.bin")
		return r.Header.Get("Cached-Status") == "HIT" && len(body) == 300*1024
	})
	if st := f.cache.Stats(); st.AsyncFills < 2 {
		t.Errorf("async fills = %d, want at least 2 (the miss loader and the refresh loader)", st.AsyncFills)
	}
}

func TestAPIEvictAndFlushAreObservableThroughServing(t *testing.T) {
	f := newAdminFixture(t, "")

	mainGet(t, f, "/file.txt") // MISS
	mainGet(t, f, "/big.bin")  // MISS

	// Evict one path: evicted true once, false after, and the serving
	// path re misses it while the other entry survives.
	resp, body := adminPost(t, f.admin.URL+"/api/evict?path=file.txt")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("evict: status %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var ev evictJSON
	decodeJSON(t, "/api/evict", body, &ev)
	if !ev.Evicted || ev.Path != "file.txt" {
		t.Errorf("evict body = %+v, want {file.txt true}", ev)
	}
	resp, body = adminPost(t, f.admin.URL+"/api/evict?path=file.txt")
	decodeJSON(t, "second evict", body, &ev)
	if ev.Evicted {
		t.Error("second evict reports true, want false (already gone)")
	}
	resp, body = adminPost(t, f.admin.URL+"/api/evict?path=never-cached.txt")
	decodeJSON(t, "uncached evict", body, &ev)
	if ev.Evicted {
		t.Error("uncached evict reports true, want false")
	}
	resp, body = adminPost(t, f.admin.URL+"/api/evict")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("evict without path: status %d, want 400 (body %q)", resp.StatusCode, body)
	}

	if r, _ := mainGet(t, f, "/file.txt"); r.Header.Get("Cached-Status") != "MISS" {
		t.Errorf("GET after evict = %q, want MISS", r.Header.Get("Cached-Status"))
	}
	if r, _ := mainGet(t, f, "/big.bin"); r.Header.Get("Cached-Status") != "HIT" {
		t.Errorf("GET of the surviving entry = %q, want HIT", r.Header.Get("Cached-Status"))
	}

	// The leading-slash form addresses the same key.
	resp, body = adminPost(t, f.admin.URL+"/api/evict?path=/big.bin")
	decodeJSON(t, "slash-form evict", body, &ev)
	if !ev.Evicted {
		t.Error("evict of /big.bin reports false, want true (slash form accepted)")
	}

	// Flush drops everything: both paths re miss, the dump is empty,
	// and nothing counted as an eviction (flush is maintenance).
	mainGet(t, f, "/file.txt")
	mainGet(t, f, "/big.bin")
	resp, body = adminPost(t, f.admin.URL+"/api/flush")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("flush: status %d, want 200 (body %q)", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"flushed": true`) {
		t.Errorf("flush body = %q, want flushed true", body)
	}
	// The dump confirms the flush before any request refills: empty,
	// and nothing counted as an eviction (flush is maintenance, not
	// pressure).
	_, dumpBody := adminGet(t, f.admin.URL+"/api/entries")
	var dump entriesResponseJSON
	decodeJSON(t, "/api/entries after flush", dumpBody, &dump)
	if dump.Total != 0 {
		t.Errorf("entries after flush = %d, want 0", dump.Total)
	}
	if st := f.cache.Stats(); st.Evictions != 0 {
		t.Errorf("evictions after flush = %d, want 0 (flush is not pressure)", st.Evictions)
	}

	// Both paths re miss — the next requests refill them through the
	// normal pipeline.
	for _, path := range []string{"/file.txt", "/big.bin"} {
		if r, _ := mainGet(t, f, path); r.Header.Get("Cached-Status") != "MISS" {
			t.Errorf("GET %s after flush = %q, want MISS", path, r.Header.Get("Cached-Status"))
		}
	}

	// The POST endpoints enforce their method with a JSON 405.
	resp, body = adminGet(t, f.admin.URL+"/api/flush")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /api/flush: status %d, want 405 (body %q)", resp.StatusCode, body)
	}
	if allow := resp.Header.Get("Allow"); allow != http.MethodPost {
		t.Errorf("Allow = %q, want POST", allow)
	}
}

func TestAPIEvictListingAddressedBySlashPath(t *testing.T) {
	// GLOSSARY's Entry covers listings, and a ?path= with a trailing
	// slash addresses one — files never end in "/", and the 301
	// machinery guarantees the slash form for directories: evicting
	// a cached listing reports evicted: true, the next GET regenerates
	// it (MISS), and the root listing is addressed the same way. A
	// dir path without the slash is the file-key form and does not
	// address the listing.
	f := newAdminFixture(t, "")

	if r, _ := mainGet(t, f, "/sub/"); r.Header.Get("Cached-Status") != "MISS" {
		t.Fatalf("first GET /sub/: %q, want MISS", r.Header.Get("Cached-Status"))
	}
	if r, _ := mainGet(t, f, "/sub/"); r.Header.Get("Cached-Status") != "HIT" {
		t.Fatalf("second GET /sub/: %q, want HIT", r.Header.Get("Cached-Status"))
	}

	resp, body := adminPost(t, f.admin.URL+"/api/evict?path="+urlQueryEscape("/sub/"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("evict listing: status %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var ev evictJSON
	decodeJSON(t, "evict listing", body, &ev)
	if !ev.Evicted || ev.Path != "/sub/" {
		t.Errorf("evict listing body = %+v, want {/sub/ true}", ev)
	}

	// The evicted listing regenerates on the next request: MISS.
	if r, _ := mainGet(t, f, "/sub/"); r.Header.Get("Cached-Status") != "MISS" {
		t.Errorf("GET /sub/ after evict: %q, want MISS (regenerated)", r.Header.Get("Cached-Status"))
	}

	// An uncached listing reports false, and the slash-less form is
	// the file-key form: neither addresses the (now re-cached)
	// listing, so neither reports true.
	mainGet(t, f, "/sub/") // re-cache the listing for the negative forms
	for _, path := range []string{"/no-such-dir/", "/sub"} {
		resp, body = adminPost(t, f.admin.URL+"/api/evict?path="+urlQueryEscape(path))
		decodeJSON(t, "evict "+path, body, &ev)
		if ev.Evicted {
			t.Errorf("evict %q reports true, want false (not a cached key in that form)", path)
		}
	}
	// The listing survived the negative forms.
	if r, _ := mainGet(t, f, "/sub/"); r.Header.Get("Cached-Status") != "HIT" {
		t.Errorf("GET /sub/ after negative evicts: %q, want HIT", r.Header.Get("Cached-Status"))
	}

	// The root listing is addressed the same way.
	if r, _ := mainGet(t, f, "/"); r.Header.Get("Cached-Status") != "MISS" {
		t.Fatalf("first GET /: %q, want MISS", r.Header.Get("Cached-Status"))
	}
	resp, body = adminPost(t, f.admin.URL+"/api/evict?path="+urlQueryEscape("/"))
	decodeJSON(t, "evict root listing", body, &ev)
	if !ev.Evicted {
		t.Error("evict root listing reports false, want true")
	}
}

func TestAPIRefreshListingCachedAndNotCached(t *testing.T) {
	f := newAdminFixture(t, "")

	// Uncached listing: not_cached, a no-op by contract — no fill.
	resp, body := adminPost(t, f.admin.URL+"/api/refresh?path="+urlQueryEscape("/sub/"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("refresh uncached listing: status %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var got refreshJSON
	decodeJSON(t, "refresh uncached listing", body, &got)
	if got.Status != "not_cached" {
		t.Fatalf("refresh uncached listing status = %q, want not_cached", got.Status)
	}
	if st := f.cache.Stats(); st.Entries != 0 || st.SyncFills != 0 {
		t.Errorf("uncached listing refresh did work: entries %d sync fills %d, want none", st.Entries, st.SyncFills)
	}

	// Cached, unchanged directory: refreshed — confirmed with no
	// re-render (the listing fill count stays at one), and the next
	// GET serves the HIT.
	mainGet(t, f, "/sub/") // MISS: the one listing fill (listings fill synchronously)
	if st := f.cache.Stats(); st.SyncFills != 1 {
		t.Fatalf("listing GET fill count = %d, want 1", st.SyncFills)
	}
	resp, body = adminPost(t, f.admin.URL+"/api/refresh?path="+urlQueryEscape("/sub/"))
	decodeJSON(t, "refresh unchanged listing", body, &got)
	if got.Status != "refreshed" {
		t.Fatalf("unchanged listing refresh status = %q, want refreshed", got.Status)
	}
	if st := f.cache.Stats(); st.SyncFills != 1 {
		t.Errorf("unchanged listing refresh re-rendered: sync fills = %d, want 1 (confirmed, no re-read)", st.SyncFills)
	}
	if r, _ := mainGet(t, f, "/sub/"); r.Header.Get("Cached-Status") != "HIT" {
		t.Errorf("GET /sub/ after unchanged refresh: %q, want HIT", r.Header.Get("Cached-Status"))
	}

	// Cached, changed directory (a file lands in sub/ — the
	// directory's mtime bumps): refreshed — evicted and regenerated
	// through the normal listing pipeline, so the next GET is a HIT
	// whose listing already shows the new directory state.
	rewriteFixtureFile(t, f, "sub/added.txt", "added content")
	resp, body = adminPost(t, f.admin.URL+"/api/refresh?path="+urlQueryEscape("/sub/"))
	decodeJSON(t, "refresh changed listing", body, &got)
	if got.Status != "refreshed" {
		t.Fatalf("changed listing refresh status = %q, want refreshed", got.Status)
	}
	if st := f.cache.Stats(); st.SyncFills != 2 {
		t.Errorf("changed listing refresh sync fills = %d, want 2 (the miss and the regeneration)", st.SyncFills)
	}
	r, listing := mainGet(t, f, "/sub/")
	if r.Header.Get("Cached-Status") != "HIT" {
		t.Errorf("GET /sub/ after changed refresh: %q, want HIT (already regenerated)", r.Header.Get("Cached-Status"))
	}
	if !strings.Contains(listing, "added.txt") {
		t.Error("regenerated listing does not show the added file")
	}
}

// urlQueryEscape escapes one query value the way a URL wants it.
func urlQueryEscape(s string) string {
	return strings.ReplaceAll(s, "/", "%2F")
}
