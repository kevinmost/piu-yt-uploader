package logging

import (
	"io"
	"log/slog"
	"os"
	"strings"
)

// ParseLevel parses a log level name (debug, info, warn/warning, error).
// Unrecognized or empty values default to slog.LevelInfo.
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "info", "":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// NewCloudLogger returns a structured JSON logger formatted for Google Cloud Logging on Cloud Run.
// Top-level "level" is mapped to "severity" (DEBUG/INFO/WARNING/ERROR) and "msg" to "message".
func NewCloudLogger(w io.Writer, level slog.Level) *slog.Logger {
	if w == nil {
		w = os.Stdout
	}
	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.LevelKey:
				if lvl, ok := a.Value.Any().(slog.Level); ok {
					return slog.String("severity", cloudSeverity(lvl))
				}
				return slog.String("severity", strings.ToUpper(a.Value.String()))
			case slog.MessageKey:
				a.Key = "message"
				return a
			}
			return a
		},
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

func cloudSeverity(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "DEBUG"
	case l < slog.LevelWarn:
		return "INFO"
	case l < slog.LevelError:
		return "WARNING"
	default:
		return "ERROR"
	}
}
