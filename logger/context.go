package logger

import (
	"context"

	"github.com/TomWu-Alchemi/project-framework/internal/logctx"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// nopLogger 是包内复用的 no-op logger，供 WithContext(ctx, nil) 返回，
// 保证链式调用 logger.WithContext(ctx, base).Error(...) 在未初始化时不 panic 且无额外分配。
var nopLogger = zap.NewNop()

// WithRequestID 通过框架统一的 context key 将请求 ID 写入 ctx。
//
// 输入规则：
//   - id 为空或纯空白时，直接返回原 ctx（已有请求 ID 保持不变；ctx 为 nil 时返回 nil）。
//   - id 有效且 ctx 为 nil 时，以 context.Background() 为父上下文写入（防御性兜底，正常调用仍应传入有效 ctx）。
//   - 有效 id 原样存入，strings.TrimSpace 仅用于判断是否纯空白；清洗、校验与响应头/消息头传播由服务入口负责。
func WithRequestID(ctx context.Context, id string) context.Context {
	return logctx.WithRequestID(ctx, id)
}

// RequestID 从 ctx 读取请求 ID。ctx 为 nil 或未写入时返回空字符串。
func RequestID(ctx context.Context) string {
	return logctx.RequestID(ctx)
}

// ContextFields 从 ctx 提取需要附到结构化日志上的关联字段（当前为 request_id）。
// ctx 为 nil 或无关联字段时返回 nil。签名与 ContextFn 一致，可直接用于 GORM 等回调。
func ContextFields(ctx context.Context) []zap.Field {
	return logctx.Fields(ctx)
}

// WithContext 从 ctx 读取关联字段并附到 base 上返回 *zap.Logger。
//
// 契约：
//   - base == nil 时返回包内复用的 no-op logger，链式写日志不 panic。
//   - base 非 nil 且 ctx 无可附加字段（含 ctx == nil）时，直接返回 base。
//   - base 非 nil 且 ctx 有可附加字段时，通过 base.With(...) 返回附带字段的 logger。
//
// 调用方需要判断日志通道是否启用时，应检查 GetLogger() / GetAccessLog() /
// GetRecoveryLog() / GetDalLog() 等 getter 的返回值；WithContext 的返回值用于写日志，
// 启用状态从 getter 获取。
//
// 重复绑定约定：zap 不会对同名字段去重，请从通道原始 logger 调用一次 WithContext，
// 后续传递绑定后的 logger 并通过 .With(...) 附加业务字段；对已绑定 logger 再次调用
// WithContext 会产生重复的 request_id 字段。
func WithContext(ctx context.Context, base *zap.Logger) *zap.Logger {
	if base == nil {
		return nopLogger
	}
	fields := ContextFields(ctx)
	if len(fields) == 0 {
		return base
	}
	return base.With(fields...)
}

// FromContext 返回附带请求上下文字段的默认应用 logger，等价于 WithContext(ctx, GetLogger())。
// 未初始化时返回 no-op logger，直接链式写日志不 panic。
func FromContext(ctx context.Context) *zap.Logger {
	return WithContext(ctx, GetLogger())
}

// mergeContextFields 将框架自动提取的 ctxFields 与调用方 customFields 合并去重。
//
// 规则：按顺序扫描 customFields，遇到第一个 zapcore.NamespaceType 即停止扫描（其后字段
// 落在子命名空间内，不会与顶层关联字段冲突）；同时跳过 zapcore.SkipType 与 Key == "" 的条目。
// 仅当显式且会输出的顶层 customFields 包含同名 Key 时，跳过对应的自动字段。
func mergeContextFields(ctxFields, customFields []zapcore.Field) []zapcore.Field {
	if len(ctxFields) == 0 {
		return customFields
	}
	if len(customFields) == 0 {
		return ctxFields
	}
	merged := make([]zapcore.Field, 0, len(ctxFields)+len(customFields))
	for _, cf := range ctxFields {
		overridden := false
		for _, uf := range customFields {
			if uf.Type == zapcore.NamespaceType {
				break
			}
			if uf.Type == zapcore.SkipType || uf.Key == "" {
				continue
			}
			if uf.Key == cf.Key {
				overridden = true
				break
			}
		}
		if !overridden {
			merged = append(merged, cf)
		}
	}
	return append(merged, customFields...)
}
