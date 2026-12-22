// Package config loads the service configuration: a YAML file selected by
// --config, overridden by CLI flags, on top of built-in defaults. Values
// that can be written humanly (byte sizes like "40GiB", durations like
// "30s", file modes like "0660") are parsed with clear, key-named errors
// so a malformed file aborts startup instead of silently deploying.
//
// Sections owned by later feature slices (cache, admin, autoindex, rules)
// are captured raw and must not break loading — their semantics and full
// key sets arrive with those slices. Keys inside sections that exist
// today (server, http, log) are strictly checked.
package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

// DefaultPath is the config file probed when -c/--config is not given.
// When it is absent the service runs from flags and defaults, silently.
var DefaultPath = "/etc/cached/config.yaml"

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
)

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
	Server Server
	HTTP   HTTP
	Log    Log
	Cache  Cache

	// SourcePath is the config file actually read; empty when the
	// effective configuration came from flags and defaults alone.
	SourcePath string
}

// Server mirrors the YAML `server` section.
type Server struct {
	// Listen is either a TCP address ("127.0.0.1:8080") or a Unix socket
	// path prefixed with "unix:".
	Listen string

	// Root is the repository root directory to serve.
	Root string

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

// Cache carries the parts of the YAML `cache` section parsed by this
// slice. Only max_size is read today; the full key set and all semantics
// arrive with the cache slice.
type Cache struct {
	// MaxSize is resolved from --cache-size / cache.max_size and parsed
	// honestly, but consumed by nothing yet — the cache slice gives it
	// semantics and its 1GiB default. 0 = unset.
	MaxSize int64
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

// fileConfig is the YAML file shape. Only sections whose semantics this
// slice owns are typed; later slices extend it with their own sections.
type fileConfig struct {
	Server serverFile `yaml:"server"`
	HTTP   httpFile   `yaml:"http"`
	Log    logFile    `yaml:"log"`

	// Sections owned by later feature slices are captured raw: their
	// semantics and full key sets arrive with those slices, so files
	// written against them must not break loading here.
	Cache     yaml.Node `yaml:"cache"` // only max_size is parsed today
	Admin     yaml.Node `yaml:"admin"`
	Autoindex yaml.Node `yaml:"autoindex"`
	Rules     yaml.Node `yaml:"rules"`
}

type serverFile struct {
	Listen         string `yaml:"listen"`
	Root           string `yaml:"root"`
	UnixSocketMode scalar `yaml:"unix_socket_mode"`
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
	case "!!str", "!!int":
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

// cacheFile reads only the cache keys with shipped parsing. The
// sub-decode is lenient: sibling keys from later slices must not fail
// validation here.
type cacheFile struct {
	MaxSize scalar `yaml:"max_size"`
}

// logFile mirrors the YAML `log` section.
type logFile struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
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

	cfg.Log.Level = pick(cli.LogLevel, file.Log.Level, DefaultLogLevel)
	cfg.Log.Format = pick(cli.LogFormat, file.Log.Format, DefaultLogFormat)
	if err := validateLogLevel("log.level", cfg.Log.Level); err != nil {
		return nil, err
	}
	if err := validateLogFormat("log.format", cfg.Log.Format); err != nil {
		return nil, err
	}

	// cache.max_size: parsed for --cache-size parity; unconsumed beyond
	// that until the cache slice lands.
	if file.Cache.Kind != 0 {
		var c cacheFile
		if err := file.Cache.Decode(&c); err != nil {
			return nil, fmt.Errorf("cache: %w", err)
		}
		if c.MaxSize != "" {
			n, err := ParseSize(string(c.MaxSize))
			if err != nil {
				return nil, fmt.Errorf("cache.max_size: %w", err)
			}
			cfg.Cache.MaxSize = n
		}
	}
	if cli.CacheSize != "" { // the flag wins over the file
		n, err := ParseSize(cli.CacheSize)
		if err != nil {
			return nil, fmt.Errorf("--cache-size: %w", err)
		}
		cfg.Cache.MaxSize = n
	}
	return cfg, validate(cfg)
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
