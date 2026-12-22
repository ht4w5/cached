package config

import (
	"strings"
	"testing"
)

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
