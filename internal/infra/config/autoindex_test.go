// Autoindex config tests (ticket 08): the `autoindex` section is typed
// now — `mode` is validated with a key-named error, defaults apply when
// the section or key is absent, and unknown keys fail like every other
// shipped section.
package config

import (
	"strings"
	"testing"

	"github.com/ht4w5/cached/internal/domain"
)

func TestLoadAutoindexMode(t *testing.T) {
	tests := []struct {
		body string
		want domain.IndexMode
	}{
		{"autoindex:\n  mode: html\n", domain.IndexHTML},
		{"autoindex:\n  mode: json\n", domain.IndexJSON},
		{"autoindex:\n  mode: off\n", domain.IndexOff},
	}
	for _, tt := range tests {
		cfg, err := Load(writeConfig(t, "server:\n  root: /srv/mirror\n"+tt.body), CLI{})
		if err != nil {
			t.Fatalf("Load(%q): %v", tt.body, err)
		}
		if cfg.Autoindex.Mode != tt.want {
			t.Errorf("Load(%q) mode = %q, want %q", tt.body, cfg.Autoindex.Mode, tt.want)
		}
	}
}

func TestLoadAutoindexModeDefault(t *testing.T) {
	// The default is html: a mirror converting from nginx `autoindex on`
	// keeps its listings without opting in.
	for _, body := range []string{
		"server:\n  root: /srv/mirror\n",
		"server:\n  root: /srv/mirror\nautoindex:\n",
		"server:\n  root: /srv/mirror\nautoindex: ~\n",
	} {
		cfg, err := Load(writeConfig(t, body), CLI{})
		if err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
		if cfg.Autoindex.Mode != domain.IndexHTML {
			t.Errorf("Load(%q) mode = %q, want the html default", body, cfg.Autoindex.Mode)
		}
	}
}

func TestLoadInvalidAutoindexModeFailsWithKeyName(t *testing.T) {
	// A null value means unset (the YAML convention, like a null
	// section) and keeps the default; anything else but html, json, or
	// off aborts startup with the key named.
	for _, mode := range []string{"xml", "HTML"} {
		path := writeConfig(t, "server:\n  root: /srv/mirror\nautoindex:\n  mode: "+mode+"\n")
		_, err := Load(path, CLI{})
		if err == nil {
			t.Fatalf("Load with mode %q succeeded, want error", mode)
		}
		if !strings.Contains(err.Error(), "autoindex.mode") {
			t.Errorf("error = %q, want the autoindex.mode key named", err)
		}
	}
}

func TestLoadAutoindexUnknownKeyFails(t *testing.T) {
	// The section is strict like every shipped section: a typo'd key
	// aborts startup instead of silently deploying the default mode.
	path := writeConfig(t, "server:\n  root: /srv/mirror\nautoindex:\n  mod: json\n")
	_, err := Load(path, CLI{})
	if err == nil {
		t.Fatal("Load succeeded, want error")
	}
	if !strings.Contains(err.Error(), "field mod not found") {
		t.Errorf("error = %q, want unknown-field error naming mod", err)
	}
}
