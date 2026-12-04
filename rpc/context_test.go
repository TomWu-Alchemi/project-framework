package rpc

import (
	"context"
	"testing"

	"github.com/TomWu-Alchemi/project-framework/logger"
	"github.com/nats-io/nats.go/micro"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const rpcRequestIDHeader = "X-Request-ID"

// assertRequestIDLog 断言 observer 中指定 msg 的日志恰好一条，且带期望的 request_id。
func assertRequestIDLog(t *testing.T, observed *observer.ObservedLogs, wantMessage, wantRequestID string) observer.LoggedEntry {
	t.Helper()
	logs := observed.FilterMessage(wantMessage).All()
	if len(logs) != 1 {
		t.Fatalf("entries with message %q = %d, want 1", wantMessage, len(logs))
	}
	entry := logs[0]
	if got := entry.ContextMap()["request_id"]; got != wantRequestID {
		t.Fatalf("message %q request_id = %#v, want %q (fields=%v)", wantMessage, got, wantRequestID, entry.ContextMap())
	}
	return entry
}

// TestNatsRpcAccessLog_CrossProcessRequestID 模拟 NATS 跨进程传播：
// 发送端把 logger.RequestID(ctx) 写入 X-Request-ID 头（Go 的 context 本身不跨进程），
// 接收端在 natsRpcAccessLog 外层读取消息头并调用 logger.WithRequestID 重建 ctx，
// 最后用实例级 observer logger 验证 access / recovery / fallback 三条日志路径
// 均输出结构化 request_id。
//
// 本用例刻意不调用 logger.Init / InitLoggerWithConfig：所有 logger 均由 observer
// 实例注入，不占用全局 initOnce，也不依赖全局日志初始化顺序。
func TestNatsRpcAccessLog_CrossProcessRequestID(t *testing.T) {
	const requestID = "req-rpc-propagated-1"

	// 发送端：context.Context 不会随消息跨进程，只有请求头能到达接收端。
	// NATS header 大小写敏感，这里按约定原样写入 "X-Request-ID"。
	senderCtx := logger.WithRequestID(t.Context(), requestID)
	wireHeaders := micro.Headers{}
	wireHeaders[rpcRequestIDHeader] = []string{logger.RequestID(senderCtx)}

	// 接收端：在 natsRpcAccessLog 外层读头并建立 ctx。
	receiveCtx := func(headers micro.Headers) context.Context {
		ctx := t.Context()
		if id := headers.Get(rpcRequestIDHeader); id != "" {
			ctx = logger.WithRequestID(ctx, id)
		}
		return ctx
	}

	t.Run("access", func(t *testing.T) {
		core, observed := observer.New(zap.InfoLevel)
		accessLog := zap.New(core)
		var handlerRequestID string
		h := natsRpcAccessLog(
			func(ctx context.Context, req micro.Request) {
				handlerRequestID = logger.RequestID(ctx)
				_ = req.Respond([]byte("ok"))
			},
			func() *zap.Logger { return accessLog },
			func() *zap.Logger { return nil },
			func() *zap.Logger { return nil },
		)
		req := &fakeRequest{subject: "svc.access", headers: wireHeaders}
		h(receiveCtx(req.Headers()), req)

		if handlerRequestID != requestID {
			t.Fatalf("handler request_id = %q, want %q", handlerRequestID, requestID)
		}
		entry := assertRequestIDLog(t, observed, "nats-rpc", requestID)
		if entry.Level != zap.InfoLevel {
			t.Fatalf("access log level = %v, want Info", entry.Level)
		}
	})

	t.Run("recovery", func(t *testing.T) {
		core, observed := observer.New(zap.InfoLevel)
		recoveryLog := zap.New(core)
		fallbackCalled := false
		h := natsRpcAccessLog(
			func(context.Context, micro.Request) { panic("rpc-context-boom") },
			func() *zap.Logger { return nil },
			func() *zap.Logger { return recoveryLog },
			func() *zap.Logger { fallbackCalled = true; return nil },
		)
		req := &fakeRequest{subject: "svc.recovery", headers: wireHeaders}
		h(receiveCtx(req.Headers()), req)

		if fallbackCalled {
			t.Fatal("fallback getter must not be called when recovery logger is non-nil")
		}
		entry := assertRequestIDLog(t, observed, "[Recovery from rpc panic]", requestID)
		if entry.Level != zap.ErrorLevel {
			t.Fatalf("recovery log level = %v, want Error", entry.Level)
		}
		if !req.responded || req.errCode != "500" || req.errDesc != "internal error" {
			t.Fatalf("code=%q desc=%q responded=%v", req.errCode, req.errDesc, req.responded)
		}
	})

	t.Run("fallback when recovery logger is nil", func(t *testing.T) {
		core, observed := observer.New(zap.InfoLevel)
		fallbackLog := zap.New(core)
		h := natsRpcAccessLog(
			func(context.Context, micro.Request) { panic("rpc-context-fallback-boom") },
			func() *zap.Logger { return nil },
			func() *zap.Logger { return nil },
			func() *zap.Logger { return fallbackLog },
		)
		req := &fakeRequest{subject: "svc.fallback", headers: wireHeaders}
		h(receiveCtx(req.Headers()), req)

		entry := assertRequestIDLog(t, observed, "[Recovery from rpc panic]", requestID)
		if entry.Level != zap.ErrorLevel {
			t.Fatalf("fallback recovery log level = %v, want Error", entry.Level)
		}
		if got, _ := entry.ContextMap()["path"].(string); got != "svc.fallback" {
			t.Fatalf("fallback path = %#v, want svc.fallback", entry.ContextMap()["path"])
		}
		if !req.responded || req.errCode != "500" || req.errDesc != "internal error" {
			t.Fatalf("code=%q desc=%q responded=%v", req.errCode, req.errDesc, req.responded)
		}
	})
}
