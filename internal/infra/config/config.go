// Package config loads the service configuration: a YAML file selected by
// --config, overridden by CLI flags, on top of built-in defaults. Values
// that can be written humanly (byte sizes like "40GiB", durations like
// "30s", file modes like "0660") are parsed with clear, key-named errors
// so a malformed file aborts startup instead of silently deploying.
//
// The cache section is typed by the cache-core slice (ticket 03); keys
// inside it that belong to later cache slices are captured and ignored
// until those slices ship (the sweep keys were typed by ticket 10), and
// the admin section holds the same contract for its future keys. Every
// planned section — server, http, log, cache, autoindex, admin, rules —
// is typed; unknown keys outside those forward-compat maps abort startup
// with the offending key named.
package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/ht4w5/cached/internal/domain"
	"github.com/ht4w5/cached/internal/infra/memorycache"
	"github.com/ht4w5/cached/internal/infra/rules"
)

// DefaultPath is the config file probed when -c/--config is not given.
// It is relative to the process working directory. When it is absent the
// service runs from flags and defaults, silently.
var DefaultPath = "./config.yaml"

// Built-in defaults, mirroring the spec's YAML prototype. Flags override
// them, the config file overrides them, nothing else does.
const (
	DefaultListen          = "127.0.0.1:8080"
	DefaultUnixSocketMode  = 0o660
	DefaultH2C             = true
	DefaultReadTimeout     = 30 * time.Second
	DefaultWriteTimeout    = 0 // unlimited: large slow downloads must not be cut
	DefaultIdleTimeout     = 120 * time.Second
	DefaultMaxHeaderBytes  = 16 << 10
	DefaultShutdownTimeout = 30 * time.Second
	DefaultLogLevel        = "info"
	DefaultLogFormat       = "json"

	// DefaultCacheMaxSize is the hard-cap default: 1GiB keeps the
	// testing footprint small; production raises it (quota 32–48GiB).
	DefaultCacheMaxSize = 1 << 30
	// DefaultCacheMaxEntrySize is the admission-cutoff default. It is
	// only effective where it fits a shard (see the warning on
	// cache.max_entry_size versus the per-shard quota).
	DefaultCacheMaxEntrySize = 1 << 30
	// DefaultCacheSyncFillMax is the sync-fill cutoff default: misses at
	// or below it fill synchronously; larger ones stream immediately
	// (BYPASS) while one background loader fills the entry.
	DefaultCacheSyncFillMax = 4 << 20
	// DefaultCacheMinAccesses is the fixed-window minimum-access gate
	// default: 0 disables it (0 or 1 disabled, 2..15 enabled).
	DefaultCacheMinAccesses = memorycache.DefaultMinAccesses
	// DefaultCacheMaxReservedRatio is the reservation-budget safety net
	// default: 0 disables it, preserving the historical behavior where
	// in-flight fills can reserve the whole shard quota and evict
	// committed entries. A value in (0, 1) caps each shard's in-flight
	// reservations at floor(quota * ratio).
	DefaultCacheMaxReservedRatio = memorycache.DefaultMaxReservedRatio
	// DefaultCacheAccessWindow is the gate's tumbling-window length
	// default; windows align to multiples since the Unix epoch.
	DefaultCacheAccessWindow time.Duration = memorycache.DefaultAccessWindow
	// DefaultCacheShards partitions the cache; per-shard quota =
	// cap/shards. That quota bounds the largest object any shard can
	// hold, and path-hash skew can strand at most one such quota.
	DefaultCacheShards = 32

	// DefaultCacheRevalidateTTL is the freshness-window default: zero
	// means every hit revalidates against the origin (a cheap stat);
	// a positive window batches the stats for very high QPS at the cost
	// of bounded staleness (the freshness slice, ticket 05).
	DefaultCacheRevalidateTTL time.Duration = 0

	// DefaultCacheReconcileInterval is the accounting-drift sweep's
	// cadence (ticket 10): the reconcile sweep recomputes each shard's
	// stored bytes against the accounting counters. An explicit zero in
	// the file disables the sweep.
	DefaultCacheReconcileInterval = time.Minute
	// DefaultCacheIntegrityCheck is the opt-in integrity mode's default
	// (ticket 10): off — per-entry checksums are computed at admission
	// and verified only when an operator turns the mode on.
	DefaultCacheIntegrityCheck = false
	// DefaultCacheIntegrityInterval is the checksum verification
	// sweep's cadence — deliberately slower than the reconcile sweep:
	// hashing the whole cache every minute would burn CPU. An explicit
	// zero disables the verification sweep (the mode still computes
	// checksums).
	DefaultCacheIntegrityInterval = 10 * time.Minute

	// DefaultCacheEntryListPath disables the persisted entry list by
	// default (empty path): restarts stay cold unless an operator opts in.
	DefaultCacheEntryListPath = ""
	// DefaultCacheEntryListInterval disables periodic entry-list
	// snapshots by default; graceful shutdown still saves the final list.
	DefaultCacheEntryListInterval time.Duration = 0
	// DefaultCacheMaxDiskReadBytesPerSec disables the global origin
	// disk read rate limit by default: zero means unlimited.
	DefaultCacheMaxDiskReadBytesPerSec int64 = 0

	// DefaultAutoindexMode is the autoindex default: html keeps the
	// listings a mirror converting from nginx `autoindex on` had
	// (ticket 08).
	DefaultAutoindexMode = domain.IndexHTML
)

// MaxCacheShards bounds cache.shards: shards are cheap but not free
// (one lock and one retention policy each), and a typo'd million would
// exhaust memory at startup.
const MaxCacheShards = 4096

// CLI carries the values of the config-overriding flags. An empty string
// means the flag was not given, which is how precedence stays observable:
// flag > config file > default.
type CLI struct {
	Listen    string // --listen
	Root      string // --root
	CacheSize string // --cache-size, e.g. "40GiB"
	LogLevel  string // --log-level
	LogFormat string // --log-format
}

// Config is the effective runtime configuration after resolving
// flag > config file > default. Load never returns a Config it has not
// validated.
type Config struct {
	Server    Server
	HTTP      HTTP
	Log       Log
	Cache     Cache
	Autoindex Autoindex
	Admin     Admin

	// Rules are the typed, validated path rules in config order
	// (ADR-0003); the composition root compiles them into the runtime
	// RuleSet. Load has already compile-validated them (invalid
	// patterns abort startup), and --check-config covers that path.
	// Empty means the global policy everywhere.
	Rules []domain.Rule

	// SourcePath is the config file actually read; empty when the
	// effective configuration came from flags and defaults alone.
	SourcePath string

	// Warnings lists non-fatal validation findings: settings that parse
	// but make another setting ineffective (for example a max_entry_size
	// larger than any shard can hold). Load never fails on warnings; the
	// CLI logs them at warn level and --check-config prints them.
	Warnings []string
}

// Server mirrors the YAML `server` section.
type Server struct {
	// Listen is either a TCP address ("127.0.0.1:8080") or a Unix socket
	// path prefixed with "unix:".
	Listen string

	// Root is the repository root directory to serve.
	Root string

	// AllowedPrefixes are extra absolute filesystem path prefixes that
	// symlinks may resolve into. The root itself is always allowed;
	// prefixes are never directly addressable by URL.
	AllowedPrefixes []string

	// UnixSocketMode is applied to the socket file after listen, so the
	// frontend's user can connect across restarts regardless of umask.
	UnixSocketMode fs.FileMode
}

// HTTP mirrors the YAML `http` section.
type HTTP struct {
	H2C bool

	ReadTimeout     time.Duration
	WriteTimeout    time.Duration // 0 = unlimited
	IdleTimeout     time.Duration
	MaxHeaderBytes  int
	ShutdownTimeout time.Duration
}

// Log mirrors the YAML `log` section.
type Log struct {
	Level  string
	Format string
}

// Admin mirrors the YAML `admin` section (ticket 09): the control
// plane on a second listener — /healthz, /metrics, and /api/*.
type Admin struct {
	// Listen is the admin listener address, TCP or unix:-prefixed
	// socket path. Empty — the key omitted — disables the admin
	// listener and with it every admin endpoint and /metrics.
	Listen string
}

// Cache mirrors the YAML `cache` section: the hard cap, the admission
// cutoff, the sync-fill cutoff (ticket 06), the shard count (ticket
// 03), the retention knobs of the W-TinyLFU policy (ticket 04,
// ADR-0001), the freshness window (ticket 05), and the self-audit
// sweeps (ticket 10). Later cache keys extend this struct with their
// slices.
type Cache struct {
	// MaxSize is the hard memory cap in accounted+reserved bytes,
	// resolved from --cache-size / cache.max_size. Never overridable by
	// anything.
	MaxSize int64

	// MaxEntrySize is the admission cutoff: origin files larger than
	// this are never cached (they stream, BYPASS). It cannot make an
	// object fit a shard: the effective per-shard object limit is
	// min(MaxEntrySize, MaxSize/Shards - key bytes - EntryOverhead);
	// Load records a warning when MaxEntrySize exceeds that budget.
	MaxEntrySize int64

	// SyncFillMax is the sync-fill cutoff: misses at or below it fill
	// synchronously (the request waits, then serves from RAM); larger
	// misses stream immediately while a background loader fills.
	SyncFillMax int64

	// MaxReservedRatio caps each shard's in-flight reservations at
	// floor(shard quota * MaxReservedRatio). Zero (the default)
	// disables the safety net; a value in (0, 1) refuses reservations
	// that would exceed the budget before evicting committed entries.
	MaxReservedRatio float64

	// MinAccesses is the fixed-window minimum-access gate threshold:
	// 0 or 1 disables it (first access may fill); 2..15 requires that
	// many requests for a path in the current aligned access window
	// before a miss may fill. `cache: always` rules and admin refresh
	// bypass the gate; the hard cap is never overridable.
	MinAccesses int

	// AccessWindow is the gate's tumbling window length: windows are
	// aligned to multiples of this duration since the Unix epoch. Must
	// be positive when MinAccesses enables the gate.
	AccessWindow time.Duration

	// Shards partitions the cache; each shard owns a MaxSize/Shards
	// byte quota with its own lock. Path-hash skew can strand up to one
	// shard's quota; fewer shards raise the largest cacheable object
	// but also that worst-case skew bound.
	Shards int

	// WindowRatio is the window's share of each shard's quota: the
	// small LRU that receives all new entries and absorbs bursts.
	WindowRatio float64

	// ProtectedRatio is the protected share of the main space;
	// probation gets the rest.
	ProtectedRatio float64

	// SketchWidthBits sizes the cache-wide frequency sketch: 4 rows
	// of 2^bits 4-bit counters, packed two per byte (~2^(bits+1) bytes
	// total at power-of-two shard counts). Each shard gets widthBits -
	// ceil(log2(shards)) bits (minimum MinSketchWidthBits). Width is a
	// pure collision-accuracy knob because aging has its own setting.
	SketchWidthBits int

	// SketchAgingAdds is the per-shard weighted-addition count between
	// sketch halvings (aging); default 1<<20. Zero preserves the legacy
	// width-derived cells/2 pace.
	SketchAgingAdds uint64

	// AdmissionWeight selects the sketch increment per access
	// (default bytes; requests and hybrid remain fallbacks).
	AdmissionWeight domain.AdmissionWeight

	// RevalidateTTL is the freshness window in which one entry's last
	// validation (fill or revalidation) is trusted without an origin
	// stat. Zero (the default) revalidates every hit; a positive
	// window batches the stats at the cost of bounded staleness.
	RevalidateTTL time.Duration

	// ReconcileInterval is the reconcile sweep's cadence (ticket 10,
	// GLOSSARY: Reconcile): recompute each shard's accounted bytes
	// from the entries actually stored and report every disagreement
	// with the accounting counters. Zero disables the sweep.
	ReconcileInterval time.Duration

	// IntegrityCheck turns on the opt-in integrity mode (ticket 10):
	// entries carry a CRC32C checksum of their value bytes computed at
	// admission, verified on the IntegrityInterval cadence. Off (the
	// default) by design: the checksums cost a hash per fill and the
	// verification a hash per stored byte on its cadence.
	IntegrityCheck bool

	// IntegrityInterval is the checksum verification sweep's cadence,
	// deliberately slower than ReconcileInterval: hashing the whole
	// cache every minute would burn CPU. Zero disables the
	// verification sweep. Meaningful only with IntegrityCheck.
	IntegrityInterval time.Duration

	// EntryListPath is the file where the ordered list of cached
	// origin-file keys is saved on graceful shutdown and loaded on
	// startup to prefill the cache. Empty disables the feature (cold
	// restart, the default).
	EntryListPath string

	// EntryListInterval enables periodic atomic snapshots of the entry
	// list; zero disables them (graceful shutdown still saves the final
	// list). Meaningful only with EntryListPath.
	EntryListInterval time.Duration

	// MaxDiskReadBytesPerSec caps the process-wide aggregate rate of
	// origin-file byte reads (sync fills, async loaders, BYPASS streams,
	// and restart prefill) in bytes per second. Zero disables the limit.
	MaxDiskReadBytesPerSec int64
}

// Autoindex mirrors the YAML `autoindex` section (ticket 08): the
// static listing mode for the whole server.
type Autoindex struct {
	// Mode selects how directory requests are answered: a human HTML
	// listing (html), nginx-JSON-compatible listings (json), or 404
	// (off).
	Mode domain.IndexMode
}

// Load resolves the effective configuration. A non-empty path must name
// a readable YAML file; an empty path probes DefaultPath and silently
// falls back to flags and defaults when it is absent. Malformed values
// fail with errors naming the offending key.
func Load(path string, cli CLI) (*Config, error) {
	if path == "" {
		if _, err := os.Stat(DefaultPath); err == nil {
			path = DefaultPath
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("probe default config file: %w", err)
		}
	}

	file := fileConfig{}
	if path != "" {
		if err := readFileConfig(path, &file); err != nil {
			return nil, err
		}
	}

	cfg, err := resolve(&file, cli)
	if err != nil {
		return nil, err
	}
	cfg.SourcePath = path
	return cfg, nil
}

// fileConfig is the YAML file shape. Every section of the planned
// schema is typed (server, http, log, cache, autoindex, admin, rules);
// later cache slices add their keys to cacheFile's inline map, where
// they stay inert until their slices ship.
type fileConfig struct {
	Server    serverFile    `yaml:"server"`
	HTTP      httpFile      `yaml:"http"`
	Log       logFile       `yaml:"log"`
	Cache     cacheFile     `yaml:"cache"`
	Autoindex autoindexFile `yaml:"autoindex"`
	Admin     adminFile     `yaml:"admin"`
	Rules     []ruleFile    `yaml:"rules"`
}

// autoindexFile mirrors one YAML `autoindex` entry (ticket 08).
type autoindexFile struct {
	Mode scalar `yaml:"mode"`
}

// ruleFile mirrors one YAML `rules[]` entry (ticket 07, ADR-0003): a
// match block plus the aspect overrides at the rule level. The rules
// list is ordered — the first matching rule wins — so the slice order
// is the operator's precedence.
type ruleFile struct {
	Match      matchFile `yaml:"match"`
	Cache      string    `yaml:"cache"`
	Revalidate scalar    `yaml:"revalidate"`
	Fill       string    `yaml:"fill"`
}

// matchFile mirrors one YAML `match` block: conditions that AND
// together. Sizes accept the human forms ParseSize reads ("2GiB");
// the aspect values are validated with key-named errors.
type matchFile struct {
	PathExact  scalar `yaml:"path_exact"`
	PathPrefix scalar `yaml:"path_prefix"`
	PathSuffix scalar `yaml:"path_suffix"`
	PathRegex  scalar `yaml:"path_regex"`
	PathGlob   scalar `yaml:"path_glob"`
	SizeAbove  scalar `yaml:"size_above"`
	SizeBelow  scalar `yaml:"size_below"`
	PathType   string `yaml:"path_type"`
}

type serverFile struct {
	Listen          string   `yaml:"listen"`
	Root            string   `yaml:"root"`
	AllowedPrefixes []string `yaml:"allowed_prefixes"`
	UnixSocketMode  scalar   `yaml:"unix_socket_mode"`
}

type httpFile struct {
	H2C             *bool  `yaml:"h2c"`
	ReadTimeout     scalar `yaml:"read_timeout"`
	WriteTimeout    scalar `yaml:"write_timeout"`
	IdleTimeout     scalar `yaml:"idle_timeout"`
	MaxHeaderBytes  scalar `yaml:"max_header_bytes"`
	ShutdownTimeout scalar `yaml:"shutdown_timeout"`
}

// scalar captures a YAML scalar of string or int tag as raw text, so
// human forms like "30s", "16KiB", and unquoted 0660 all load, and
// interpretation — with a key-named error — happens at validation time.
// Booleans, sequences, and maps are rejected where they appear.
type scalar string

func (s *scalar) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		// The decoder prefixes the line, so no location is needed here.
		return fmt.Errorf("want a scalar value, got a %s", describeNode(node))
	}
	switch node.Tag {
	case "!!str", "!!int", "!!float":
		*s = scalar(node.Value)
		return nil
	default:
		return fmt.Errorf("invalid value %q", node.Value)
	}
}

func describeNode(node *yaml.Node) string {
	switch node.Kind {
	case yaml.SequenceNode:
		return "sequence"
	case yaml.MappingNode:
		return "mapping"
	case yaml.AliasNode:
		return "alias"
	default:
		return fmt.Sprintf("node of kind %d", node.Kind)
	}
}

// cacheFile mirrors the YAML `cache` section. The keys shipped by the
// cache-core, retention, freshness, and fill-mode slices (03, 04, 05,
// 06) are strict-parsed with key-named errors; keys owned by later
// cache slices land in the inline map and are ignored until their
// slices type them, so operator files written against the full
// planned schema keep loading as each slice ships.
type cacheFile struct {
	MaxSize       scalar `yaml:"max_size"`
	MaxEntrySize  scalar `yaml:"max_entry_size"`
	SyncFillMax   scalar `yaml:"sync_fill_max"`
	Shards        scalar `yaml:"shards"`
	RevalidateTTL scalar `yaml:"revalidate_ttl"`

	// Fixed-window minimum-access admission gate.
	MinAccesses  scalar `yaml:"min_accesses"`
	AccessWindow scalar `yaml:"access_window"`

	// Reservation-budget safety net: per-shard in-flight reservation
	// fraction of quota (0 disables).
	MaxReservedRatio scalar `yaml:"max_reserved_ratio"`

	// Retention (ticket 04).
	WindowRatio     scalar `yaml:"window_ratio"`
	ProtectedRatio  scalar `yaml:"protected_ratio"`
	SketchWidthBits scalar `yaml:"sketch_width_bits"`
	SketchAgingAdds scalar `yaml:"sketch_aging_adds"`
	AdmissionWeight string `yaml:"admission_weight"`

	// Self-audit sweeps (ticket 10): the reconcile cadence, the opt-in
	// integrity mode, and the verification cadence. IntegrityCheck is
	// a pointer so an explicit false is honored like http.h2c's.
	ReconcileInterval scalar `yaml:"reconcile_interval"`
	IntegrityCheck    *bool  `yaml:"integrity_check"`
	IntegrityInterval scalar `yaml:"integrity_interval"`

	// Restart prefill / entry-list persistence.
	EntryListPath     scalar `yaml:"entry_list_path"`
	EntryListInterval scalar `yaml:"entry_list_interval"`

	// Global origin disk read rate limit (0 disables).
	MaxDiskReadBytesPerSec scalar `yaml:"max_disk_read_bytes_per_sec"`

	// Later holds every unrecognized cache key, raw and unused until
	// its slice types it.
	Later map[string]any `yaml:",inline"`
}

// logFile mirrors the YAML `log` section.
type logFile struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

// adminFile mirrors the YAML `admin` section. The admin slice (09)
// types `listen`; later admin keys land in the inline map and stay
// inert until their slices ship, per the forward-compat contract.
type adminFile struct {
	Listen scalar `yaml:"listen"`

	Later map[string]any `yaml:",inline"`
}

// readFileConfig decodes one strict YAML document into out. The path is
// included in parse errors so the operator knows which file is at fault.
func readFileConfig(path string, out *fileConfig) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("config file: %w", err)
	}
	defer f.Close()

	dec := yaml.NewDecoder(f)
	dec.KnownFields(true) // typos in typed sections abort startup
	if err := dec.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // empty file: nothing to override
		}
		return fmt.Errorf("config file %s: %w", path, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("config file %s: more than one YAML document", path)
	}
	return nil
}

// resolve applies precedence and validation to one loaded file.
func resolve(file *fileConfig, cli CLI) (*Config, error) {
	cfg := &Config{
		Server: Server{
			Listen:         pick(cli.Listen, file.Server.Listen, DefaultListen),
			Root:           pick(cli.Root, file.Server.Root),
			UnixSocketMode: DefaultUnixSocketMode,
		},
		HTTP: HTTP{
			H2C:             DefaultH2C,
			ReadTimeout:     DefaultReadTimeout,
			WriteTimeout:    DefaultWriteTimeout,
			IdleTimeout:     DefaultIdleTimeout,
			MaxHeaderBytes:  DefaultMaxHeaderBytes,
			ShutdownTimeout: DefaultShutdownTimeout,
		},
		Log: Log{Level: DefaultLogLevel, Format: DefaultLogFormat},
	}
	if file.Server.UnixSocketMode != "" {
		mode, err := parseMode("server.unix_socket_mode", string(file.Server.UnixSocketMode))
		if err != nil {
			return nil, err
		}
		cfg.Server.UnixSocketMode = mode
	}
	for i, prefix := range file.Server.AllowedPrefixes {
		key := fmt.Sprintf("server.allowed_prefixes[%d]", i)
		if strings.TrimSpace(prefix) == "" {
			return nil, fmt.Errorf("%s: must not be empty", key)
		}
		if !filepath.IsAbs(prefix) {
			return nil, fmt.Errorf("%s: must be an absolute path (got %q)", key, prefix)
		}
		cfg.Server.AllowedPrefixes = append(cfg.Server.AllowedPrefixes, filepath.Clean(prefix))
	}

	if file.HTTP.H2C != nil { // absent keeps the default; explicit false is honored
		cfg.HTTP.H2C = *file.HTTP.H2C
	}
	if err := applyDuration("http.read_timeout", file.HTTP.ReadTimeout, &cfg.HTTP.ReadTimeout); err != nil {
		return nil, err
	}
	if err := applyDuration("http.write_timeout", file.HTTP.WriteTimeout, &cfg.HTTP.WriteTimeout); err != nil {
		return nil, err
	}
	if err := applyDuration("http.idle_timeout", file.HTTP.IdleTimeout, &cfg.HTTP.IdleTimeout); err != nil {
		return nil, err
	}
	if err := applyDuration("http.shutdown_timeout", file.HTTP.ShutdownTimeout, &cfg.HTTP.ShutdownTimeout); err != nil {
		return nil, err
	}
	if file.HTTP.MaxHeaderBytes != "" {
		n, err := ParseSize(string(file.HTTP.MaxHeaderBytes))
		if err != nil {
			return nil, fmt.Errorf("http.max_header_bytes: %w", err)
		}
		cfg.HTTP.MaxHeaderBytes = int(n)
	}

	cfg.Autoindex.Mode = DefaultAutoindexMode
	if file.Autoindex.Mode != "" {
		switch m := domain.IndexMode(strings.TrimSpace(string(file.Autoindex.Mode))); m {
		case domain.IndexHTML, domain.IndexJSON, domain.IndexOff:
			cfg.Autoindex.Mode = m
		default:
			return nil, fmt.Errorf("autoindex.mode: invalid value %q (want html, json, or off)",
				string(file.Autoindex.Mode))
		}
	}

	cfg.Log.Level = pick(cli.LogLevel, file.Log.Level, DefaultLogLevel)
	cfg.Log.Format = pick(cli.LogFormat, file.Log.Format, DefaultLogFormat)
	if err := validateLogLevel("log.level", cfg.Log.Level); err != nil {
		return nil, err
	}
	if err := validateLogFormat("log.format", cfg.Log.Format); err != nil {
		return nil, err
	}

	// admin: the control-plane listener (ticket 09) — /healthz, /metrics,
	// and /api/* on a second listener. An omitted or empty key disables
	// it entirely; a set address must be a valid listen form.
	cfg.Admin = Admin{Listen: strings.TrimSpace(string(file.Admin.Listen))}
	if cfg.Admin.Listen != "" {
		if err := validateListen("admin.listen", cfg.Admin.Listen); err != nil {
			return nil, err
		}
	}

	// cache: the hard cap, the admission cutoff, the sync-fill cutoff,
	// the shard count, the retention knobs (ADR-0001), and the freshness
	// window. Defaults sit under the file; --cache-size wins over both.
	cfg.Cache = Cache{
		MaxSize:          DefaultCacheMaxSize,
		MaxEntrySize:     DefaultCacheMaxEntrySize,
		MaxReservedRatio: DefaultCacheMaxReservedRatio,
		SyncFillMax:      DefaultCacheSyncFillMax,
		MinAccesses:      DefaultCacheMinAccesses,
		AccessWindow:     DefaultCacheAccessWindow,
		Shards:           DefaultCacheShards,

		WindowRatio:     memorycache.DefaultWindowRatio,
		ProtectedRatio:  memorycache.DefaultProtectedRatio,
		SketchWidthBits: memorycache.DefaultSketchWidthBits,
		SketchAgingAdds: memorycache.DefaultSketchAgingAdds,
		AdmissionWeight: domain.WeightBytes,
		RevalidateTTL:   DefaultCacheRevalidateTTL,

		ReconcileInterval: DefaultCacheReconcileInterval,
		IntegrityCheck:    DefaultCacheIntegrityCheck,
		IntegrityInterval: DefaultCacheIntegrityInterval,

		EntryListPath:          DefaultCacheEntryListPath,
		EntryListInterval:      DefaultCacheEntryListInterval,
		MaxDiskReadBytesPerSec: DefaultCacheMaxDiskReadBytesPerSec,
	}
	if file.Cache.MaxSize != "" {
		n, err := parseCacheSize("cache.max_size", string(file.Cache.MaxSize))
		if err != nil {
			return nil, err
		}
		cfg.Cache.MaxSize = n
	}
	if file.Cache.MaxEntrySize != "" {
		n, err := parseCacheSize("cache.max_entry_size", string(file.Cache.MaxEntrySize))
		if err != nil {
			return nil, err
		}
		cfg.Cache.MaxEntrySize = n
	}
	if file.Cache.MaxReservedRatio != "" {
		r, err := strconv.ParseFloat(strings.TrimSpace(string(file.Cache.MaxReservedRatio)), 64)
		if err != nil || !memorycache.ValidMaxReservedRatio(r) {
			return nil, fmt.Errorf("cache.max_reserved_ratio: invalid ratio %q (want 0 (disabled) or 0 < ratio < 1)",
				string(file.Cache.MaxReservedRatio))
		}
		if r == 0 {
			r = math.Abs(r) // normalize negative zero to disabled zero
		}
		cfg.Cache.MaxReservedRatio = r
	}
	if file.Cache.SyncFillMax != "" {
		n, err := parseCacheSize("cache.sync_fill_max", string(file.Cache.SyncFillMax))
		if err != nil {
			return nil, err
		}
		cfg.Cache.SyncFillMax = n
	}
	if file.Cache.Shards != "" {
		n, err := strconv.Atoi(strings.TrimSpace(string(file.Cache.Shards)))
		if err != nil || n < 1 || n > MaxCacheShards {
			return nil, fmt.Errorf("cache.shards: invalid shard count %q (want 1..%d)",
				string(file.Cache.Shards), MaxCacheShards)
		}
		cfg.Cache.Shards = n
	}
	if file.Cache.MinAccesses != "" {
		n, err := strconv.Atoi(strings.TrimSpace(string(file.Cache.MinAccesses)))
		if err != nil || n < 0 || n > memorycache.MaxMinAccesses {
			return nil, fmt.Errorf("cache.min_accesses: invalid value %q (want 0..%d; 0 or 1 disables the gate, 2..%d enables it)",
				string(file.Cache.MinAccesses), memorycache.MaxMinAccesses, memorycache.MaxMinAccesses)
		}
		cfg.Cache.MinAccesses = n
	}
	if err := applyDuration("cache.access_window", file.Cache.AccessWindow, &cfg.Cache.AccessWindow); err != nil {
		return nil, err
	}
	if cfg.Cache.MinAccesses >= 2 && cfg.Cache.AccessWindow <= 0 {
		return nil, fmt.Errorf("cache.access_window: must be positive when cache.min_accesses is enabled (got %q)",
			string(file.Cache.AccessWindow))
	}
	// A zero window is only valid while the gate is disabled; normalize
	// it to the default so /api/config reports the effective window the
	// cache actually uses.
	if cfg.Cache.AccessWindow == 0 {
		cfg.Cache.AccessWindow = DefaultCacheAccessWindow
	}
	if file.Cache.WindowRatio != "" {
		r, err := strconv.ParseFloat(strings.TrimSpace(string(file.Cache.WindowRatio)), 64)
		if err != nil || r <= 0 || r >= 1 {
			return nil, fmt.Errorf("cache.window_ratio: invalid ratio %q (want 0 < ratio < 1)",
				string(file.Cache.WindowRatio))
		}
		cfg.Cache.WindowRatio = r
	}
	if file.Cache.ProtectedRatio != "" {
		r, err := strconv.ParseFloat(strings.TrimSpace(string(file.Cache.ProtectedRatio)), 64)
		if err != nil || r < 0 || r > 1 {
			return nil, fmt.Errorf("cache.protected_ratio: invalid ratio %q (want 0..1 inclusive)",
				string(file.Cache.ProtectedRatio))
		}
		cfg.Cache.ProtectedRatio = r
	}
	if file.Cache.SketchWidthBits != "" {
		n, err := strconv.Atoi(strings.TrimSpace(string(file.Cache.SketchWidthBits)))
		if err != nil || n < memorycache.MinSketchWidthBits || n > memorycache.MaxSketchWidthBits {
			return nil, fmt.Errorf("cache.sketch_width_bits: invalid width %q (want %d..%d)",
				string(file.Cache.SketchWidthBits), memorycache.MinSketchWidthBits, memorycache.MaxSketchWidthBits)
		}
		cfg.Cache.SketchWidthBits = n
	}
	if file.Cache.SketchAgingAdds != "" {
		n, err := strconv.ParseUint(strings.TrimSpace(string(file.Cache.SketchAgingAdds)), 10, 64)
		if err != nil || n > memorycache.MaxSketchAgingAdds {
			return nil, fmt.Errorf("cache.sketch_aging_adds: invalid threshold %q (want 0..%d; 0 = legacy width-derived cells/2)",
				string(file.Cache.SketchAgingAdds), memorycache.MaxSketchAgingAdds)
		}
		cfg.Cache.SketchAgingAdds = n
	}
	if file.Cache.AdmissionWeight != "" {
		switch w := domain.AdmissionWeight(strings.TrimSpace(file.Cache.AdmissionWeight)); w {
		case domain.WeightRequests, domain.WeightBytes, domain.WeightHybrid:
			cfg.Cache.AdmissionWeight = w
		default:
			return nil, fmt.Errorf("cache.admission_weight: invalid weight %q (want requests, bytes, or hybrid)",
				file.Cache.AdmissionWeight)
		}
	}
	if err := applyDuration("cache.revalidate_ttl", file.Cache.RevalidateTTL, &cfg.Cache.RevalidateTTL); err != nil {
		return nil, err
	}
	if file.Cache.IntegrityCheck != nil { // absent keeps the default; explicit false is honored
		cfg.Cache.IntegrityCheck = *file.Cache.IntegrityCheck
	}
	if err := applyDuration("cache.reconcile_interval", file.Cache.ReconcileInterval, &cfg.Cache.ReconcileInterval); err != nil {
		return nil, err
	}
	if err := applyDuration("cache.integrity_interval", file.Cache.IntegrityInterval, &cfg.Cache.IntegrityInterval); err != nil {
		return nil, err
	}
	if file.Cache.EntryListPath != "" {
		cfg.Cache.EntryListPath = strings.TrimSpace(string(file.Cache.EntryListPath))
	}
	if err := applyDuration("cache.entry_list_interval", file.Cache.EntryListInterval, &cfg.Cache.EntryListInterval); err != nil {
		return nil, err
	}
	if _, retired := file.Cache.Later["prefill_bytes_per_sec"]; retired {
		return nil, fmt.Errorf("cache.prefill_bytes_per_sec has been retired; use cache.max_disk_read_bytes_per_sec instead")
	}
	if file.Cache.MaxDiskReadBytesPerSec != "" {
		n, err := ParseSize(string(file.Cache.MaxDiskReadBytesPerSec))
		if err != nil {
			return nil, fmt.Errorf("cache.max_disk_read_bytes_per_sec: %w", err)
		}
		cfg.Cache.MaxDiskReadBytesPerSec = n
	}
	if cli.CacheSize != "" { // the flag wins over the file and the default
		n, err := parseCacheSize("--cache-size", cli.CacheSize)
		if err != nil {
			return nil, err
		}
		cfg.Cache.MaxSize = n
	}

	rules, err := resolveRules(file.Rules)
	if err != nil {
		return nil, err
	}
	cfg.Rules = rules
	if err := validate(cfg); err != nil {
		return nil, err
	}
	cfg.Warnings = cacheCouplingWarnings(cfg.Cache)
	return cfg, nil
}

// EffectiveMaxEntryBytes returns the largest origin file size that can
// ever fit one shard under the cache settings: the per-shard quota
// (max_size/shards) minus the fixed domain.EntryOverhead. A real key's
// path bytes reduce the budget further, so this is an upper bound.
func EffectiveMaxEntryBytes(maxSize int64, shards int) int64 {
	limit := memorycache.ShardQuota(maxSize, shards) - domain.EntryOverhead
	if limit < 0 {
		return 0
	}
	return limit
}

// cacheCouplingWarnings reports settings that parse but cannot have the
// intended effect. max_entry_size above a shard's whole budget is the
// shard/max-entry coupling: the reserve-before-read check refuses the
// entry even though the admission cutoff allows it, so it streams
// (BYPASS) without being cached. An enabled reservation-budget safety
// net whose per-shard budget is below max_entry_size + entry overhead
// refuses such fills before eviction for the same observable outcome;
// both warnings are emitted independently because their fixes differ.
func cacheCouplingWarnings(c Cache) []string {
	var warnings []string
	if c.EntryListInterval > 0 && c.EntryListPath == "" {
		warnings = append(warnings, fmt.Sprintf(
			"cache.entry_list_interval (%s) has no effect because cache.entry_list_path is empty (entry list persistence/prefill is disabled): set cache.entry_list_path or remove the interval",
			c.EntryListInterval))
	}
	quota := memorycache.ShardQuota(c.MaxSize, c.Shards)
	limit := EffectiveMaxEntryBytes(c.MaxSize, c.Shards)
	if c.MaxEntrySize > limit {
		warnings = append(warnings, fmt.Sprintf(
			"cache.max_entry_size (%d bytes) exceeds the effective per-shard object limit (%d bytes = cache.max_size/cache.shards quota %d bytes - %d bytes entry overhead, before key bytes): objects larger than that cannot fit a shard and stream (BYPASS) even when max_entry_size allows them; raise cache.max_size, lower cache.shards, or lower cache.max_entry_size",
			c.MaxEntrySize, limit, quota, domain.EntryOverhead))
	}
	if c.MaxReservedRatio > 0 {
		budget := memorycache.ReservationBudget(quota, c.MaxReservedRatio)
		threshold := c.MaxEntrySize + domain.EntryOverhead
		if budget < threshold {
			warnings = append(warnings, fmt.Sprintf(
				"cache.max_reserved_ratio (%g) gives a per-shard reservation budget of %d bytes (floor(cache.max_size/cache.shards quota %d * %g)), below cache.max_entry_size plus entry overhead (%d bytes = %d + %d, before key bytes): fills needing more than the budget are refused (BYPASS) before evicting even when max_entry_size allows them; raise cache.max_reserved_ratio (the budget should cover max_entry_size + entry overhead + key bytes), raise cache.max_size, lower cache.shards, or lower cache.max_entry_size",
				c.MaxReservedRatio, budget, quota, c.MaxReservedRatio, threshold, c.MaxEntrySize, domain.EntryOverhead))
		}
	}
	return warnings
}

// resolveRules types and validates the YAML rules (ticket 07) into
// domain rules, then compile-validates the whole list so invalid
// patterns abort startup with key-named errors (user story 17;
// --check-config covers this same path). Line errors carry the rule
// index; Compile names the pattern keys.
func resolveRules(files []ruleFile) ([]domain.Rule, error) {
	if len(files) == 0 {
		return nil, nil
	}
	specs := make([]domain.Rule, len(files))
	for i, rf := range files {
		spec, err := resolveRule(i, rf)
		if err != nil {
			return nil, err
		}
		specs[i] = spec
	}
	// Compile-validate (regexes, globs, values, conditions); the
	// compiled set itself is rebuilt by the composition root.
	if _, err := rules.Compile(specs); err != nil {
		return nil, err
	}
	return specs, nil
}

// resolveRule types one YAML rule into a domain rule with key-named
// validation errors.
func resolveRule(i int, rf ruleFile) (domain.Rule, error) {
	at := fmt.Sprintf("rules[%d]", i)
	var spec domain.Rule

	m := rf.Match
	spec.Match.PathExact = string(m.PathExact)
	spec.Match.PathPrefix = string(m.PathPrefix)
	spec.Match.PathSuffix = string(m.PathSuffix)
	spec.Match.PathRegex = string(m.PathRegex)
	spec.Match.PathGlob = string(m.PathGlob)
	if m.SizeAbove != "" {
		n, err := ParseSize(string(m.SizeAbove))
		if err != nil {
			return spec, fmt.Errorf("%s.match.size_above: %w", at, err)
		}
		spec.Match.SizeAbove = &n
	}
	if m.SizeBelow != "" {
		n, err := ParseSize(string(m.SizeBelow))
		if err != nil {
			return spec, fmt.Errorf("%s.match.size_below: %w", at, err)
		}
		spec.Match.SizeBelow = &n
	}
	switch pt := strings.TrimSpace(m.PathType); pt {
	case "":
		// path_type defaults to any.
	case "file", "dir", "any":
		spec.Match.PathType = domain.PathType(pt)
	default:
		return spec, fmt.Errorf("%s.match.path_type: invalid value %q (want file, dir, or any)", at, m.PathType)
	}

	switch c := strings.TrimSpace(rf.Cache); c {
	case "":
	case "always", "never":
		spec.Aspects.Cache = domain.CacheAspect(c)
	default:
		return spec, fmt.Errorf("%s.cache: invalid value %q (want always or never)", at, rf.Cache)
	}

	switch f := strings.TrimSpace(rf.Fill); f {
	case "":
	case "sync", "async":
		spec.Aspects.Fill = domain.FillMode(f)
	default:
		return spec, fmt.Errorf("%s.fill: invalid value %q (want sync or async)", at, rf.Fill)
	}

	if rf.Revalidate != "" {
		rv := strings.TrimSpace(string(rf.Revalidate))
		if rv == "never" {
			spec.Aspects.Revalidate = domain.RevalidateOverride{Set: true, Never: true}
		} else {
			d, err := time.ParseDuration(rv)
			if err != nil || d < 0 {
				return spec, fmt.Errorf("%s.revalidate: invalid value %q (want a duration like \"30s\" or never)",
					at, string(rf.Revalidate))
			}
			spec.Aspects.Revalidate = domain.RevalidateOverride{Set: true, Window: d}
		}
	}
	return spec, nil
}

// parseCacheSize parses one cache byte-size value with its key in every
// error, so the operator sees which knob is at fault. Zero and negative
// values can never hold an entry and are rejected rather than silently
// deploying an all-BYPASS service.
func parseCacheSize(key, raw string) (int64, error) {
	n, err := ParseSize(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: must be positive (got %q)", key, raw)
	}
	return n, nil
}

// validateLogLevel and validateLogFormat mirror what logging.New enforces
// at logger construction, so --check-config rejects bad values early.
func validateLogLevel(key, level string) error {
	switch strings.ToLower(level) {
	case "debug", "info", "warn", "error":
		return nil
	default:
		return fmt.Errorf("%s: invalid log level %q (want debug, info, warn, or error)", key, level)
	}
}

func validateLogFormat(key, format string) error {
	switch strings.ToLower(format) {
	case "json", "console":
		return nil
	default:
		return fmt.Errorf("%s: invalid log format %q (want json or console)", key, format)
	}
}

// applyDuration parses one Go duration string onto dst when set. Zero is
// meaningful (write_timeout: 0s = unlimited), negatives are not.
func applyDuration(key string, raw scalar, dst *time.Duration) error {
	if raw == "" {
		return nil
	}
	d, err := time.ParseDuration(string(raw))
	if err != nil {
		return fmt.Errorf("%s: invalid duration %q (want e.g. \"30s\", \"1m30s\")", key, string(raw))
	}
	if d < 0 {
		return fmt.Errorf("%s: must not be negative (got %q)", key, string(raw))
	}
	*dst = d
	return nil
}

// parseMode reads an octal file mode like "0660". Values above 0777
// (setuid/sticky) are meaningless on a socket and rejected.
func parseMode(key, s string) (fs.FileMode, error) {
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil || v > 0o777 {
		return 0, fmt.Errorf("%s: invalid file mode %q (want octal, e.g. \"0660\")", key, s)
	}
	return fs.FileMode(v), nil
}

// validate fail-fasts on values that could never serve: a malformed
// listen address or a missing root.
func validate(cfg *Config) error {
	if err := validateListen("server.listen", cfg.Server.Listen); err != nil {
		return err
	}
	if cfg.Server.Root == "" {
		return fmt.Errorf("server.root: required (set --root or server.root in the config file)")
	}
	return nil
}

// validateListen accepts a TCP host:port form or a unix: socket path.
// It does not guarantee bindability (ports, permissions) — that stays a
// startup error, not a config error.
func validateListen(key, addr string) error {
	if path, ok := strings.CutPrefix(addr, "unix:"); ok {
		if path != "" {
			return nil
		}
	} else if _, _, err := net.SplitHostPort(addr); err == nil {
		return nil
	}
	return fmt.Errorf("%s: invalid address %q (want \"host:port\" or \"unix:/path/to/socket\")", key, addr)
}

// pick returns the first non-empty value: flag over config over default.
func pick(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// sizeUnits maps accepted binary (IEC) size suffixes to their multipliers.
// Longest first so "40GiB" never matches the bare "B" suffix.
var sizeUnits = []struct {
	suffix string
	mult   int64
}{
	{"KiB", 1 << 10},
	{"MiB", 1 << 20},
	{"GiB", 1 << 30},
	{"TiB", 1 << 40},
	{"PiB", 1 << 50},
	{"B", 1},
}

// ParseSize parses a human byte-size string: a binary (IEC) unit
// ("16KiB", "4MiB", "40GiB", "1TiB", "50B" — case-insensitive) or a plain
// byte count ("16384"). Callers wrap failures with the config key.
func ParseSize(s string) (int64, error) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, errInvalidSize(s)
	}
	for _, u := range sizeUnits {
		if len(t) <= len(u.suffix) {
			continue
		}
		if !strings.EqualFold(t[len(t)-len(u.suffix):], u.suffix) {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(t[:len(t)-len(u.suffix)]), 10, 64)
		if err != nil || n < 0 {
			return 0, errInvalidSize(s)
		}
		if n > math.MaxInt64/u.mult {
			return 0, fmt.Errorf("invalid size %q: overflows int64", s)
		}
		return n * u.mult, nil
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 {
		return 0, errInvalidSize(s)
	}
	return n, nil
}

func errInvalidSize(s string) error {
	return fmt.Errorf("invalid size %q (want e.g. \"16KiB\", \"40GiB\", or a plain byte count)", s)
}
