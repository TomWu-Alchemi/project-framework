// Package logctx 提供 module 内共享的请求上下文日志关联字段存取工具：
// 由 logger / httpclient / rpc / cacheproxy 共用同一套私有 context key，避免 httpclient 等
// 底层包为了读取请求 ID 而反向依赖 logger（进而引入 gin / gorm）。
//
// 该包位于 internal/，仅对本 module 可见，对外统一由 logger 包暴露公开接口。
package logctx

import (
	"context"
	"strings"

	"go.uber.org/zap"
)

// RequestIDFieldKey 是请求 ID 写入结构化日志时使用的框架保留字段名。
const RequestIDFieldKey = "request_id"

type requestIDKey struct{}

// WithRequestID 将请求 ID 写入 ctx。
//
// 输入规则：
//   - id 为空或仅包含空白字符时，直接返回原 ctx（已有请求 ID 保持不变；ctx 为 nil 时返回 nil）。
//   - id 有效且 ctx 为 nil 时，以 context.Background() 为父上下文写入。
//   - 有效 id 原样存入（strings.TrimSpace 仅用于判断是否纯空白），清洗与校验由服务入口负责。
func WithRequestID(ctx context.Context, id string) context.Context {
	if strings.TrimSpace(id) == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID 从 ctx 读取请求 ID。ctx 为 nil 或未写入时返回空字符串。
func RequestID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// Fields 从 ctx 提取结构化日志关联字段。ctx 为 nil 或无关联字段时返回 nil。
func Fields(ctx context.Context) []zap.Field {
	id := RequestID(ctx)
	if id == "" {
		return nil
	}
	return []zap.Field{zap.String(RequestIDFieldKey, id)}
}

// AppendFields 将 ctx 中的结构化日志关联字段追加到 dst 并返回结果；无字段时原样返回 dst。
func AppendFields(dst []zap.Field, ctx context.Context) []zap.Field {
	id := RequestID(ctx)
	if id == "" {
		return dst
	}
	return append(dst, zap.String(RequestIDFieldKey, id))
}
