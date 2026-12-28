// Package logging provides structured JSON logging to stdout for Lambda.
package logging

import (
	"io"
	"log/slog"
	"os"
)

// New returns a JSON structured logger writing to w.
func New(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// Default returns a logger writing to stdout (CloudWatch Logs via Lambda).
func Default() *slog.Logger { return New(os.Stdout) }
