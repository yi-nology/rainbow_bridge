package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/oagentkit/guardx/logredact"
	"github.com/oekit/logx"
	"github.com/oekit/logx/sink"
	"github.com/oekit/pkg/errors"
	"github.com/yi-nology/rainbow_bridge/pkg/config"
)

var (
	mu         sync.Mutex
	activeSink sink.Sink
	auditLog   logx.Logger
)

// Initialize configures the global oekit/logx logger, secret redaction filter,
// tamper-safe audit logger, and Hertz hlog bridge.
func Initialize(cfg *config.LogConfig) error {
	mu.Lock()
	defer mu.Unlock()

	if cfg == nil {
		cfg = &config.LogConfig{}
	}

	w, fileSink, err := buildWriter(cfg)
	if err != nil {
		return err
	}

	if activeSink != nil {
		_ = activeSink.Sync()
		_ = activeSink.Close()
		activeSink = nil
	}
	activeSink = fileSink

	level := logx.ParseLogLevelOr(cfg.Level, logx.LevelInfo)

	var handler slog.Handler
	opts := &slog.HandlerOptions{Level: toSlogLevel(level)}
	if cfg.JSON {
		handler = logx.TraceHandler(slog.NewJSONHandler(w, opts))
	} else {
		handler = logx.TraceHandler(slog.NewTextHandler(w, opts))
	}

	base := logx.NewSlogLogger("rainbow-bridge", logx.WithHandler(handler), logx.WithLevel(level))
	redacted := wrapRedactingLogger(logx.WithFilter(base, logx.FilterKey(
		"password", "secret", "token", "authorization", "cookie",
		"api_key", "access_key", "secret_key", "dsn", "csrf_token",
	)))

	logx.SetDefault(redacted)

	auditBase := logx.NewAuditLogger("rainbow-bridge", logx.WithHandler(handler))
	auditLog = wrapRedactingLogger(logx.WithFilter(auditBase, logx.FilterKey(
		"password", "secret", "token", "authorization", "cookie",
		"api_key", "access_key", "secret_key", "dsn", "csrf_token",
	)))

	bridgeHlog(level, w, cfg.JSON)
	return nil
}

// Audit returns the level-locked Info audit logger with credential redaction.
func Audit() logx.Logger {
	mu.Lock()
	l := auditLog
	mu.Unlock()
	if l == nil {
		return logx.NewAuditLogger("rainbow-bridge")
	}
	return l
}

// Sync flushes any buffered file sink during graceful shutdown.
func Sync() error {
	mu.Lock()
	defer mu.Unlock()
	if activeSink != nil {
		return activeSink.Sync()
	}
	return nil
}

// Close flushes and closes any active file sink.
func Close() error {
	mu.Lock()
	defer mu.Unlock()
	if activeSink == nil {
		return nil
	}
	err := activeSink.Close()
	activeSink = nil
	return err
}

func buildWriter(cfg *config.LogConfig) (io.Writer, sink.Sink, error) {
	output := strings.ToLower(strings.TrimSpace(cfg.Output))
	switch output {
	case "", "stdout", "stderr":
		if output == "stderr" {
			return os.Stderr, nil, nil
		}
		return os.Stdout, nil, nil
	case "file", "both":
		dir := filepath.Dir(cfg.File)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, nil, errors.Wrap(err, "create log directory", "dir", dir)
		}
		maxSize := cfg.MaxSize
		if maxSize <= 0 {
			maxSize = 100
		}
		rot, err := sink.NewRotatingSink(
			cfg.File,
			maxSize,
			sink.WithMaxBackups(cfg.MaxBackups),
			sink.WithMaxAge(cfg.MaxAge),
			sink.WithCompress(cfg.Compress),
		)
		if err != nil {
			return nil, nil, errors.Wrap(err, "create rotating log sink", "file", cfg.File)
		}
		if output == "both" {
			return io.MultiWriter(os.Stdout, rot), rot, nil
		}
		return rot, rot, nil
	default:
		return os.Stdout, nil, nil
	}
}

func bridgeHlog(level logx.Level, w io.Writer, jsonFormat bool) {
	switch level {
	case logx.LevelDebug:
		hlog.SetLevel(hlog.LevelDebug)
	case logx.LevelWarn:
		hlog.SetLevel(hlog.LevelWarn)
	case logx.LevelError:
		hlog.SetLevel(hlog.LevelError)
	default:
		hlog.SetLevel(hlog.LevelInfo)
	}
	if jsonFormat {
		hlog.SetOutput(w)
	} else {
		hlog.SetOutput(w)
	}
}

func toSlogLevel(level logx.Level) slog.Level {
	switch level {
	case logx.LevelDebug:
		return slog.LevelDebug
	case logx.LevelWarn:
		return slog.LevelWarn
	case logx.LevelError:
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// redactingLogger wraps a logx.Logger and scrubs secret patterns in messages via guardx/logredact.
type redactingLogger struct {
	inner logx.Logger
}

func wrapRedactingLogger(l logx.Logger) logx.Logger {
	return redactingLogger{inner: l}
}

func (r redactingLogger) Debug(msg string, kvs ...any) { r.inner.Debug(logredact.Redact(msg), kvs...) }
func (r redactingLogger) Info(msg string, kvs ...any)  { r.inner.Info(logredact.Redact(msg), kvs...) }
func (r redactingLogger) Warn(msg string, kvs ...any)  { r.inner.Warn(logredact.Redact(msg), kvs...) }
func (r redactingLogger) Error(msg string, kvs ...any) { r.inner.Error(logredact.Redact(msg), kvs...) }

func (r redactingLogger) Debugf(format string, args ...any) {
	r.inner.Debug(logredact.Redact(sprintfSafe(format, args...)))
}
func (r redactingLogger) Infof(format string, args ...any) {
	r.inner.Info(logredact.Redact(sprintfSafe(format, args...)))
}
func (r redactingLogger) Warnf(format string, args ...any) {
	r.inner.Warn(logredact.Redact(sprintfSafe(format, args...)))
}
func (r redactingLogger) Errorf(format string, args ...any) {
	r.inner.Error(logredact.Redact(sprintfSafe(format, args...)))
}

func (r redactingLogger) CtxDebug(ctx context.Context, msg string, kvs ...any) {
	r.inner.CtxDebug(ctx, logredact.Redact(msg), kvs...)
}
func (r redactingLogger) CtxInfo(ctx context.Context, msg string, kvs ...any) {
	r.inner.CtxInfo(ctx, logredact.Redact(msg), kvs...)
}
func (r redactingLogger) CtxWarn(ctx context.Context, msg string, kvs ...any) {
	r.inner.CtxWarn(ctx, logredact.Redact(msg), kvs...)
}
func (r redactingLogger) CtxError(ctx context.Context, msg string, kvs ...any) {
	r.inner.CtxError(ctx, logredact.Redact(msg), kvs...)
}
func (r redactingLogger) CtxDebugf(ctx context.Context, format string, args ...any) {
	r.inner.CtxDebug(ctx, logredact.Redact(sprintfSafe(format, args...)))
}
func (r redactingLogger) CtxInfof(ctx context.Context, format string, args ...any) {
	r.inner.CtxInfo(ctx, logredact.Redact(sprintfSafe(format, args...)))
}
func (r redactingLogger) CtxWarnf(ctx context.Context, format string, args ...any) {
	r.inner.CtxWarn(ctx, logredact.Redact(sprintfSafe(format, args...)))
}
func (r redactingLogger) CtxErrorf(ctx context.Context, format string, args ...any) {
	r.inner.CtxError(ctx, logredact.Redact(sprintfSafe(format, args...)))
}

func (r redactingLogger) WithService(service string) logx.Logger {
	return redactingLogger{inner: r.inner.WithService(service)}
}
func (r redactingLogger) WithAttrs(attrs ...logx.Attr) logx.Logger {
	return redactingLogger{inner: r.inner.WithAttrs(attrs...)}
}
func (r redactingLogger) WithGroup(name string) logx.Logger {
	return redactingLogger{inner: r.inner.WithGroup(name)}
}
func (r redactingLogger) WithCtx(ctx context.Context) logx.Logger {
	return redactingLogger{inner: r.inner.WithCtx(ctx)}
}
func (r redactingLogger) SetLevel(level logx.Level) {
	r.inner.SetLevel(level)
}

func sprintfSafe(format string, args ...any) string {
	if len(args) == 0 {
		return format
	}
	return logredact.Redact(fmt.Sprintf(format, args...))
}
