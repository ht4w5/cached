package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	}
}

func TestLoadFlagsOnlyUsesDefaults(t *testing.T) {
	withDefaultPath(t, absentDefaultPath(t))

	cfg, err := Load("", CLI{Root: "/srv/mirror"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := wantDefaults()
	want.Server.Root = "/srv/mirror"
	if *cfg != want {
		t.Errorf("Load flags-only = %+v, want %+v", *cfg, want)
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
