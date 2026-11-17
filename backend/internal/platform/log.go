// Package platform holds process-level helpers: logging, PG, Redis, env files.
package platform

import (
	"log/slog"
	"os"
	"strings"
)

// NewLogger returns a JSON slog logger on stdout. Unknown levels fall back to info.
func NewLogger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(strings.TrimSpace(level))); err != nil || level == "" {
		l = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}
