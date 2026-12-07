// Package app wires the upwatch components together.
package app

import (
	"io"
	"log/slog"
	"time"
)

// Component names attached to every log line as the "component" attribute (SPEC NFR-11).
const (
	componentApp       = "app"
	componentHTTP      = "http"
	componentScheduler = "scheduler"
	componentWorker    = "worker"
	componentMonitor   = "monitor"
	componentNotifier  = "notifier"
	componentRetention = "retention"
)

// componentKey is the attribute key that names the emitting component.
const componentKey = "component"

// NewLogger returns a structured logger writing to w.
//
// level is one of debug, info, warn, error; format is json or text. Both are
// validated by the config package, so unknown values fall back to the defaults
// (info, json) instead of failing. The time attribute is rendered as RFC 3339
// with nanoseconds in UTC.
func NewLogger(w io.Writer, level, format string) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level:       parseLevel(level),
		ReplaceAttr: utcTime,
	}

	var h slog.Handler
	if format == "text" {
		h = slog.NewTextHandler(w, opts)
	} else {
		h = slog.NewJSONHandler(w, opts)
	}
	return slog.New(h)
}

// componentLogger returns base with the component attribute set to name.
// name must be one of the component* constants.
func componentLogger(base *slog.Logger, name string) *slog.Logger {
	return base.With(componentKey, name)
}

func parseLevel(level string) slog.Level {
	switch level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// utcTime renders the top-level record time as an RFC 3339 nano string in UTC.
func utcTime(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.TimeKey && a.Value.Kind() == slog.KindTime {
		a.Value = slog.StringValue(a.Value.Time().UTC().Format(time.RFC3339Nano))
	}
	return a
}
