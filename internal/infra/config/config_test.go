package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
)

// withDefaultPath points the probed default config path at a chosen
// location, so Load("") tests are deterministic regardless of the machine
// they run on.
func withDefaultPath(t *testing.T, path string) {
	t.Helper()
	prev := DefaultPath
	DefaultPath = path
	t.Cleanup(func() { DefaultPath = prev })
}

// absentDefaultPath returns a path guaranteed not to exist.
func absentDefaultPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "no-default-config.yaml")
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// wantDefaults is the effective configuration when no flag and no file set
// anything: the built-in defaults from the spec's YAML prototype.
func wantDefaults() Config {
	return Config{
		Server: Server{
			Listen:         "127.0.0.1:8080",
			UnixSocketMode: 0o660,
		},
		HTTP: HTTP{
			H2C:             true,
			ReadTimeout:     30 * time.Second,
			WriteTimeout:    0, // unlimited
			IdleTimeout:     120 * time.Second,
			MaxHeaderBytes:  16 << 10,
			ShutdownTimeout: 30 * time.Second,
		},
		Log: Log{Level: "info", Format: "json"},
		Cache: Cache{
			MaxSize:          1 << 30,
			MaxEntrySize:     1 << 30,
			MaxReservedRatio: 0,
			SyncFillMax:      4 << 20,
			MinAccesses:      DefaultCacheMinAccesses,
			AccessWindow:     DefaultCacheAccessWindow,
			Shards:           32,

			WindowRatio:     memorycache.DefaultWindowRatio,
			ProtectedRatio:  memorycache.DefaultProtectedRatio,
			SketchWidthBits: memorycache.DefaultSketchWidthBits,
			SketchAgingAdds: memorycache.DefaultSketchAgingAdds,
			AdmissionWeight: domain.WeightBytes,
			RevalidateTTL:   0, // 0s: every hit revalidates against the origin

			ReconcileInterval: time.Minute,
			IntegrityCheck:    false,
			IntegrityInterval: 10 * time.Minute,

			EntryListPath:          DefaultCacheEntryListPath,
			EntryListInterval:      DefaultCacheEntryListInterval,
			MaxDiskReadBytesPerSec: DefaultCacheMaxDiskReadBytesPerSec,
		},
	}
}

func TestLoadFlagsOnlyUsesDefaults(t *testing.T) {
	withDefaultPath(t, absentDefaultPath(t))

	cfg, err := Load("", CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Rules) != 0 {
		t.Errorf("rules = %d, want none (flags-only defaults)", len(cfg.Rules))
	}
	want := wantDefaults()
	want.Server.Root = "/srv/mirror"
	// Config as a whole is no longer comparable (it carries the rules
	// slice); its sections are.
	if !reflect.DeepEqual(cfg.Server, want.Server) {
		t.Errorf("server = %+v, want %+v", cfg.Server, want.Server)
	}
	if cfg.HTTP != want.HTTP {
		t.Errorf("http = %+v, want %+v", cfg.HTTP, want.HTTP)
	}
	if cfg.Log != want.Log {
		t.Errorf("log = %+v, want %+v", cfg.Log, want.Log)
	}
	if cfg.Cache != want.Cache {
		t.Errorf("cache = %+v, want %+v", cfg.Cache, want.Cache)
	}
	if cfg.SourcePath != "" {
		t.Errorf("SourcePath = %q, want empty (no file was read)", cfg.SourcePath)
	}
}

func TestLoadMissingExplicitFileIsError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	_, err := Load(missing, CLI{Root: "/srv/mirror"})
	if err == nil {
		t.Fatal("Load(missing file) succeeded, want error")
	}
	for _, want := range []string{"config file", missing} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want mentioning %q", err, want)
		}
	}
}

func TestLoadAbsentDefaultFileIsNotAnError(t *testing.T) {
	withDefaultPath(t, absentDefaultPath(t))

	// No -c given and the default path does not exist: flags and defaults
	// only, no error.
	cfg, err := Load("", CLI{Root: "/srv/mirror", Listen: "unix:/run/cached/cached.sock"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Listen != "unix:/run/cached/cached.sock" {
		t.Errorf("listen = %q, want the --listen flag value", cfg.Server.Listen)
	}
	if cfg.SourcePath != "" {
		t.Errorf("SourcePath = %q, want empty", cfg.SourcePath)
	}
}

func TestLoadExistingDefaultFileIsUsed(t *testing.T) {
	path := writeConfig(t, "server:\n  root: /from-default\n")
	withDefaultPath(t, path)

	cfg, err := Load("", CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Root != "/from-default" {
		t.Errorf("root = %q, want the default file's value", cfg.Server.Root)
	}
	if cfg.SourcePath != path {
		t.Errorf("SourcePath = %q, want %q", cfg.SourcePath, path)
	}
}

func TestLoadRequiresRoot(t *testing.T) {
	withDefaultPath(t, absentDefaultPath(t))

	_, err := Load("", CLI{})
	if err == nil {
		t.Fatal("Load without any root succeeded, want error")
	}
	for _, want := range []string{"server.root", "--root"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want mentioning %q", err, want)
		}
	}
}

func TestLoadRejectsBadListenAddress(t *testing.T) {
	withDefaultPath(t, absentDefaultPath(t))

	_, err := Load("", CLI{Root: "/srv/mirror", Listen: "not an address"})
	if err == nil {
		t.Fatal("Load with malformed listen succeeded, want error")
	}
	for _, want := range []string{"server.listen", "not an address"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want mentioning %q", err, want)
		}
	}
}

func TestLoadServerSectionFromYAML(t *testing.T) {
	path := writeConfig(t, `
server:
  listen: unix:/run/cached/cached.sock
  root: /srv/mirror
  unix_socket_mode: "0600"
`)

	cfg, err := Load(path, CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Listen != "unix:/run/cached/cached.sock" {
		t.Errorf("listen = %q, want the file's value", cfg.Server.Listen)
	}
	if cfg.Server.Root != "/srv/mirror" {
		t.Errorf("root = %q, want the file's value", cfg.Server.Root)
	}
	if cfg.Server.UnixSocketMode != 0o600 {
		t.Errorf("unix socket mode = %o, want 600", cfg.Server.UnixSocketMode)
	}
	if cfg.SourcePath != path {
		t.Errorf("SourcePath = %q, want %q", cfg.SourcePath, path)
	}
}

func TestLoadAcceptsUnquotedOctalSocketMode(t *testing.T) {
	path := writeConfig(t, "server:\n  unix_socket_mode: 0644\n")

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.UnixSocketMode != 0o644 {
		t.Errorf("unix socket mode = %o, want 644 (octal, not decimal)", cfg.Server.UnixSocketMode)
	}
}

func TestLoadInvalidUnixSocketModeFails(t *testing.T) {
	for _, body := range []string{
		"server:\n  unix_socket_mode: \"0999\"\n", // 9 is not an octal digit
		"server:\n  unix_socket_mode: \"abc\"\n",
		"server:\n  unix_socket_mode: \"17777\"\n", // setuid etc. is meaningless on a socket
	} {
		_, err := Load(writeConfig(t, body), CLI{Root: "/srv/mirror"})
		if err == nil {
			t.Fatalf("Load(%q) succeeded, want error", body)
		}
		if !strings.Contains(err.Error(), "server.unix_socket_mode") {
			t.Errorf("Load(%q) error = %q, want naming server.unix_socket_mode", body, err)
		}
	}
}

func TestLoadListenPrecedenceFlagOverConfigOverDefault(t *testing.T) {
	path := writeConfig(t, "server:\n  listen: unix:/from-config.sock\n")

	// Flag beats config.
	cfg, err := Load(path, CLI{Root: "/srv/mirror", Listen: "127.0.0.1:9090"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Listen != "127.0.0.1:9090" {
		t.Errorf("listen = %q, want the flag value", cfg.Server.Listen)
	}

	// Config beats default.
	cfg, err = Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Listen != "unix:/from-config.sock" {
		t.Errorf("listen = %q, want the file's value", cfg.Server.Listen)
	}

	// Neither: the built-in default.
	empty := writeConfig(t, "server:\n  root: /srv/mirror\n")
	cfg, err = Load(empty, CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Listen != DefaultListen {
		t.Errorf("listen = %q, want %q", cfg.Server.Listen, DefaultListen)
	}
}

func TestLoadRootFlagBeatsYAMLRoot(t *testing.T) {
	path := writeConfig(t, "server:\n  root: /from-config\n")

	cfg, err := Load(path, CLI{Root: "/from-flag"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Server.Root != "/from-flag" {
		t.Errorf("root = %q, want the flag value", cfg.Server.Root)
	}
}

func TestLoadHTTPSectionFromYAML(t *testing.T) {
	path := writeConfig(t, `
http:
  h2c: false
  read_timeout: 1m30s
  write_timeout: 0s
  idle_timeout: 5m
  max_header_bytes: 64KiB
  shutdown_timeout: 10s
`)

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	http := cfg.HTTP
	if http.H2C {
		t.Error("h2c = true, want the file's false")
	}
	if http.ReadTimeout != 90*time.Second {
		t.Errorf("read timeout = %v, want 1m30s", http.ReadTimeout)
	}
	if http.WriteTimeout != 0 {
		t.Errorf("write timeout = %v, want 0 (unlimited)", http.WriteTimeout)
	}
	if http.IdleTimeout != 5*time.Minute {
		t.Errorf("idle timeout = %v, want 5m", http.IdleTimeout)
	}
	if http.MaxHeaderBytes != 64<<10 {
		t.Errorf("max header bytes = %d, want 64KiB", http.MaxHeaderBytes)
	}
	if http.ShutdownTimeout != 10*time.Second {
		t.Errorf("shutdown timeout = %v, want 10s", http.ShutdownTimeout)
	}
}

func TestLoadHTTPSectionPartialFillsDefaults(t *testing.T) {
	path := writeConfig(t, "http:\n  max_header_bytes: 2048\n") // plain byte integer

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.MaxHeaderBytes != 2048 {
		t.Errorf("max header bytes = %d, want 2048", cfg.HTTP.MaxHeaderBytes)
	}
	if !cfg.HTTP.H2C {
		t.Error("h2c = false, want default true when the key is omitted")
	}
	if cfg.HTTP.ReadTimeout != DefaultReadTimeout {
		t.Errorf("read timeout = %v, want default %v", cfg.HTTP.ReadTimeout, DefaultReadTimeout)
	}
	if cfg.HTTP.ShutdownTimeout != DefaultShutdownTimeout {
		t.Errorf("shutdown timeout = %v, want default %v", cfg.HTTP.ShutdownTimeout, DefaultShutdownTimeout)
	}
}

func TestLoadLogSectionFromYAML(t *testing.T) {
	path := writeConfig(t, "log:\n  level: debug\n  format: console\n")

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Log.Level != "debug" {
		t.Errorf("level = %q, want debug", cfg.Log.Level)
	}
	if cfg.Log.Format != "console" {
		t.Errorf("format = %q, want console", cfg.Log.Format)
	}
}

func TestLoadLogLevelFlagBeatsYAML(t *testing.T) {
	path := writeConfig(t, "log:\n  level: warn\n")

	cfg, err := Load(path, CLI{Root: "/srv/mirror", LogLevel: "error"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Log.Level != "error" {
		t.Errorf("level = %q, want the flag value", cfg.Log.Level)
	}
}

func TestLoadInvalidLogValuesFailWithKeyNames(t *testing.T) {
	tests := []struct {
		body string
		want string
	}{
		{
			"log:\n  level: loud\n",
			`log.level: invalid log level "loud" (want debug, info, warn, or error)`,
		},
		{
			"log:\n  format: xml\n",
			`log.format: invalid log format "xml" (want json or console)`,
		},
	}
	for _, tt := range tests {
		_, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
		if err == nil {
			t.Fatalf("Load(%q) succeeded, want error", tt.body)
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Load(%q) error = %q, want containing %q", tt.body, err, tt.want)
		}
	}
}

func TestLoadInvalidLogLevelFlagFails(t *testing.T) {
	withDefaultPath(t, absentDefaultPath(t))

	_, err := Load("", CLI{Root: "/srv/mirror", LogLevel: "loud"})
	if err == nil {
		t.Fatal("Load with --log-level loud succeeded, want error")
	}
	if !strings.Contains(err.Error(), `invalid log level "loud"`) {
		t.Errorf("error = %q, want naming the flag's bad value", err)
	}
}

func TestLoadAcceptsUnshippedSections(t *testing.T) {
	// Every section of the planned schema loads together: autoindex is
	// typed since ticket 08, admin.listen since ticket 09, and the
	// sweep keys since ticket 10, while the cache and admin sections
	// keep tolerating keys owned by still later slices of their own,
	// so operator files keep working as each slice ships.
	path := writeConfig(t, `
server:
  root: /srv/mirror
http:
  read_timeout: 45s
cache:
  max_size: 40GiB
  shards: 64
  revalidate_ttl: 5s
  sync_fill_max: 8MiB
admin:
  listen: 0.0.0.0:9090
autoindex:
  mode: json
rules:
  - match: { path_suffix: .iso }
    cache: never
`)

	cfg, err := Load(path, CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HTTP.ReadTimeout != 45*time.Second {
		t.Errorf("read timeout = %v, want 45s from the shipped section", cfg.HTTP.ReadTimeout)
	}
	if cfg.Cache.MaxSize != 40<<30 {
		t.Errorf("cache max size = %d, want 40GiB", cfg.Cache.MaxSize)
	}
	if cfg.Cache.Shards != 64 {
		t.Errorf("cache shards = %d, want 64", cfg.Cache.Shards)
	}
	if cfg.Autoindex.Mode != domain.IndexJSON {
		t.Errorf("autoindex mode = %q, want json (typed since ticket 08)", cfg.Autoindex.Mode)
	}
	if cfg.Admin.Listen != "0.0.0.0:9090" {
		t.Errorf("admin listen = %q, want 0.0.0.0:9090 (typed since ticket 09)", cfg.Admin.Listen)
	}
}

func TestCacheSizeFlagBeatsYAMLKey(t *testing.T) {
	path := writeConfig(t, "cache:\n  max_size: 1GiB\n")

	cfg, err := Load(path, CLI{Root: "/srv/mirror", CacheSize: "2GiB"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.MaxSize != 2<<30 {
		t.Errorf("cache max size = %d, want the flag's 2GiB", cfg.Cache.MaxSize)
	}
}

func TestLoadCacheSection(t *testing.T) {
	// The cache-core slice (ticket 03) owns these three keys: they parse
	// with real semantics (defaults under them, honest errors against
	// them) instead of the earlier parsed-but-unconsumed plumbing.
	path := writeConfig(t, `
cache:
  max_size: 40GiB
  max_entry_size: 256MiB
  shards: 64
`)

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.MaxSize != 40<<30 {
		t.Errorf("cache max size = %d, want 40GiB", cfg.Cache.MaxSize)
	}
	if cfg.Cache.MaxEntrySize != 256<<20 {
		t.Errorf("cache max entry size = %d, want 256MiB", cfg.Cache.MaxEntrySize)
	}
	if cfg.Cache.Shards != 64 {
		t.Errorf("cache shards = %d, want 64", cfg.Cache.Shards)
	}
}

func TestEffectiveMaxEntryBytes(t *testing.T) {
	// Per-shard quota minus the fixed entry overhead; key bytes are a
	// caller-side deduction, so this is the upper bound.
	if got, want := EffectiveMaxEntryBytes(40<<30, 8), int64(5<<30-256); got != want {
		t.Errorf("EffectiveMaxEntryBytes(40GiB, 8) = %d, want %d", got, want)
	}
	if got, want := EffectiveMaxEntryBytes(40<<30, 32), int64(1280<<20-256); got != want {
		t.Errorf("EffectiveMaxEntryBytes(40GiB, 32) = %d, want %d", got, want)
	}
	if got := EffectiveMaxEntryBytes(1<<10, 32); got != 0 {
		t.Errorf("EffectiveMaxEntryBytes(tiny cap) = %d, want 0 (quota below overhead)", got)
	}
}

func TestLoadWarnsWhenMaxEntryExceedsPerShardLimit(t *testing.T) {
	path := writeConfig(t, `
cache:
  max_size: 40GiB
  shards: 8
  max_entry_size: 6GiB
`)

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one max_entry_size warning", cfg.Warnings)
	}
	w := cfg.Warnings[0]
	for _, want := range []string{
		"cache.max_entry_size",
		"effective per-shard object limit",
		"6442450944 bytes",
		"5368708864 bytes",
		"cache.max_size/cache.shards quota 5368709120 bytes",
		"entry overhead",
		"BYPASS",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("warning = %q, want containing %q", w, want)
		}
	}
}

func TestLoadNoCacheWarningWhenMaxEntryFitsPerShardLimit(t *testing.T) {
	// 40GiB/8 shards gives a 5GiB shard; 4GiB max entry fits even after
	// the 256-byte overhead with room for any real key.
	path := writeConfig(t, `
cache:
  max_size: 40GiB
  shards: 8
  max_entry_size: 4GiB
`)

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings = %v, want none when max_entry_size fits the shard quota", cfg.Warnings)
	}
}

func TestLoadWarnsAtPerShardBudgetBoundary(t *testing.T) {
	// 5GiB/1 shard quota is 5368709120 bytes; the fixed-overhead
	// ceiling is 5368708864. One byte above warns; the ceiling itself
	// does not (real key bytes still reduce it, as the warning says).
	for _, tt := range []struct {
		maxEntry string
		wantWarn bool
	}{
		{"5368708864", false},
		{"5368708865", true},
	} {
		path := writeConfig(t, "cache:\n  max_size: 5GiB\n  shards: 1\n  max_entry_size: "+tt.maxEntry+"\n")
		cfg, err := Load(path, CLI{Root: "/srv/mirror"})
		if err != nil {
			t.Fatalf("Load(max_entry=%s): %v", tt.maxEntry, err)
		}
		if got := len(cfg.Warnings) > 0; got != tt.wantWarn {
			t.Errorf("max_entry=%s warnings=%v, wantWarn=%v", tt.maxEntry, cfg.Warnings, tt.wantWarn)
		}
	}
}

func TestLoadCacheDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""), CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.MaxSize != 1<<30 {
		t.Errorf("cache max size = %d, want the 1GiB testing default", cfg.Cache.MaxSize)
	}
	if cfg.Cache.MaxEntrySize != 1<<30 {
		t.Errorf("cache max entry size = %d, want the 1GiB default", cfg.Cache.MaxEntrySize)
	}
	if cfg.Cache.MaxReservedRatio != 0 {
		t.Errorf("cache max reserved ratio = %g, want the 0 default (disabled)", cfg.Cache.MaxReservedRatio)
	}
	if cfg.Cache.SyncFillMax != 4<<20 {
		t.Errorf("cache sync fill max = %d, want the 4MiB default", cfg.Cache.SyncFillMax)
	}
	if cfg.Cache.Shards != 32 {
		t.Errorf("cache shards = %d, want 32", cfg.Cache.Shards)
	}
	if cfg.Cache.RevalidateTTL != 0 {
		t.Errorf("cache revalidate ttl = %v, want the 0s default (revalidate every hit)", cfg.Cache.RevalidateTTL)
	}
}

func TestExampleConfigDocumentsMaxReservedRatio(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("read config.example.yaml: %v", err)
	}
	text := string(data)
	for _, want := range []string{
		"max_reserved_ratio: 0",
		"0.25",
		"max_entry_size",
		"BYPASS",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("config.example.yaml missing %q", want)
		}
	}
}

func TestLoadCacheMaxReservedRatio(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		want float64
	}{
		{"explicit zero", "cache:\n  max_reserved_ratio: 0\n", 0},
		{"negative zero disabled", "cache:\n  max_reserved_ratio: -0.0\n", 0},
		{"production recommendation", "cache:\n  max_reserved_ratio: 0.25\n", 0.25},
		{"tiny positive accepted", "cache:\n  max_reserved_ratio: 0.0000001\n", 0.0000001},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Cache.MaxReservedRatio != tt.want {
				t.Errorf("cache.max_reserved_ratio = %g, want %g", cfg.Cache.MaxReservedRatio, tt.want)
			}
		})
	}
}

func TestLoadInvalidMaxReservedRatioFailsWithKeyName(t *testing.T) {
	for _, tt := range []struct {
		name string
		val  string
	}{
		{"negative", "-0.1"},
		{"one", "1"},
		{"above one", "1.5"},
		{"nan quoted", `"NaN"`},
		{"nan yaml", ".nan"},
		{"positive inf", ".inf"},
		{"negative inf", "-.inf"},
		{"quoted inf", `"+Inf"`},
		{"non-number", "quarter"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := "cache:\n  max_reserved_ratio: " + tt.val + "\n"
			_, err := Load(writeConfig(t, body), CLI{Root: "/srv/mirror"})
			if err == nil {
				t.Fatalf("Load(%q) succeeded, want error", body)
			}
			if !strings.Contains(err.Error(), "cache.max_reserved_ratio") {
				t.Errorf("error = %q, want naming cache.max_reserved_ratio", err)
			}
		})
	}
}

func TestLoadWarnsWhenReservationBudgetBelowMaxEntry(t *testing.T) {
	// 40GiB/8 shards = 5GiB quota; ratio 0.1 gives a 512MiB per-shard
	// reservation budget, far below the 4GiB max_entry_size + overhead.
	path := writeConfig(t, `
cache:
  max_size: 40GiB
  shards: 8
  max_entry_size: 4GiB
  max_reserved_ratio: 0.1
`)
	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one reservation-budget warning", cfg.Warnings)
	}
	w := cfg.Warnings[0]
	for _, want := range []string{
		"cache.max_reserved_ratio",
		"per-shard reservation budget",
		"536870912 bytes",
		"cache.max_entry_size",
		"entry overhead",
		"BYPASS",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("warning = %q, want containing %q", w, want)
		}
	}
}

func TestLoadNoReservationBudgetWarningWhenDisabledOrEnough(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
	}{
		{"disabled ratio", "cache:\n  max_size: 40GiB\n  shards: 8\n  max_entry_size: 4GiB\n  max_reserved_ratio: 0\n"},
		{"budget covers max entry", "cache:\n  max_size: 40GiB\n  shards: 8\n  max_entry_size: 1GiB\n  max_reserved_ratio: 0.25\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if len(cfg.Warnings) != 0 {
				t.Errorf("warnings = %v, want none", cfg.Warnings)
			}
		})
	}
}

func TestLoadEmitsBothCacheCouplingWarningsIndependently(t *testing.T) {
	// max_entry_size 6GiB exceeds the 5GiB shard quota (existing warning)
	// and ratio 0.25 gives only a 1.25GiB reservation budget (new warning):
	// both constraints bind, with distinct fixes, so both warn.
	path := writeConfig(t, `
cache:
  max_size: 40GiB
  shards: 8
  max_entry_size: 6GiB
  max_reserved_ratio: 0.25
`)
	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Warnings) != 2 {
		t.Fatalf("warnings = %v, want both max_entry_size and reservation-budget warnings", cfg.Warnings)
	}
	var sawEntry, sawBudget bool
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "cache.max_entry_size") && strings.Contains(w, "effective per-shard object limit") {
			sawEntry = true
		}
		if strings.Contains(w, "cache.max_reserved_ratio") && strings.Contains(w, "per-shard reservation budget") {
			sawBudget = true
		}
	}
	if !sawEntry || !sawBudget {
		t.Errorf("warnings = %v, want one of each kind", cfg.Warnings)
	}
}

func TestLoadCacheRevalidateTTL(t *testing.T) {
	// The freshness slice owns cache.revalidate_ttl: a typed duration
	// window, no longer a tolerated-but-ignored later-slice key.
	path := writeConfig(t, "cache:\n  revalidate_ttl: 5s\n")

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.RevalidateTTL != 5*time.Second {
		t.Errorf("cache revalidate ttl = %v, want the file's 5s", cfg.Cache.RevalidateTTL)
	}
}

func TestLoadCacheSweepKeys(t *testing.T) {
	// The self-audit slice (ticket 10) owns these three keys: the
	// reconcile drift cadence, the opt-in integrity mode, and the
	// (deliberately slower) checksum verification cadence. They were
	// previously tolerated into the cache section's forward-compat map,
	// parsed but ignored; now they parse with real semantics.
	path := writeConfig(t, `
cache:
  reconcile_interval: 30s
  integrity_check: true
  integrity_interval: 2m
`)

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.ReconcileInterval != 30*time.Second {
		t.Errorf("cache reconcile interval = %v, want the file's 30s", cfg.Cache.ReconcileInterval)
	}
	if !cfg.Cache.IntegrityCheck {
		t.Error("cache integrity check = false, want the file's true")
	}
	if cfg.Cache.IntegrityInterval != 2*time.Minute {
		t.Errorf("cache integrity interval = %v, want the file's 2m", cfg.Cache.IntegrityInterval)
	}
}

func TestLoadCacheSweepDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""), CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.ReconcileInterval != time.Minute {
		t.Errorf("cache reconcile interval = %v, want the 1m default", cfg.Cache.ReconcileInterval)
	}
	if cfg.Cache.IntegrityCheck {
		t.Error("cache integrity check = true, want the default off (opt-in)")
	}
	if cfg.Cache.IntegrityInterval != 10*time.Minute {
		t.Errorf("cache integrity interval = %v, want the 10m default (slower than the reconcile sweep)",
			cfg.Cache.IntegrityInterval)
	}
}

func TestLoadExplicitIntegrityCheckFalseIsHonored(t *testing.T) {
	// An explicit false is a value, not an absence: the key parses and
	// leaves the mode off (the same contract http.h2c has).
	path := writeConfig(t, "cache:\n  integrity_check: false\n")

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.IntegrityCheck {
		t.Error("cache integrity check = true, want the explicit false")
	}
}

func TestLoadInvalidSweepValuesFailWithKeyNames(t *testing.T) {
	for _, tt := range []struct{ name, body, wantIn string }{
		{"garbage reconcile interval", "cache:\n  reconcile_interval: nonsense\n", "cache.reconcile_interval"},
		{"negative reconcile interval", "cache:\n  reconcile_interval: -5s\n", "cache.reconcile_interval"},
		{"garbage integrity interval", "cache:\n  integrity_interval: whenever\n", "cache.integrity_interval"},
		{"negative integrity interval", "cache:\n  integrity_interval: -1m\n", "cache.integrity_interval"},
	} {
		_, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
		if err == nil {
			t.Fatalf("%s: Load succeeded, want error", tt.name)
		}
		if !strings.Contains(err.Error(), tt.wantIn) {
			t.Errorf("%s: error = %q, want mentioning %q", tt.name, err, tt.wantIn)
		}
	}
}

func TestLoadCacheRetentionKeys(t *testing.T) {
	// The retention slice (ticket 04) owns these four keys: they parse
	// with real semantics — defaults under them, honest errors against
	// them (ADR-0001, the spec's YAML prototype).
	path := writeConfig(t, `
cache:
  window_ratio: 0.02
  protected_ratio: 0.75
  sketch_width_bits: 20
  sketch_aging_adds: 123456
  admission_weight: bytes
`)

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.WindowRatio != 0.02 {
		t.Errorf("cache window ratio = %g, want 0.02", cfg.Cache.WindowRatio)
	}
	if cfg.Cache.ProtectedRatio != 0.75 {
		t.Errorf("cache protected ratio = %g, want 0.75", cfg.Cache.ProtectedRatio)
	}
	if cfg.Cache.SketchWidthBits != 20 {
		t.Errorf("cache sketch width bits = %d, want 20", cfg.Cache.SketchWidthBits)
	}
	if cfg.Cache.SketchAgingAdds != 123456 {
		t.Errorf("cache sketch aging adds = %d, want 123456", cfg.Cache.SketchAgingAdds)
	}
	if cfg.Cache.AdmissionWeight != domain.WeightBytes {
		t.Errorf("cache admission weight = %q, want %q", cfg.Cache.AdmissionWeight, domain.WeightBytes)
	}
}

func TestLoadCacheRetentionDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""), CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.WindowRatio != 0.01 {
		t.Errorf("cache window ratio = %g, want the 0.01 default", cfg.Cache.WindowRatio)
	}
	if cfg.Cache.ProtectedRatio != 0.80 {
		t.Errorf("cache protected ratio = %g, want the 0.80 default", cfg.Cache.ProtectedRatio)
	}
	if cfg.Cache.SketchWidthBits != 23 {
		t.Errorf("cache sketch width bits = %d, want the 23 default", cfg.Cache.SketchWidthBits)
	}
	if cfg.Cache.SketchAgingAdds != 1048576 {
		t.Errorf("cache sketch aging adds = %d, want the 1048576 default", cfg.Cache.SketchAgingAdds)
	}
	if cfg.Cache.AdmissionWeight != domain.WeightBytes {
		t.Errorf("cache admission weight = %q, want the %q default", cfg.Cache.AdmissionWeight, domain.WeightBytes)
	}
}

func TestLoadCacheSyncFillMax(t *testing.T) {
	// Ticket 06 owns the sync-fill cutoff: misses at or below it fill
	// synchronously; larger misses stream immediately while one
	// background loader fills the entry.
	path := writeConfig(t, "cache:\n  sync_fill_max: 64KiB\n")

	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.SyncFillMax != 64<<10 {
		t.Errorf("cache sync fill max = %d, want the file's 64KiB", cfg.Cache.SyncFillMax)
	}

	// Zero and negative values would silently push every miss into
	// the async path; fail fast like the other cache sizes do.
	for _, tt := range []struct {
		body string
		want string
	}{
		{"cache:\n  sync_fill_max: 0\n", `cache.sync_fill_max: must be positive (got "0")`},
		{"cache:\n  sync_fill_max: bogus\n", `cache.sync_fill_max: invalid size "bogus"`},
	} {
		_, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
		if err == nil {
			t.Fatalf("Load(%q) succeeded, want error", tt.body)
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Load(%q) error = %q, want containing %q", tt.body, err, tt.want)
		}
	}
}

func TestLoadInvalidCacheValuesFailWithKeyNames(t *testing.T) {
	tests := []struct {
		body string
		want string
	}{
		{
			"cache:\n  max_entry_size: bogus\n",
			`cache.max_entry_size: invalid size "bogus"`,
		},
		{
			// A zero cap or cutoff can never hold an entry; fail fast
			// instead of silently serving an all-BYPASS service.
			"cache:\n  max_size: 0\n",
			`cache.max_size: must be positive (got "0")`,
		},
		{
			"cache:\n  max_entry_size: 0\n",
			`cache.max_entry_size: must be positive (got "0")`,
		},
		{
			"cache:\n  shards: many\n",
			`cache.shards: invalid shard count "many"`,
		},
		{
			"cache:\n  shards: 0\n",
			"cache.shards: invalid shard count \"0\"",
		},
		{
			"cache:\n  shards: 4097\n",
			"cache.shards: invalid shard count \"4097\"",
		},
		{
			// A window of nothing absorbs no bursts; a window of
			// everything is a plain LRU — neither is W-TinyLFU.
			"cache:\n  window_ratio: 0\n",
			`cache.window_ratio: invalid ratio "0"`,
		},
		{
			"cache:\n  window_ratio: 1\n",
			`cache.window_ratio: invalid ratio "1"`,
		},
		{
			"cache:\n  window_ratio: plenty\n",
			`cache.window_ratio: invalid ratio "plenty"`,
		},
		{
			"cache:\n  protected_ratio: -0.5\n",
			`cache.protected_ratio: invalid ratio "-0.5"`,
		},
		{
			"cache:\n  protected_ratio: 1.5\n",
			`cache.protected_ratio: invalid ratio "1.5"`,
		},
		{
			"cache:\n  sketch_width_bits: 3\n",
			`cache.sketch_width_bits: invalid width "3"`,
		},
		{
			"cache:\n  sketch_width_bits: 31\n",
			`cache.sketch_width_bits: invalid width "31"`,
		},
		{
			"cache:\n  sketch_aging_adds: -1\n",
			`cache.sketch_aging_adds: invalid threshold "-1"`,
		},
		{
			"cache:\n  sketch_aging_adds: lots\n",
			`cache.sketch_aging_adds: invalid threshold "lots"`,
		},
		{
			"cache:\n  admission_weight: tonnes\n",
			`cache.admission_weight: invalid weight "tonnes"`,
		},
		{
			"cache:\n  revalidate_ttl: soon\n",
			"cache.revalidate_ttl: invalid duration \"soon\"",
		},
		{
			// A negative window would never expire; fail fast like the
			// other duration keys.
			"cache:\n  revalidate_ttl: -1s\n",
			"cache.revalidate_ttl: must not be negative (got \"-1s\")",
		},
	}
	for _, tt := range tests {
		_, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
		if err == nil {
			t.Fatalf("Load(%q) succeeded, want error", tt.body)
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Load(%q) error = %q, want containing %q", tt.body, err, tt.want)
		}
	}
}

func TestCacheSizeFlagRejectsZero(t *testing.T) {
	_, err := Load("", CLI{Root: "/srv/mirror", CacheSize: "0"})
	if err == nil {
		t.Fatal("Load with --cache-size 0 succeeded, want error")
	}
	if !strings.Contains(err.Error(), "--cache-size: must be positive") {
		t.Errorf("error = %q, want naming --cache-size", err)
	}
}

func TestCacheSizePlumbingRejectsBadValues(t *testing.T) {
	// The flag and the YAML key carry real semantics since ticket 03 —
	// and parsing stays honest.
	_, err := Load(writeConfig(t, "cache:\n  max_size: bogus\n"), CLI{Root: "/srv/mirror"})
	if err == nil {
		t.Fatal("Load with cache.max_size: bogus succeeded, want error")
	}
	if !strings.Contains(err.Error(), `cache.max_size: invalid size "bogus"`) {
		t.Errorf("error = %q, want naming cache.max_size", err)
	}

	_, err = Load("", CLI{Root: "/srv/mirror", CacheSize: "9GB"})
	if err == nil {
		t.Fatal("Load with --cache-size 9GB succeeded, want error")
	}
	if !strings.Contains(err.Error(), `--cache-size: invalid size "9GB"`) {
		t.Errorf("error = %q, want naming --cache-size", err)
	}
}

func TestLoadNullUnshippedSectionsStillLoad(t *testing.T) {
	// A section key left empty is legal YAML; every typed section must
	// tolerate the empty or null form of its key.
	for _, body := range []string{
		"cache:\n",
		"cache: ~\n",
		"admin:\n",
		"autoindex: ~\n",
	} {
		if _, err := Load(writeConfig(t, body), CLI{Root: "/srv/mirror"}); err != nil {
			t.Errorf("Load(%q): %v, want success", body, err)
		}
	}
}

func TestLoadUnknownKeysInShippedSectionsFail(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			"typo in server",
			"server:\n  lisen: 127.0.0.1:8080\n",
			"field lisen not found",
		},
		{
			"typo in http",
			"http:\n  read_timout: 30s\n",
			"field read_timout not found",
		},
		{
			"unknown top-level section",
			"netwerk:\n  listen: x\n",
			"field netwerk not found",
		},
	}
	for _, tt := range tests {
		_, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
		if err == nil {
			t.Fatalf("%s: Load succeeded, want error", tt.name)
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %q, want containing %q", tt.name, err, tt.want)
		}
	}
}

func TestLoadYAMLSyntaxErrorNamesTheFile(t *testing.T) {
	path := writeConfig(t, "server:\n  listen [broken\n")

	_, err := Load(path, CLI{Root: "/srv/mirror"})
	if err == nil {
		t.Fatal("Load with broken YAML succeeded, want error")
	}
	for _, want := range []string{"config file", path} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want mentioning %q", err, want)
		}
	}
}

func TestLoadEmptyConfigFileUsesDefaults(t *testing.T) {
	for _, tt := range []struct{ name, body string }{
		{"empty", ""},
		{"comments", "# nothing configured\n# yet\n"},
	} {
		cfg, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
		if err != nil {
			t.Fatalf("%s: Load: %v", tt.name, err)
		}
		if cfg.Server.Listen != DefaultListen {
			t.Errorf("%s: listen = %q, want default", tt.name, cfg.Server.Listen)
		}
		if cfg.HTTP.ReadTimeout != DefaultReadTimeout {
			t.Errorf("%s: read timeout = %v, want default", tt.name, cfg.HTTP.ReadTimeout)
		}
	}
}

func TestLoadRejectsMultiDocumentFile(t *testing.T) {
	path := writeConfig(t, "server:\n  root: /one\n---\nserver:\n  root: /two\n")

	_, err := Load(path, CLI{})
	if err == nil {
		t.Fatal("Load of a two-document file succeeded, want error")
	}
	if !strings.Contains(err.Error(), "more than one YAML document") {
		t.Errorf("error = %q, want the multi-document complaint", err)
	}
}

func TestLoadMalformedHTTPValuesFailWithKeyNames(t *testing.T) {
	tests := []struct {
		body string
		want string
	}{
		{
			"http:\n  read_timeout: x\n",
			`http.read_timeout: invalid duration "x"`,
		},
		{
			"http:\n  read_timeout: 30\n", // bare integers are not Go durations
			`http.read_timeout: invalid duration "30"`,
		},
		{
			"http:\n  write_timeout: -1s\n",
			"http.write_timeout: must not be negative",
		},
		{
			"http:\n  max_header_bytes: 16XiB\n",
			`http.max_header_bytes: invalid size "16XiB"`,
		},
		{
			"http:\n  max_header_bytes: -2048\n",
			`http.max_header_bytes: invalid size "-2048"`,
		},
		{
			"http:\n  idle_timeout: sometime\n",
			`http.idle_timeout: invalid duration "sometime"`,
		},
		{
			// Wrong node kinds are rejected by the YAML layer with the
			// offending line (the unmarshaler only sees the value, not the
			// key); the parse pass owns key-named messages.
			"http:\n  shutdown_timeout: [1, 2]\n",
			"line 2: want a scalar value, got a sequence",
		},
		{
			"http:\n  h2c: maybe\n",
			"line 2: cannot construct !!str `maybe` into bool",
		},
	}
	for _, tt := range tests {
		_, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
		if err == nil {
			t.Fatalf("Load(%q) succeeded, want error", tt.body)
		}
		if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("Load(%q) error = %q, want containing %q", tt.body, err, tt.want)
		}
	}
}

func TestParseSize(t *testing.T) {
	const gib = 1 << 30
	tests := []struct {
		in      string
		want    int64
		wantErr string
	}{
		// Spec forms: binary (IEC) units.
		{in: "40GiB", want: 40 * gib},
		{in: "1GiB", want: 1 * gib},
		{in: "4MiB", want: 4 << 20},
		{in: "16KiB", want: 16 << 10},
		{in: "1TiB", want: 1 << 40},
		// Plain byte integers are accepted too.
		{in: "16384", want: 16384},
		{in: "0", want: 0},
		// Units are case-insensitive; a bare B and inner spaces are allowed.
		{in: "16kib", want: 16 << 10},
		{in: "40B", want: 40},
		{in: "16 KiB", want: 16 << 10},

		{in: "", wantErr: `invalid size ""`},
		{in: "40GB", wantErr: `invalid size "40GB"`}, // decimal units rejected
		{in: "GiB", wantErr: `invalid size "GiB"`},
		{in: "40XiB", wantErr: `invalid size "40XiB"`},
		{in: "-16KiB", wantErr: `invalid size "-16KiB"`},
		{in: "1.5GiB", wantErr: `invalid size "1.5GiB"`}, // integer mantissa only
		{in: "999999999PiB", wantErr: "overflows"},       // cannot overflow silently
	}
	for _, tt := range tests {
		got, err := ParseSize(tt.in)
		if tt.wantErr != "" {
			if err == nil {
				t.Errorf("ParseSize(%q) = %d, want error", tt.in, got)
			} else if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("ParseSize(%q) error = %q, want containing %q", tt.in, err, tt.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseSize(%q): %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("ParseSize(%q) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestLoadRulesSection(t *testing.T) {
	// The rules slice (ticket 07, ADR-0003) is typed: every matcher
	// kind, the three aspects, and config order preserved.
	path := writeConfig(t, `
server:
  root: /srv/mirror
rules:
  - match: { path_exact: /repo/neverchanges.tar.gz }
    cache: always
    revalidate: never
  - match: { path_prefix: /debian/dists/, path_type: file }
    revalidate: 5s
  - match: { path_suffix: .iso }
    cache: never
  - match: { path_regex: '^/pool/.*\.ddeb$' }
    cache: never
  - match: { path_glob: '/debian/pool/main/*' }
    fill: sync
  - match: { path_prefix: /debian/, path_type: dir }
    revalidate: never
  - match: { path_prefix: /debian/pool/, size_above: 2GiB }
    cache: never
  - match: { size_below: 64KiB, path_type: any }
    cache: always
    revalidate: never
    fill: sync
`)

	cfg, err := Load(path, CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []domain.Rule{
		{
			Match: domain.MatchSpec{PathExact: "/repo/neverchanges.tar.gz"},
			Aspects: domain.Aspects{
				Cache:      domain.CacheAlways,
				Revalidate: domain.RevalidateOverride{Set: true, Never: true},
			},
		},
		{
			Match: domain.MatchSpec{PathPrefix: "/debian/dists/", PathType: domain.PathTypeFile},
			Aspects: domain.Aspects{
				Revalidate: domain.RevalidateOverride{Set: true, Window: 5 * time.Second},
			},
		},
		{
			Match:   domain.MatchSpec{PathSuffix: ".iso"},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		},
		{
			Match:   domain.MatchSpec{PathRegex: `^/pool/.*\.ddeb$`},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		},
		{
			Match:   domain.MatchSpec{PathGlob: "/debian/pool/main/*"},
			Aspects: domain.Aspects{Fill: domain.FillSync},
		},
		{
			Match: domain.MatchSpec{PathPrefix: "/debian/", PathType: domain.PathTypeDir},
			Aspects: domain.Aspects{
				Revalidate: domain.RevalidateOverride{Set: true, Never: true},
			},
		},
		{
			Match: domain.MatchSpec{PathPrefix: "/debian/pool/", SizeAbove: func() *int64 {
				n := int64(2 << 30)
				return &n
			}()},
			Aspects: domain.Aspects{Cache: domain.CacheNever},
		},
		{
			Match: domain.MatchSpec{SizeBelow: func() *int64 {
				n := int64(64 << 10)
				return &n
			}(), PathType: domain.PathTypeAny},
			Aspects: domain.Aspects{
				Cache:      domain.CacheAlways,
				Revalidate: domain.RevalidateOverride{Set: true, Never: true},
				Fill:       domain.FillSync,
			},
		},
	}
	if len(cfg.Rules) != len(want) {
		t.Fatalf("rules loaded = %d, want %d", len(cfg.Rules), len(want))
	}
	for i := range want {
		got := cfg.Rules[i]
		w := want[i]
		// Size bounds are pointers; compare them by value.
		if got.Match.SizeAbove == nil || w.Match.SizeAbove == nil {
			if (got.Match.SizeAbove == nil) != (w.Match.SizeAbove == nil) {
				t.Errorf("rule %d size_above = %v, want %v", i, got.Match.SizeAbove, w.Match.SizeAbove)
			}
		} else if *got.Match.SizeAbove != *w.Match.SizeAbove {
			t.Errorf("rule %d size_above = %d, want %d", i, *got.Match.SizeAbove, *w.Match.SizeAbove)
		}
		if got.Match.SizeBelow == nil || w.Match.SizeBelow == nil {
			if (got.Match.SizeBelow == nil) != (w.Match.SizeBelow == nil) {
				t.Errorf("rule %d size_below = %v, want %v", i, got.Match.SizeBelow, w.Match.SizeBelow)
			}
		} else if *got.Match.SizeBelow != *w.Match.SizeBelow {
			t.Errorf("rule %d size_below = %d, want %d", i, *got.Match.SizeBelow, *w.Match.SizeBelow)
		}
		got.Match.SizeAbove, got.Match.SizeBelow = nil, nil
		w.Match.SizeAbove, w.Match.SizeBelow = nil, nil
		if got != w {
			t.Errorf("rule %d = %+v, want %+v", i, got, w)
		}
	}
}

func TestLoadRulesAbsentNullAndEmpty(t *testing.T) {
	// An absent, null, or empty rules list is legal and yields no
	// rules: the global policy everywhere.
	for _, body := range []string{
		"",
		"server:\n  root: /srv/mirror\n",
		"rules:\n",
		"rules: ~\n",
		"rules: []\n",
	} {
		cfg, err := Load(writeConfig(t, body), CLI{Root: "/srv/mirror"})
		if err != nil {
			t.Errorf("Load(%q): %v, want success", body, err)
			continue
		}
		if len(cfg.Rules) != 0 {
			t.Errorf("Load(%q): rules = %d, want none", body, len(cfg.Rules))
		}
	}
}

func TestLoadRulesValidationFailsFast(t *testing.T) {
	// User story 17: invalid rules abort startup with a clear,
	// key-named error — never silently deploying as "no rules
	// matched". Every malformed value names its rule and key.
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			"unknown cache value",
			"rules:\n  - match: { path_suffix: .iso }\n    cache: sometimes\n",
			`rules[0].cache: invalid value "sometimes" (want always or never)`,
		},
		{
			"unknown fill value",
			"rules:\n  - match: { path_suffix: .iso }\n    fill: fast\n",
			`rules[0].fill: invalid value "fast" (want sync or async)`,
		},
		{
			"bad revalidate duration",
			"rules:\n  - match: { path_suffix: .iso }\n    revalidate: 5x\n",
			`rules[0].revalidate: invalid value "5x"`,
		},
		{
			"negative revalidate duration",
			"rules:\n  - match: { path_suffix: .iso }\n    revalidate: -5s\n",
			`rules[0].revalidate: invalid value "-5s"`,
		},
		{
			"unknown path_type",
			"rules:\n  - match: { path_type: symlink }\n",
			`rules[0].match.path_type: invalid value "symlink"`,
		},
		{
			"bad size bound",
			"rules:\n  - match: { size_above: bogus }\n",
			`rules[0].match.size_above: invalid size "bogus"`,
		},
		{
			"invalid regex",
			"rules:\n  - match: { path_regex: '^/pool/([a-' }\n",
			`rules[0].match.path_regex: invalid pattern`,
		},
		{
			"invalid glob",
			"rules:\n  - match: { path_glob: '/debian/[a-' }\n",
			`rules[0].match.path_glob: invalid pattern`,
		},
		{
			"no conditions",
			"rules:\n  - cache: never\n",
			`rules[0].match: no conditions given`,
		},
		{
			"empty match block",
			"rules:\n  - match: {}\n    cache: never\n",
			`rules[0].match: no conditions given`,
		},
		{
			"error names the second rule",
			"rules:\n  - match: { path_suffix: .iso }\n  - match: { path_regex: '(' }\n",
			"rules[1].match.path_regex",
		},
		{
			"typo in a matcher key",
			"rules:\n  - match: { path_exatc: /x }\n",
			"field path_exatc not found",
		},
		{
			"unknown aspect key",
			"rules:\n  - match: { path_suffix: .iso }\n    cach: never\n",
			"field cach not found",
		},
		{
			"rules not a sequence",
			"rules:\n  path_suffix: .iso\n",
			"rules",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.body), CLI{Root: "/srv/mirror"})
			if err == nil {
				t.Fatalf("Load succeeded, want error containing %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want containing %q", err, tt.want)
			}
		})
	}
}

// TestLoadAdminSection types the admin listener address (ticket 09):
// admin.listen hosts /healthz, /metrics, and /api/* on a second
// listener; omitting the key disables that listener entirely.
func TestLoadAdminSection(t *testing.T) {
	path := writeConfig(t, `
server:
  root: /srv/mirror
admin:
  listen: 127.0.0.1:9090
`)
	cfg, err := Load(path, CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Admin.Listen != "127.0.0.1:9090" {
		t.Errorf("admin listen = %q, want 127.0.0.1:9090", cfg.Admin.Listen)
	}
}

// TestLoadAdminOmittedDisablesListener pins the disable behavior: no
// admin.listen key means no admin listener — the effective address is
// empty, and the runtime skips building the second server.
func TestLoadAdminOmittedDisablesListener(t *testing.T) {
	for _, body := range []string{
		"server:\n  root: /srv/mirror\n",
		"server:\n  root: /srv/mirror\nadmin:\n",
		"server:\n  root: /srv/mirror\nadmin: ~\n",
	} {
		cfg, err := Load(writeConfig(t, body), CLI{})
		if err != nil {
			t.Fatalf("Load(%q): %v, want success", body, err)
		}
		if cfg.Admin.Listen != "" {
			t.Errorf("Load(%q): admin listen = %q, want empty (listener disabled)", body, cfg.Admin.Listen)
		}
	}
}

// TestLoadAdminAddressIsValidated fail-fasts on a malformed address at
// config time, naming the key.
func TestLoadAdminAddressIsValidated(t *testing.T) {
	path := writeConfig(t, `
server:
  root: /srv/mirror
admin:
  listen: "not an address"
`)
	_, err := Load(path, CLI{})
	if err == nil {
		t.Fatal("Load succeeded, want failure on the malformed admin.listen")
	}
	if !strings.Contains(err.Error(), "admin.listen") {
		t.Errorf("error = %q, want naming admin.listen", err)
	}
}

// TestLoadAdminUnixSocketAddressAccepted: the admin listener may also be
// a Unix socket, same convention as server.listen.
func TestLoadAdminUnixSocketAddressAccepted(t *testing.T) {
	path := writeConfig(t, `
server:
  root: /srv/mirror
admin:
  listen: unix:/run/cached/admin.sock
`)
	cfg, err := Load(path, CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Admin.Listen != "unix:/run/cached/admin.sock" {
		t.Errorf("admin listen = %q, want the unix: form accepted", cfg.Admin.Listen)
	}
}

// TestLoadAdminUnknownKeysTolerated keeps the forward-compat contract
// (ticket 02): keys inside admin owned by later slices load today and
// stay inert until those slices type them.
func TestLoadAdminUnknownKeysTolerated(t *testing.T) {
	path := writeConfig(t, `
server:
  root: /srv/mirror
admin:
  listen: 127.0.0.1:9090
  some_future_key: value
`)
	cfg, err := Load(path, CLI{})
	if err != nil {
		t.Fatalf("Load: %v, want the unknown admin key tolerated", err)
	}
	if cfg.Admin.Listen != "127.0.0.1:9090" {
		t.Errorf("admin listen = %q, want 127.0.0.1:9090", cfg.Admin.Listen)
	}
}

// TestLoadAllowedPrefixes parses the allowed symlink-target prefix list,
// cleaning each absolute path.
func TestLoadAllowedPrefixes(t *testing.T) {
	path := writeConfig(t, `
server:
  root: /data/mirrors
  allowed_prefixes:
    - /spool0/
    - /mnt/spool1/../spool1
`)
	cfg, err := Load(path, CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"/spool0", "/mnt/spool1"}
	if !reflect.DeepEqual(cfg.Server.AllowedPrefixes, want) {
		t.Errorf("allowed_prefixes = %v, want %v", cfg.Server.AllowedPrefixes, want)
	}
}

// TestLoadAllowedPrefixesValidation fail-fasts on empty or relative
// prefixes with the offending key named.
func TestLoadAllowedPrefixesValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		want string
	}{
		{"empty", "server:\n  root: /data/mirrors\n  allowed_prefixes: [\"\"]\n", "server.allowed_prefixes[0]: must not be empty"},
		{"relative", "server:\n  root: /data/mirrors\n  allowed_prefixes:\n    - /spool0\n    - spool1\n", `server.allowed_prefixes[1]: must be an absolute path`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.body), CLI{})
			if err == nil {
				t.Fatal("Load succeeded, want validation error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want mentioning %q", err, tt.want)
			}
		})
	}
}

// TestLoadMinAccessesAndAccessWindow parses the fixed-window gate knobs
// and keeps both values visible in the effective config.
func TestLoadMinAccessesAndAccessWindow(t *testing.T) {
	path := writeConfig(t, `
server:
  root: /srv/mirror
cache:
  min_accesses: 2
  access_window: 30s
`)
	cfg, err := Load(path, CLI{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.MinAccesses != 2 {
		t.Errorf("min_accesses = %d, want 2", cfg.Cache.MinAccesses)
	}
	if cfg.Cache.AccessWindow != 30*time.Second {
		t.Errorf("access_window = %v, want 30s", cfg.Cache.AccessWindow)
	}
}

// TestLoadMinAccessesAndAccessWindowDisabledBoundaries: 0 and 1 disable
// the gate, 15 is the highest valid threshold, and a disabled gate may
// leave access_window at zero explicitly.
func TestLoadMinAccessesAndAccessWindowDisabledBoundaries(t *testing.T) {
	for _, body := range []string{
		"cache:\n  min_accesses: 0\n  access_window: 0s\n",
		"cache:\n  min_accesses: 1\n  access_window: 0s\n",
		"cache:\n  min_accesses: 15\n  access_window: 1ms\n",
	} {
		cfg, err := Load(writeConfig(t, "server:\n  root: /srv/mirror\n"+body), CLI{})
		if err != nil {
			t.Fatalf("Load(%q): %v, want success", body, err)
		}
		if cfg.Cache.MinAccesses < 0 || cfg.Cache.MinAccesses > 15 {
			t.Errorf("Load(%q): min_accesses = %d, want 0..15", body, cfg.Cache.MinAccesses)
		}
		if cfg.Cache.AccessWindow <= 0 {
			t.Errorf("Load(%q): access_window = %v, want the positive effective default", body, cfg.Cache.AccessWindow)
		}
	}
}

// TestLoadMinAccessesAndAccessWindowValidation: malformed or
// out-of-range values fail with the offending key named.
func TestLoadMinAccessesAndAccessWindowValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		want string
	}{
		{"negative min_accesses", "cache:\n  min_accesses: -1\n", "cache.min_accesses"},
		{"min_accesses above 15", "cache:\n  min_accesses: 16\n", "cache.min_accesses"},
		{"non-integer min_accesses", "cache:\n  min_accesses: 2.5\n", "cache.min_accesses"},
		{"garbage min_accesses", "cache:\n  min_accesses: many\n", "cache.min_accesses"},
		{"garbage access_window", "cache:\n  access_window: soon\n", "cache.access_window"},
		{"negative access_window", "cache:\n  access_window: -1s\n", "cache.access_window"},
		{"zero access_window enabled", "cache:\n  min_accesses: 2\n  access_window: 0s\n", "cache.access_window"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, "server:\n  root: /srv/mirror\n"+tt.body), CLI{})
			if err == nil {
				t.Fatal("Load succeeded, want validation error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want naming %q", err, tt.want)
			}
		})
	}
}

func TestLoadEntryListAndDiskReadSettings(t *testing.T) {
	path := writeConfig(t, `
cache:
  max_size: 40GiB
  entry_list_path: "  /var/lib/cached/entries.jsonl  "
  entry_list_interval: 30s
  max_disk_read_bytes_per_sec: 8MiB
`)
	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := cfg.Cache.EntryListPath, "/var/lib/cached/entries.jsonl"; got != want {
		t.Errorf("entry_list_path = %q, want trimmed %q", got, want)
	}
	if got, want := cfg.Cache.EntryListInterval, 30*time.Second; got != want {
		t.Errorf("entry_list_interval = %v, want %v", got, want)
	}
	if got, want := cfg.Cache.MaxDiskReadBytesPerSec, int64(8<<20); got != want {
		t.Errorf("max_disk_read_bytes_per_sec = %d, want %d", got, want)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings = %v, want none when entry_list_path is set", cfg.Warnings)
	}
}

func TestLoadMaxDiskReadRateZeroDisablesLimit(t *testing.T) {
	path := writeConfig(t, "cache:\n  max_disk_read_bytes_per_sec: 0\n")
	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.MaxDiskReadBytesPerSec != 0 {
		t.Errorf("max_disk_read_bytes_per_sec = %d, want 0 (limit disabled)", cfg.Cache.MaxDiskReadBytesPerSec)
	}
}

func TestLoadRetiredPrefillRateKeyRejected(t *testing.T) {
	for _, body := range []string{
		"cache:\n  prefill_bytes_per_sec: 64MiB\n",
		"cache:\n  prefill_bytes_per_sec: 0\n",
	} {
		_, err := Load(writeConfig(t, body), CLI{Root: "/srv/mirror"})
		if err == nil {
			t.Fatal("Load succeeded, want retired-key error")
		}
		for _, want := range []string{"cache.prefill_bytes_per_sec", "cache.max_disk_read_bytes_per_sec"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want mentioning %q", err, want)
			}
		}
	}
}

func TestLoadEntryListIntervalWarningWhenPathEmpty(t *testing.T) {
	path := writeConfig(t, "cache:\n  max_size: 40GiB\n  entry_list_interval: 15s\n")
	cfg, err := Load(path, CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.EntryListInterval != 15*time.Second {
		t.Errorf("entry_list_interval = %v, want 15s", cfg.Cache.EntryListInterval)
	}
	if cfg.Cache.EntryListPath != "" {
		t.Errorf("entry_list_path = %q, want empty default", cfg.Cache.EntryListPath)
	}
	if len(cfg.Warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one entry_list_interval coupling warning", cfg.Warnings)
	}
	w := cfg.Warnings[0]
	for _, want := range []string{"cache.entry_list_interval", "cache.entry_list_path", "no effect"} {
		if !strings.Contains(w, want) {
			t.Errorf("warning = %q, want mentioning %q", w, want)
		}
	}
}

func TestLoadEntryListValidationErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		yaml string
		key  string
	}{
		{"negative interval", "cache:\n  entry_list_interval: -1s\n", "cache.entry_list_interval"},
		{"garbage interval", "cache:\n  entry_list_interval: often\n", "cache.entry_list_interval"},
		{"negative max disk read rate", "cache:\n  max_disk_read_bytes_per_sec: -1\n", "cache.max_disk_read_bytes_per_sec"},
		{"garbage max disk read rate", "cache:\n  max_disk_read_bytes_per_sec: fast\n", "cache.max_disk_read_bytes_per_sec"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.yaml), CLI{Root: "/srv/mirror"})
			if err == nil {
				t.Fatal("Load succeeded, want error")
			}
			if !strings.Contains(err.Error(), tt.key) {
				t.Errorf("error = %q, want naming %q", err, tt.key)
			}
		})
	}
}
