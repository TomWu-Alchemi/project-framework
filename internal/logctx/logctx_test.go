package logctx

import (
	"context"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// assertStringField 断言 zap 字段为期望的字符串键值对。
func assertStringField(t *testing.T, f zap.Field, wantKey, wantValue string) {
	t.Helper()
	if f.Type != zapcore.StringType || f.Key != wantKey || f.String != wantValue {
		t.Fatalf("field = %+v (type=%v), want key=%q value=%q", f, f.Type, wantKey, wantValue)
	}
}

// WithRequestID(nil, valid id) 以 context.Background() 为父上下文写入。
func TestWithRequestID_NilContext(t *testing.T) {
	ctx := WithRequestID(nil, "req-1")
	if ctx == nil {
		t.Fatal("WithRequestID(nil, valid id) must not return nil")
	}
	if got := RequestID(ctx); got != "req-1" {
		t.Fatalf("RequestID = %q, want %q", got, "req-1")
	}
}

// 空/纯空白 ID 直接返回原 ctx（nil 仍为 nil），RequestID(nil) 为空串。
func TestWithRequestID_EmptyIDOnNilContext(t *testing.T) {
	for _, id := range []string{"", "   \t\n "} {
		if got := WithRequestID(nil, id); got != nil {
			t.Fatalf("WithRequestID(nil, %q) = %#v, want nil", id, got)
		}
	}
	if got := RequestID(nil); got != "" {
		t.Fatalf("RequestID(nil) = %q, want empty", got)
	}
}

// 已有 request_id 时，空/纯空白 ID 不覆盖，且返回原 ctx。
func TestWithRequestID_EmptyIDPreservesExisting(t *testing.T) {
	base := WithRequestID(context.Background(), "req-1")
	for _, id := range []string{"", "   "} {
		got := WithRequestID(base, id)
		if got != base {
			t.Fatalf("WithRequestID(ctx, %q) must return original ctx", id)
		}
		if requestID := RequestID(got); requestID != "req-1" {
			t.Fatalf("RequestID after WithRequestID(ctx, %q) = %q, want req-1", id, requestID)
		}
	}
}

// 有效 ID 覆盖已有 request_id，且不修改原 ctx。
func TestWithRequestID_ValidIDOverrides(t *testing.T) {
	base := WithRequestID(context.Background(), "req-1")
	got := WithRequestID(base, "req-2")
	if requestID := RequestID(got); requestID != "req-2" {
		t.Fatalf("RequestID = %q, want req-2", requestID)
	}
	if requestID := RequestID(base); requestID != "req-1" {
		t.Fatalf("original ctx RequestID = %q, want req-1", requestID)
	}
}

// TrimSpace 仅用于判空：有效 ID 的前后空白原样保留。
func TestWithRequestID_KeepsWhitespaceVerbatim(t *testing.T) {
	const id = " req-keep "
	ctx := WithRequestID(context.Background(), id)
	if got := RequestID(ctx); got != id {
		t.Fatalf("RequestID = %q, want %q (trim 仅用于判空)", got, id)
	}
	fields := Fields(ctx)
	if len(fields) != 1 {
		t.Fatalf("Fields len = %d, want 1", len(fields))
	}
	assertStringField(t, fields[0], RequestIDFieldKey, id)
}

// Fields(nil) 与无 request_id 的 ctx 均返回 nil。
func TestFields_NoRequestID(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"nil":        nil,
		"background": context.Background(),
		"empty id":   WithRequestID(nil, "  "),
	} {
		if fields := Fields(ctx); fields != nil {
			t.Fatalf("%s: Fields = %#v, want nil", name, fields)
		}
	}
}

// 无 request_id 时 AppendFields 原样返回 dst（不分配、不改写）。
func TestAppendFields_NoRequestIDReturnsDst(t *testing.T) {
	dst := []zap.Field{zap.String("key", "value")}
	got := AppendFields(dst, context.Background())
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1", len(got))
	}
	if &got[0] != &dst[0] {
		t.Fatal("AppendFields must return dst unchanged when ctx has no request ID")
	}
	assertStringField(t, got[0], "key", "value")
}

// 有 request_id 时 AppendFields 追加 request_id，并保留已有字段。
func TestAppendFields_WithRequestID(t *testing.T) {
	ctx := WithRequestID(context.Background(), "req-append")
	dst := []zap.Field{zap.String("key", "value")}
	got := AppendFields(dst, ctx)
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	assertStringField(t, got[0], "key", "value")
	assertStringField(t, got[1], RequestIDFieldKey, "req-append")

	// nil dst 同样可追加。
	only := AppendFields(nil, ctx)
	if len(only) != 1 {
		t.Fatalf("AppendFields(nil) len = %d, want 1", len(only))
	}
	assertStringField(t, only[0], RequestIDFieldKey, "req-append")
}
