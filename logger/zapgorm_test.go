package logger

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TomWu-Alchemi/project-framework/internal/logutil"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestNewGormLogger_IgnoreRecordNotFound(t *testing.T) {
	l := NewGormLogger(zap.NewNop())
	if !l.IgnoreRecordNotFoundError {
		t.Fatal("IgnoreRecordNotFoundError should default to true")
	}
}

func TestGormLogger_InfoUsesInfoLevel(t *testing.T) {
	buf := &bytes.Buffer{}
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = ""
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(buf), zapcore.DebugLevel)
	l := NewGormLogger(zap.New(core))
	l.LogLevel = gormlogger.Info
	l.Info(context.Background(), "hello %s", "world")
	out := buf.String()
	if !strings.Contains(out, `"level":"info"`) {
		t.Fatalf("want info log, got %s", out)
	}
	if !strings.Contains(out, "hello world") {
		t.Fatalf("missing message: %s", out)
	}
}

func TestGormLogger_TraceInfoUsesInfo(t *testing.T) {
	buf := &bytes.Buffer{}
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = ""
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(buf), zapcore.DebugLevel)
	l := NewGormLogger(zap.New(core))
	l.LogLevel = gormlogger.Info
	l.SlowThreshold = time.Hour
	l.Trace(t.Context(), time.Now(), func() (string, int64) { return "select 1", 1 }, nil)
	out := buf.String()
	if !strings.Contains(out, `"level":"info"`) {
		t.Fatalf("want info trace, got %s", out)
	}
	if strings.Contains(out, `"level":"debug"`) {
		t.Fatalf("trace should not use debug: %s", out)
	}
}

func TestNewGormLogger_NilZapNoPanic(t *testing.T) {
	NewGormLogger(nil).Info(t.Context(), "hello %s", "world")
}

// traceBufferLogger 构造一个把 JSON 日志写入 buf 的 Logger（默认 Warn /
// 100ms / IgnoreRecordNotFoundError=true），供 P-6 的 Trace 分支用例复用。
func traceBufferLogger(buf *bytes.Buffer) Logger {
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = ""
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(buf), zapcore.DebugLevel)
	return NewGormLogger(zap.New(core))
}

// P-6-a：默认 Warn 级别下快速成功 SQL 不打任何日志，且配置的 Context 回调
// 与 fc 都不应被调用。修复前 Trace 在 switch 之前无条件执行 l.logger(ctx)，
// 会触发 Context 回调并使本断言失败；修复后提前返回，二者均为零调用。
func TestGormLogger_TraceWarnFastSkipsLoggerAndContext(t *testing.T) {
	buf := &bytes.Buffer{}
	l := traceBufferLogger(buf)

	var contextCalls int32
	l.Context = func(context.Context) []zapcore.Field {
		atomic.AddInt32(&contextCalls, 1)
		return nil
	}
	fcCalled := false
	l.Trace(context.Background(), time.Now(), func() (string, int64) {
		fcCalled = true
		return "SELECT 1", 1
	}, nil)

	if out := buf.String(); out != "" {
		t.Fatalf("fast successful SQL at Warn must log nothing, got: %s", out)
	}
	if n := atomic.LoadInt32(&contextCalls); n != 0 {
		t.Fatalf("Context callback must not run when nothing is logged, got %d call(s)", n)
	}
	if fcCalled {
		t.Fatal("fc must not run when nothing is logged")
	}
}

// P-6-b：Warn 级别 + 慢查询（elapsed > SlowThreshold）→ 打 Warn 日志。
func TestGormLogger_TraceWarnSlowQueryLogs(t *testing.T) {
	buf := &bytes.Buffer{}
	l := traceBufferLogger(buf)
	l.SlowThreshold = time.Millisecond

	l.Trace(context.Background(), time.Now().Add(-time.Hour), func() (string, int64) {
		return "SELECT slow", 3
	}, nil)

	out := buf.String()
	if !strings.Contains(out, `"level":"warn"`) {
		t.Fatalf("want warn trace, got %s", out)
	}
	if !strings.Contains(out, "SELECT slow") {
		t.Fatalf("missing sql: %s", out)
	}
}

// P-6-c：Warn 级别 + gorm.ErrRecordNotFound → 忽略不打。
// 追加覆盖：Error 级别下 ErrRecordNotFound 仍被 IgnoreRecordNotFoundError
// 忽略（Warn 级别下 Error 分支本就不可达，此断言才真正经过该开关）。
func TestGormLogger_TraceRecordNotFoundIgnored(t *testing.T) {
	buf := &bytes.Buffer{}
	l := traceBufferLogger(buf)
	l.Trace(context.Background(), time.Now(), func() (string, int64) {
		return "SELECT 1", 0
	}, gorm.ErrRecordNotFound)
	if out := buf.String(); out != "" {
		t.Fatalf("ErrRecordNotFound at Warn must be ignored, got: %s", out)
	}

	buf.Reset()
	l.LogLevel = gormlogger.Error
	l.Trace(context.Background(), time.Now(), func() (string, int64) {
		return "SELECT 1", 0
	}, gorm.ErrRecordNotFound)
	if out := buf.String(); out != "" {
		t.Fatalf("ErrRecordNotFound must be ignored via IgnoreRecordNotFoundError, got: %s", out)
	}
}

// P-6-d：Error 级别 + 真实错误 → Error 日志。
func TestGormLogger_TraceErrorLevelRealErrorLogs(t *testing.T) {
	buf := &bytes.Buffer{}
	l := traceBufferLogger(buf)
	l.LogLevel = gormlogger.Error

	l.Trace(context.Background(), time.Now(), func() (string, int64) {
		return "UPDATE t", 0
	}, errors.New("boom"))

	out := buf.String()
	if !strings.Contains(out, `"level":"error"`) {
		t.Fatalf("want error trace, got %s", out)
	}
	if !strings.Contains(out, "boom") || !strings.Contains(out, "UPDATE t") {
		t.Fatalf("missing error/sql fields: %s", out)
	}
}

func TestGormLogger_RequestIDOnInfoWarnErrorTrace(t *testing.T) {
	const reqID = "req-gorm-1"
	ctx := WithRequestID(t.Context(), reqID)

	t.Run("Info", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Info
		l.Info(ctx, "hello %s", "info")

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if m["level"] != "info" || m["msg"] != "hello info" {
			t.Fatalf("unexpected Info log: %v", m)
		}
	})

	t.Run("Warn", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Warn
		l.Warn(ctx, "hello %s", "warn")

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if m["level"] != "warn" || m["msg"] != "hello warn" {
			t.Fatalf("unexpected Warn log: %v", m)
		}
	})

	t.Run("Error", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Error
		l.Error(ctx, "hello %s", "err")

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if m["level"] != "error" || m["msg"] != "hello err" {
			t.Fatalf("unexpected Error log: %v", m)
		}
	})

	t.Run("Trace_Info", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Info
		l.SlowThreshold = time.Hour
		l.Trace(ctx, time.Now(), func() (string, int64) { return "SELECT 1", 1 }, nil)

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if m["level"] != "info" || m["msg"] != "trace" || m["sql"] != "SELECT 1" {
			t.Fatalf("unexpected Trace Info log: %v", m)
		}
	})

	t.Run("Trace_WarnSlow", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Warn
		l.SlowThreshold = time.Millisecond
		l.Trace(ctx, time.Now().Add(-time.Hour), func() (string, int64) { return "SELECT slow", 2 }, nil)

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if m["level"] != "warn" || m["msg"] != "trace" || m["sql"] != "SELECT slow" {
			t.Fatalf("unexpected Trace Warn log: %v", m)
		}
	})

	t.Run("Trace_Error", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Error
		l.Trace(ctx, time.Now(), func() (string, int64) { return "UPDATE t", 0 }, errors.New("db fail"))

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if m["level"] != "error" || m["msg"] != "trace" || m["sql"] != "UPDATE t" {
			t.Fatalf("unexpected Trace Error log: %v", m)
		}
	})

	t.Run("Trace_FastQueryStillSkipsCallbacksWithRequestID", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		var ctxCalls atomic.Int32
		l.Context = func(context.Context) []zapcore.Field {
			ctxCalls.Add(1)
			return nil
		}
		fcCalled := false
		l.Trace(ctx, time.Now(), func() (string, int64) {
			fcCalled = true
			return "SELECT 1", 1
		}, nil)
		if buf.Len() != 0 || ctxCalls.Load() != 0 || fcCalled {
			t.Fatalf("fast SQL at Warn must skip logging & callbacks, out=%q ctxCalls=%d fcCalled=%v", buf.String(), ctxCalls.Load(), fcCalled)
		}
	})

	t.Run("LogMode_PreservesContextAndRequestID", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.Context = func(context.Context) []zapcore.Field {
			return []zapcore.Field{zap.String("run_id", "run-mode")}
		}
		infoLogger := l.LogMode(gormlogger.Info)
		infoLogger.Info(ctx, "mode-info")

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if m["run_id"] != "run-mode" || m["msg"] != "mode-info" {
			t.Fatalf("unexpected LogMode log: %v", m)
		}
	})

	t.Run("WithoutRequestID_OmitsField", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Info
		l.Info(context.Background(), "plain-info")
		line := strings.TrimSpace(buf.String())
		if n := topLevelJSONKeyCount(t, line, "request_id"); n != 0 {
			t.Fatalf("expected 0 request_id keys, got %d (line=%s)", n, line)
		}
	})
}

func TestGormLogger_ContextMergeAndDedup(t *testing.T) {
	const autoReqID = "req-gorm-auto"
	ctx := WithRequestID(t.Context(), autoReqID)

	cases := []struct {
		name       string
		fields     []zapcore.Field
		wantReqID  string
		wantRunID  string
		wantMetaID string
	}{
		{
			name:      "top_level_override",
			fields:    []zapcore.Field{zap.String("request_id", "req-gorm-override"), zap.String("run_id", "run-1")},
			wantReqID: "req-gorm-override",
			wantRunID: "run-1",
		},
		{
			name:      "coexist_non_conflicting",
			fields:    []zapcore.Field{zap.String("run_id", "run-2")},
			wantReqID: autoReqID,
			wantRunID: "run-2",
		},
		{
			name:       "namespace_meta_first",
			fields:     []zapcore.Field{zap.Namespace("meta"), zap.String("request_id", "req-gorm-meta")},
			wantReqID:  autoReqID,
			wantMetaID: "req-gorm-meta",
		},
		{
			name:       "top_field_then_namespace_meta",
			fields:     []zapcore.Field{zap.String("run_id", "run-3"), zap.Namespace("meta"), zap.String("request_id", "req-gorm-meta")},
			wantReqID:  autoReqID,
			wantRunID:  "run-3",
			wantMetaID: "req-gorm-meta",
		},
		{
			name:      "skip_only",
			fields:    []zapcore.Field{zap.Skip()},
			wantReqID: autoReqID,
		},
		{
			name:      "skip_and_custom_field",
			fields:    []zapcore.Field{zap.Skip(), zap.String("run_id", "run-4")},
			wantReqID: autoReqID,
			wantRunID: "run-4",
		},
		{
			name:      "skip_then_override",
			fields:    []zapcore.Field{zap.Skip(), zap.String("request_id", "req-gorm-skip-override")},
			wantReqID: "req-gorm-skip-override",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			check := func(mode string, emit func(Logger)) {
				buf := &bytes.Buffer{}
				l := traceBufferLogger(buf)
				l.LogLevel = gormlogger.Info
				l.SlowThreshold = time.Hour
				fields := tc.fields
				l.Context = func(context.Context) []zapcore.Field { return fields }
				emit(l)

				line := strings.TrimSpace(buf.String())
				m := assertSingleRequestID(t, line, tc.wantReqID)
				if tc.wantRunID != "" && m["run_id"] != tc.wantRunID {
					t.Fatalf("%s run_id = %#v, want %q (line=%s)", mode, m["run_id"], tc.wantRunID, line)
				}
				if tc.wantMetaID != "" {
					meta, ok := m["meta"].(map[string]any)
					if !ok || meta["request_id"] != tc.wantMetaID {
						t.Fatalf("%s meta.request_id = %#v, want %q (line=%s)", mode, m["meta"], tc.wantMetaID, line)
					}
				}
			}

			check("Info", func(l Logger) {
				l.Info(ctx, "gorm-info")
			})
			check("Trace", func(l Logger) {
				l.Trace(ctx, time.Now(), func() (string, int64) { return "SELECT 1", 1 }, nil)
			})
		})
	}
}

func TestGormLogger_TraceSQLTruncation(t *testing.T) {
	const reqID = "req-gorm-sql"
	ctx := WithRequestID(t.Context(), reqID)

	t.Run("exact_max_bytes_not_truncated", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Info
		l.SlowThreshold = time.Hour

		exactSQL := strings.Repeat("a", logutil.MaxLogBytes)
		l.Trace(ctx, time.Now(), func() (string, int64) { return exactSQL, 1 }, nil)

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if truncated, ok := m["sql_truncated"].(bool); !ok || truncated {
			t.Fatalf("sql_truncated = %#v, want false", m["sql_truncated"])
		}
		if size, ok := m["sql_size"].(float64); !ok || int(size) != len(exactSQL) {
			t.Fatalf("sql_size = %#v, want %d", m["sql_size"], len(exactSQL))
		}
		if gotSQL, _ := m["sql"].(string); gotSQL != exactSQL {
			t.Fatalf("sql length = %d, want exact %d", len(gotSQL), len(exactSQL))
		}
	})

	t.Run("over_256KiB_truncated_with_metadata", func(t *testing.T) {
		buf := &bytes.Buffer{}
		l := traceBufferLogger(buf)
		l.LogLevel = gormlogger.Error

		overSQL := "SELECT '" + strings.Repeat("x", logutil.MaxLogBytes+512) + "'"
		l.Trace(ctx, time.Now(), func() (string, int64) { return overSQL, 0 }, errors.New("query failed"))

		m := assertSingleRequestID(t, strings.TrimSpace(buf.String()), reqID)
		if truncated, ok := m["sql_truncated"].(bool); !ok || !truncated {
			t.Fatalf("sql_truncated = %#v, want true", m["sql_truncated"])
		}
		if size, ok := m["sql_size"].(float64); !ok || int(size) != len(overSQL) {
			t.Fatalf("sql_size = %#v, want %d", m["sql_size"], len(overSQL))
		}
		gotSQL, ok := m["sql"].(string)
		if !ok || len(gotSQL) != logutil.MaxLogBytes || gotSQL != overSQL[:logutil.MaxLogBytes] {
			t.Fatalf("truncated sql length = %d, want %d", len(gotSQL), logutil.MaxLogBytes)
		}
	})
}

func TestGormLogger_InfoWarnErrorCallerMatchesBaseline(t *testing.T) {
	buf := &bytes.Buffer{}
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = ""
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(buf), zapcore.DebugLevel)
	l := NewGormLogger(zap.New(core, zap.AddCaller()))
	l.LogLevel = gormlogger.Info

	ctx := WithRequestID(context.Background(), "req-caller")
	l.Info(ctx, "info msg")
	l.Warn(ctx, "warn msg")
	l.Error(ctx, "error msg")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines, got %d: %s", len(lines), buf.String())
	}
	// traceLogger 跳过 *_test.go，在测试进程中基线记录为 tRunner 之上的 runtime 入口帧；
	// 锁住具体帧前缀，防止 extraSkip 偏移后落到其它帧。
	for _, line := range lines {
		if strings.Contains(line, "zapgorm.go") {
			t.Fatalf("caller must not point to zapgorm.go: %s", line)
		}
		if !strings.Contains(line, `"caller":"runtime/asm_`) {
			t.Fatalf("caller must match baseline runtime frame, got: %s", line)
		}
	}
}

func TestGormLogger_TraceSkipsFcAndContextWhenLevelFiltered(t *testing.T) {
	buf := &bytes.Buffer{}
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = ""
	// zap core 仅允许 ErrorLevel，GORM LogLevel 为 Info：慢查询 Warn 应被 zap.Check 过滤，不触发 fc 与 Context。
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(buf), zapcore.ErrorLevel)
	var contextCalls atomic.Int32
	l := NewGormLogger(zap.New(core))
	l.LogLevel = gormlogger.Info
	l.SlowThreshold = time.Millisecond
	l.Context = func(context.Context) []zapcore.Field {
		contextCalls.Add(1)
		return nil
	}

	var fcCalled atomic.Bool
	l.Trace(context.Background(), time.Now().Add(-time.Second), func() (string, int64) {
		fcCalled.Store(true)
		return "SELECT 1", 1
	}, nil)

	if buf.Len() != 0 {
		t.Fatalf("filtered trace must log nothing, got: %s", buf.String())
	}
	if fcCalled.Load() {
		t.Fatal("fc must not be called when zapcore filters out the level")
	}
	if contextCalls.Load() != 0 {
		t.Fatalf("Context must not be called when zapcore filters out the level, got %d", contextCalls.Load())
	}
}
