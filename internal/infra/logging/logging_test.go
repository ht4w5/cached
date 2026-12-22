package logging

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestJSONFormatWritesStructuredRecords(t *testing.T) {
	var buf bytes.Buffer
	log, err := New("info", "json", &buf)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	log.Info().Str("event", "listening").Str("addr", "127.0.0.1:8080").Msg("listening")

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("output is not JSON (%v): %q", err, buf.String())
	}
	if rec["level"] != "info" {
		t.Errorf("level = %v, want info", rec["level"])
	}
	if rec["message"] != "listening" {
		t.Errorf("message = %v, want listening", rec["message"])
	}
	if rec["addr"] != "127.0.0.1:8080" {
		t.Errorf("addr = %v, want 127.0.0.1:8080", rec["addr"])
	}
}

func TestConsoleFormatWritesHumanReadableRecords(t *testing.T) {
	var buf bytes.Buffer
	log, err := New("info", "console", &buf)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	log.Info().Str("event", "ready").Msg("service ready")
	out := buf.String()
	if !strings.Contains(out, "service ready") || !strings.Contains(out, "ready") {
		t.Errorf("console output missing fields: %q", out)
	}
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		t.Errorf("console output is JSON: %q", out)
	}
}

func TestLevelFiltersRecords(t *testing.T) {
	for _, tt := range []struct {
		level        string
		debugVisible bool
		infoVisible  bool
		warnVisible  bool
		errorVisible bool
	}{
		{"debug", true, true, true, true},
		{"info", false, true, true, true},
		{"warn", false, false, true, true},
		{"error", false, false, false, true},
	} {
		var buf bytes.Buffer
		log, err := New(tt.level, "json", &buf)
		if err != nil {
			t.Fatalf("New(%s): %v", tt.level, err)
		}
		log.Debug().Msg("debug-msg")
		log.Info().Msg("info-msg")
		log.Warn().Msg("warn-msg")
		log.Error().Msg("error-msg")
		out := buf.String()
		if got := strings.Contains(out, "debug-msg"); got != tt.debugVisible {
			t.Errorf("level %s: debug visible = %v, want %v", tt.level, got, tt.debugVisible)
		}
		if got := strings.Contains(out, "info-msg"); got != tt.infoVisible {
			t.Errorf("level %s: info visible = %v, want %v", tt.level, got, tt.infoVisible)
		}
		if got := strings.Contains(out, "warn-msg"); got != tt.warnVisible {
			t.Errorf("level %s: warn visible = %v, want %v", tt.level, got, tt.warnVisible)
		}
		if got := strings.Contains(out, "error-msg"); got != tt.errorVisible {
			t.Errorf("level %s: error visible = %v, want %v", tt.level, got, tt.errorVisible)
		}
	}
}

func TestInvalidLevelOrFormatRejected(t *testing.T) {
	for _, tt := range []struct{ level, format string }{
		{"bogus", "json"},
		{"", "json"},
		{"info", "bogus"},
		{"info", ""},
	} {
		if _, err := New(tt.level, tt.format, &bytes.Buffer{}); err == nil {
			t.Errorf("New(%q, %q): want error, got nil", tt.level, tt.format)
		}
	}
}

func TestLoggerCarriesTimestamp(t *testing.T) {
	var buf bytes.Buffer
	log, err := New("info", "json", &buf)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	log.Info().Msg("ts")
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if _, ok := rec["time"]; !ok {
		t.Error("record has no time field")
	}
}

func TestReturnedLoggerIsUsable(t *testing.T) {
	var buf bytes.Buffer
	log, err := New("info", "json", &buf)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// zerolog.Logger values must be copyable and sublogger-capable.
	sub := log.With().Str("component", "test").Logger()
	sub.Info().Msg("sub")
	if !strings.Contains(buf.String(), "test") {
		t.Errorf("sublogger fields missing: %q", buf.String())
	}
}
