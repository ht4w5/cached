// Package logging builds the service logger from configuration: zerolog
// JSON by default, with a console format option and level filtering.
package logging

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// New constructs the service logger writing to out.
//
// level is one of debug, info, warn, error; format is one of json,
// console. Invalid values are rejected so typos fail startup loudly.
func New(level, format string, out io.Writer) (zerolog.Logger, error) {
	lvl, err := parseLevel(level)
	if err != nil {
		return zerolog.Logger{}, err
	}

	w, err := newWriter(format, out)
	if err != nil {
		return zerolog.Logger{}, err
	}

	log := zerolog.New(w).Level(lvl).With().Timestamp().Logger()
	zerolog.DefaultContextLogger = &log
	return log, nil
}

func parseLevel(level string) (zerolog.Level, error) {
	switch strings.ToLower(level) {
	case "debug":
		return zerolog.DebugLevel, nil
	case "info":
		return zerolog.InfoLevel, nil
	case "warn":
		return zerolog.WarnLevel, nil
	case "error":
		return zerolog.ErrorLevel, nil
	default:
		return zerolog.NoLevel, fmt.Errorf("invalid log level %q (want debug, info, warn, or error)", level)
	}
}

func newWriter(format string, out io.Writer) (io.Writer, error) {
	switch strings.ToLower(format) {
	case "json":
		return out, nil
	case "console":
		return zerolog.ConsoleWriter{Out: out, TimeFormat: time.RFC3339}, nil
	default:
		return nil, fmt.Errorf("invalid log format %q (want json or console)", format)
	}
}
