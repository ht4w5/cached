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
	"fmt"
	"math"
	"strconv"
	"strings"
)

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
