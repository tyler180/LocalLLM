// Package logging provides the structured (JSON) logger used by the
// tag-compliance pipeline. Logs are written to stdout so the Lambda
// runtime ships them to CloudWatch Logs automatically.
package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
)

// New returns a JSON slog.Logger writing to stdout. This is the logger
// used in production inside Lambda.
func New() *slog.Logger {
	return NewWithWriter(os.Stdout)
}

// NewWithWriter returns a JSON slog.Logger writing to w. Tests use this
// with an in-memory buffer to assert on structured output.
func NewWithWriter(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			// Stable, predictable key names for log parsing / alarms.
			if a.Key == slog.TimeKey {
				a.Key = "ts"
			}
			if a.Key == slog.LevelKey {
				a.Key = "level"
			}
			if a.Key == slog.MessageKey {
				a.Key = "msg"
			}
			return a
		},
	}))
}

// FromContext returns the logger stored in ctx, or a default logger.
func FromContext(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(loggerKey{}).(*slog.Logger); ok && l != nil {
		return l
	}
	return New()
}

// IntoContext stores logger in ctx.
func IntoContext(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, l)
}

type loggerKey struct{}
