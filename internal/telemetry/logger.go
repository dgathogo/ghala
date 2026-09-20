package telemetry

import (
	"context"
	"io"
	"log/slog"
)

// Logger wraps structured logging for internal engine diagnostics.
type Logger struct {
	slogger *slog.Logger
}

// NewLogger creates a Logger from *slog.Logger or io.Writer. If target is nil, logging is disabled.
func NewLogger(target any) *Logger {
	if target == nil {
		return &Logger{slogger: nil}
	}

	switch t := target.(type) {
	case *slog.Logger:
		return &Logger{slogger: t}
	case io.Writer:
		handler := slog.NewTextHandler(t, &slog.HandlerOptions{Level: slog.LevelDebug})
		return &Logger{slogger: slog.New(handler)}
	default:
		return &Logger{slogger: nil}
	}
}

// Debug logs at LevelDebug.
func (l *Logger) Debug(msg string, args ...any) {
	if l.slogger != nil {
		l.slogger.DebugContext(context.Background(), msg, args...)
	}
}

// Info logs at LevelInfo.
func (l *Logger) Info(msg string, args ...any) {
	if l.slogger != nil {
		l.slogger.InfoContext(context.Background(), msg, args...)
	}
}

// Warn logs at LevelWarn.
func (l *Logger) Warn(msg string, args ...any) {
	if l.slogger != nil {
		l.slogger.WarnContext(context.Background(), msg, args...)
	}
}

// Error logs at LevelError.
func (l *Logger) Error(msg string, args ...any) {
	if l.slogger != nil {
		l.slogger.ErrorContext(context.Background(), msg, args...)
	}
}
