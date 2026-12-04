# project-framework

要求 **Go 1.26.11** 或更高（见 `go.mod` 的 `go` 行）。下游在默认 `GOTOOLCHAIN=auto` 下会按该版本选取工具链。

变更记录见 [CHANGELOG.md](CHANGELOG.md)；升级前请先阅读其中的「不兼容变更」与「迁移清单」。

代码审查与修复方案：[docs/code-review.md](docs/code-review.md)（含问题清单、分批修复方案与决策记录）。

建议 Init 顺序：先 `logger.InitLogger()`，再 `cacheproxy.Init` / NATS。`CacheContext` 的 TTL 与 refresh offset **小于等于 0 表示使用默认值**（过期 24h、空值 1m、逻辑刷新 10m），不是「永不过期」或「KEEPTTL / 立即回源」；该约定对直接调用 `RedisCache.Set` 同样生效，`httpclient.NewDalHttpClient` 的 `Timeout` 小于等于 0 时回退为 10s，其 `DalLog` 为 nil 表示**不记录任何 DAL 日志**（DAL 日志为全量请求/响应记录，属显式 opt-in：未注入时不产生日志、不占用全局日志通道）。访问日志仍打 header/body/query，过大截断为 256KiB；`Content-Type` 缺失或非法（`mime.ParseMediaType` 报错）时 body 以 `[filtered len=N]` 占位（`N` 为原始长度，截断时按 `Content-Length` 尽量还原，长度未知则退化为已读下界）；未识别 `Content-Type`（如 multipart/form-data、text/*）保持原文记录，但写入日志前统一做「未掩码 password 兜底检测」，命中即改为 `[filtered len=N]` 占位（判据覆盖带引号 key `"password":"值"`、无引号 key `password:"值"` / `password: 值`、form/query `password=值`、multipart `name = "password"` / `name='password'`（`=` 两侧可带空白、单双引号均可）；取值恰为 `******` 或无可判定值时不占位）。访问日志 `body_size` 恒为原始 body 长度（截断时按 `Content-Length` 还原、长度未知则为已读下界），与 `body_truncated`（是否在读取阶段被截断）语义解耦。`logger.InitLoggerWithConfig` 可配置 JSON 编码、目录、info/error/access/panic 是否同时写 stdout、lumberjack Compress、`DisableCaller`（关掉文件:行号以省掉每条日志的栈回溯），以及 `BufferSize` / `BufferFlushInterval`（文件侧内存缓冲：零值默认关闭、即同步写；只缓冲 lumberjack 文件侧，stdout 始终同步；`BufferFlushInterval` 零值回退 100ms（本库语义）；打开后进程崩溃可能丢失缓冲区）。`InitLogger()` 行为不变。热路径可用 `logger.GetLogger()` 打 `zap.Field`。`cacheproxy.WithLogger` 可为代理注入 `*zap.Logger`（nil 表示继续使用全局 logger）。已取消的 `GetHit` 调用方立即返回，不再等待共享回源结束；回源仍会跑完以服务同 key 的其他等待者。

容器可用 `logger.Init(logger.InitConfig{JSON: true})` 将 info、error、access、panic 和 DAL 日志统一以 JSON 格式写入 stdout。`InitConfig.Output` 和 `InitConfig.Channels` 支持按类别选择 stdout、文件或双写。可通过 `FileConfig` 配置文件大小、备份保留、压缩、缓冲和整点轮转。分布式锁可通过 `util/distlock` 使用调用方的 Redis 客户端，接入示例与配置说明见 [技术方案](docs/logger-and-distlock.md)。

## 日志请求上下文（request_id）

框架通过统一的 context key 存取请求 ID：业务、访问、Recovery、DAL、GORM、NATS RPC 与缓存代理日志在 `ctx` 含请求 ID 时都会自动输出 `request_id`，便于在日志平台用单个 ID 串联全链路。接口定义见 [logger/context.go](logger/context.go)：

| API | 说明 |
| --- | --- |
| `logger.WithRequestID(ctx, id)` | 将请求 ID 写入 `ctx`。`id` 为空或纯空白时直接返回原 `ctx`（已有 ID 不被覆盖）；有效 ID 原样存入（`strings.TrimSpace` 仅用于判空，不清洗）；`ctx == nil` 且 ID 有效时以 `context.Background()` 兜底。 |
| `logger.RequestID(ctx)` | 读取请求 ID；`ctx == nil` 或未设置时返回 `""`。 |
| `logger.ContextFields(ctx)` | 提取 `[]zap.Field`（当前仅 `request_id`）；无关联字段返回 `nil`。签名与 `logger.ContextFn` 一致，可直接作为 GORM `Logger.Context` 回调。 |
| `logger.WithContext(ctx, base)` | 从 `ctx` 提取字段并 `base.With(...)`；`base == nil` 返回包内复用的 no-op logger，`ctx` 无字段时原样返回 `base`。仅用于写日志；判断通道是否启用请检查 `GetLogger()` / `GetAccessLog()` / `GetRecoveryLog()` / `GetDalLog()`。 |
| `logger.FromContext(ctx)` | 等价于 `WithContext(ctx, GetLogger())`，用于业务应用日志；未初始化时返回 no-op logger，不 panic。 |

请求 ID 的校验、生成与响应头传播由服务入口负责，并在入口写入一次 `ctx`：

```go
func RequestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-ID") // 按业务规则校验或生成
		c.Request = c.Request.WithContext(logger.WithRequestID(c.Request.Context(), id))
		c.Header("X-Request-ID", logger.RequestID(c.Request.Context()))
		c.Next()
	}
}

func handler(c *gin.Context) {
	ctx := c.Request.Context()
	logger.FromContext(ctx).Info("biz event", zap.String("order_no", orderNo))
	// GORM / DalHttpClient / cacheproxy 等适配器接收 ctx 后自动附加 request_id
}
```

`context.Context` 不随 NATS 消息跨进程传播：发送端应把 `logger.RequestID(ctx)` 写入约定消息头（如 `X-Request-ID`），接收端在 `NatsRpcAccessLog` **外层**读取并校验后调用 `logger.WithRequestID` 重建 `ctx`，再交给 `NatsRpcAccessLog`。框架不会自动传播该消息头，`DalHttpClient` 也不会自动写入出站 `X-Request-ID` 头。

### 重复绑定约定

zap 不会对同名字段去重。每个通道的原始 logger 只调用一次 `WithContext`（或在入口调用一次 `FromContext` 后复用该 logger），后续业务字段通过 `.With(...)` 附加；对已绑定 logger 再次调用 `WithContext` 会输出重复的 `"request_id"`。同理，不要把 `request_id` 提前 `.With(...)` 绑到传给 GORM、`DalHttpClient`、`NatsRpcAccessLog`、`CacheProxy` 等适配器的 logger 上——适配器会从 `ctx` 自动注入。

```go
// 通道原始 logger 只绑定一次 request_id；后续业务字段用 .With(...) 追加。
ctxLog := logger.WithContext(ctx, logger.GetLogger())
ctxLog.Info("order created", zap.String("order_no", orderNo))
ctxLog.With(zap.String("step", "notify")).Info("order notified")

// 自定义适配器：把 ContextFields 追加到当次字段，避免每条日志克隆 logger。
fields = append(fields, logger.ContextFields(ctx)...)
```

### Gin 中间件顺序

推荐注册顺序为 **RequestID → Ginzap → Recovery**：

```go
// 需先完成 logger.Init 初始化，再注册中间件（未初始化时 GetAccessLog/GetRecoveryLog 返回的 typed nil 会触发中间件空指针 panic）。
if err := logger.Init(logger.InitConfig{JSON: true}); err != nil {
	return err
}
r := gin.New()
r.Use(RequestIDMiddleware()) // 业务提供：生成/校验请求 ID，写入 ctx 并回传响应头
r.Use(logger.Ginzap(logger.GetAccessLog(), time.RFC3339, true))
r.Use(logger.RecoveryWithZap(logger.GetRecoveryLog(), true))
```

`GinzapWithConfig` 在 `c.Next()` 之后从 `c.Request.Context()` 提取字段，因此请求 ID 中间件即使注册在 `Ginzap` 之后也能取到 `request_id`；`RecoveryWithZap` 则在 panic 发生时就地读取 `ctx`，按上述顺序注册可确保 panic 日志与随后的 500 访问日志都携带 `request_id`（Recovery 位于 Ginzap 内层，panic 收敛后 Ginzap 仍会写访问日志）。

### 最低日志级别

`logger.InitConfig.Level` 控制业务日志（`info` / `error` 通道）的最低输出级别，取值为 `logger.LevelDebug` / `LevelInfo` / `LevelWarn` / `LevelError`。**零值等价于 `LevelInfo`**：不显式配置时不再输出 `Debug` 级业务日志，需要调试日志须显式设置 `Level: logger.LevelDebug`。非法值由 `Init` 返回 error，且不消耗 `initOnce`，修正后可重试。

```go
err := logger.Init(logger.InitConfig{JSON: true, Level: logger.LevelDebug})
```

级别仅作用于业务 logger，`access` / `panic` / `dal` 通道保持最低 `Info`；旧入口 `InitLogger()` / `InitLoggerWithConfig()` 无 `Level` 字段，保持原有 `Debug` 行为。

### 框架保留的顶层字段

业务结构化字段不得复用以下顶层 key：

- `channel`：五类日志（`info` / `error` / `access` / `panic` / `dal`）在全部输出模式（stdout / file / both，JSON / Console）下自动携带。`< Warn` 的业务日志归 `info`，`>= Warn` 归 `error`。业务自己的「渠道」字段请改用 `biz_channel` / `lead_channel` 等名称，否则同一 JSON 会出现重复 key，采集端可能归错通道。
- `request_id`：`ctx` 含请求 ID 时由框架自动输出；不要在业务字段或传入适配器的 logger 上重复绑定（见「重复绑定约定」）。

## 缓存约定与前提

缓存补充约定：`cacheproxy.Init` 返回 `error`（`rdb == nil` 为 `ErrNilRedis`；重复合法 Init 为 `ErrAlreadyInitialized`），须检查返回值。`cacheproxy.Init(rdb, cacheproxy.WithFetchTimeout(d))` 可配置回源超时（默认 5s，`<= 0` 回退默认值）；超时的保证是「回源 ctx 携带 deadline 并传递到 getter」（无法强制中断不尊重 ctx 的 getter），超时后同一 key 的 singleflight 等待者会一并收到 `context.DeadlineExceeded`。Redis 中无法解析的缓存值按未命中处理并回源重写（自愈），同时输出 Warn 日志（含 key 与原始数据字节数，不含原始内容；每次降级均记录，不做限流）；同一 key 的过期刷新同时最多一个 goroutine；getter 的 panic 会在回源层收敛为 error 返回，不会击穿调用方。

key 命名前提：singleflight 以**缓存 key 本身**为回源合并键——不同业务模块若共用同一 key 字符串、注入不同 getter，会互相加入对方的在途回源并拿到对方的数据，且互相覆盖缓存。key 必须按数据源全局唯一（建议命名空间化，如 `biz1:user:123`）。

时钟前提：逻辑过期（`IsExpire`）基于写入方时间戳（`Ctime` 序列化进 Redis）与读取方本地时钟比较，多机部署需保证 NTP 时钟同步；机器间时钟偏差会直接影响刷新判定与旧值返回时长。
