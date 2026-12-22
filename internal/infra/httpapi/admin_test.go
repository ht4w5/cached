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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/ht4w5/cached/internal/app"
	"github.com/ht4w5/cached/internal/infra/config"
	"github.com/ht4w5/cached/internal/infra/fsorigin"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/rules"
)

// adminFixture is the full two-router stack: the main serving handler
// (wrapped by the metrics middleware) and the admin router, sharing one
// origin, cache, rule set, and metrics registry.
type adminFixture struct {
	main  *httptest.Server
	admin *httptest.Server

	src   *countingSource
	cache *memorycache.Cache
	files *app.FileServer
	cfg   *config.Config
	log   *bytes.Buffer
}

// newAdminFixture composes the stack the way cmd/cached does: the
// configuration (YAML body, or flags and defaults when empty) drives
// the cache, the compiled rules, and both routers. The fixture
// repository is the one from handler_test.go.
func newAdminFixture(t *testing.T, cfgYAML string) *adminFixture {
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
		Cap:             cfg.Cache.MaxSize,
		Shards:          cfg.Cache.Shards,
		WindowRatio:     cfg.Cache.WindowRatio,
		ProtectedRatio:  cfg.Cache.ProtectedRatio,
		SketchWidthBits: cfg.Cache.SketchWidthBits,
		AdmissionWeight: cfg.Cache.AdmissionWeight,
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
	t.Cleanup(func() { drainLoaders(files) })

	m := NewMetrics(cache)
	var logbuf bytes.Buffer
	log := zerolog.New(&logbuf)

	main := httptest.NewServer(m.Middleware(NewHandler(files)))
	t.Cleanup(main.Close)
	admin := httptest.NewServer(NewAdmin(files, cache, src, cfg, m, log))
	t.Cleanup(admin.Close)

	return &adminFixture{
		main:  main,
		admin: admin,
		src:   src,
		cache: cache,
		files: files,
		cfg:   cfg,
		log:   &logbuf,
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
			MaxSize     int64 `json:"max_size"`
			SyncFillMax int64 `json:"sync_fill_max"`
			Shards      int   `json:"shards"`
		} `json:"cache"`
		Log struct {
			Level string `json:"level"`
		} `json:"log"`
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
	if dump.Log.Level != "info" {
		t.Errorf("log.level = %q, want info", dump.Log.Level)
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
