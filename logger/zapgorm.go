package logger

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/TomWu-Alchemi/project-framework/internal/logutil"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type ContextFn func(ctx context.Context) []zapcore.Field

type Logger struct {
	ZapLogger                 *zap.Logger
	LogLevel                  gormlogger.LogLevel
	SlowThreshold             time.Duration
	SkipCallerLookup          bool
	IgnoreRecordNotFoundError bool
	Context                   ContextFn
}

func NewGormLogger(zapLogger *zap.Logger) Logger {
	if zapLogger == nil {
		zapLogger = zap.NewNop()
	}
	return Logger{
		ZapLogger:                 zapLogger,
		LogLevel:                  gormlogger.Warn,
		SlowThreshold:             100 * time.Millisecond,
		SkipCallerLookup:          false,
		IgnoreRecordNotFoundError: true,
		Context:                   nil,
	}
}

func (l Logger) SetAsDefault() {
	gormlogger.Default = l
}

func (l Logger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return Logger{
		ZapLogger:                 l.ZapLogger,
		SlowThreshold:             l.SlowThreshold,
		LogLevel:                  level,
		SkipCallerLookup:          l.SkipCallerLookup,
		IgnoreRecordNotFoundError: l.IgnoreRecordNotFoundError,
		Context:                   l.Context,
	}
}

func (l Logger) Info(ctx context.Context, str string, args ...interface{}) {
	if l.LogLevel < gormlogger.Info {
		return
	}
	l.logger(ctx).Sugar().Infof(str, args...)
}

func (l Logger) Warn(ctx context.Context, str string, args ...interface{}) {
	if l.LogLevel < gormlogger.Warn {
		return
	}
	l.logger(ctx).Sugar().Warnf(str, args...)
}

func (l Logger) Error(ctx context.Context, str string, args ...interface{}) {
	if l.LogLevel < gormlogger.Error {
		return
	}
	l.logger(ctx).Sugar().Errorf(str, args...)
}

func (l Logger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if l.LogLevel <= 0 {
		return
	}
	elapsed := time.Since(begin)
	logErr := err != nil && l.LogLevel >= gormlogger.Error &&
		(!l.IgnoreRecordNotFoundError || !errors.Is(err, gorm.ErrRecordNotFound))
	logSlow := l.SlowThreshold != 0 && elapsed > l.SlowThreshold && l.LogLevel >= gormlogger.Warn
	logAll := l.LogLevel >= gormlogger.Info
	if !logErr && !logSlow && !logAll {
		return
	}
	logger := l.traceLogger(0)
	var lvl zapcore.Level
	switch {
	case logErr:
		lvl = zapcore.ErrorLevel
	case logSlow:
		lvl = zapcore.WarnLevel
	default:
		lvl = zapcore.InfoLevel
	}
	ce := logger.Check(lvl, "trace")
	if ce == nil {
		return
	}
	sql, rows := fc()
	ctxFields := l.contextFields(ctx)
	fields := make([]zap.Field, 0, 6+len(ctxFields))
	if logErr {
		fields = append(fields, zap.Error(err))
	}
	fields = append(fields, zap.Duration("elapsed", elapsed), zap.Int64("rows", rows))
	fields = append(fields, logutil.ZapTruncatedString("sql", sql)...)
	fields = append(fields, ctxFields...)
	ce.Write(fields...)
}

var (
	gormPackage    = filepath.Join("gorm.io", "gorm")
	zapgormPackage = filepath.Join("github.com", "TomWu-Alchemi", "project-framework", "logger")
)

func (l Logger) contextFields(ctx context.Context) []zapcore.Field {
	ctxFields := ContextFields(ctx)
	if l.Context == nil {
		return ctxFields
	}
	return mergeContextFields(ctxFields, l.Context(ctx))
}

func (l Logger) logger(ctx context.Context) *zap.Logger {
	logger := l.traceLogger(1)
	if fields := l.contextFields(ctx); len(fields) > 0 {
		logger = logger.With(fields...)
	}
	return logger
}

func (l Logger) traceLogger(extraSkip int) *zap.Logger {
	logger := l.ZapLogger
	if logger == nil {
		logger = zap.NewNop()
	}

	if l.SkipCallerLookup {
		return logger
	}

	for i := 2; i < 15; i++ {
		_, file, _, ok := runtime.Caller(i)
		switch {
		case !ok:
		case strings.HasSuffix(file, "_test.go"):
		case strings.Contains(file, gormPackage):
		case strings.Contains(file, zapgormPackage):
		case strings.HasSuffix(file, "zapgorm.go"):
		default:
			return logger.WithOptions(zap.AddCallerSkip(i - extraSkip))
		}
	}
	return logger
}
