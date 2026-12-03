# Framework 日志配置、Redis 分布式锁与 Go 升级技术方案

本文记录 Framework **v0.0.6**（2026-12-03）的日志配置重构、Redis 分布式锁迁入和 Go 1.26.11 升级的设计与验收。

外部输入在进入对应入口时解析和校验一次，内部直接使用解析结果。优先复用已有实现，单次使用的逻辑就近编写。错误按现有 Go 接口返回。需要额外防护时，先说明触发场景、概率依据和实现代价，经确认后再加入方案。没有发生率数据时明确说明。

## 日志配置

### 目标

新接口默认将 `info`、`error`、`access`、`panic` 和 `dal` 写入容器 stdout，供 ACK 上的 LoongCollector 采集。调用方可以统一设置输出方式，也可以为某一类日志选择 stdout、文件或同时输出。文件模式开放路径、轮转、保留和缓冲配置。

`InitLogger()` 和 `InitLoggerWithConfig(LoggerConfig)` 作为兼容入口。旧配置与新配置都转换为同一套内部配置，再创建 logger、文件写入器和轮转任务。业务继续使用现有 `GetLogger()`、`GetAccessLog()`、`GetRecoveryLog()`、`GetDalLog()` 和包级日志函数。

### 新接口

```go
func Init(cfg InitConfig) error

type Output string

const (
	OutputStdout Output = "stdout"
	OutputFile   Output = "file"
	OutputBoth   Output = "both"
)

type Channel string

const (
	ChannelInfo   Channel = "info"
	ChannelError  Channel = "error"
	ChannelAccess Channel = "access"
	ChannelPanic  Channel = "panic"
	ChannelDAL    Channel = "dal"
)

type InitConfig struct {
	Output        Output
	JSON          bool
	DisableCaller bool
	Dir           string
	File          FileConfig
	Channels      map[Channel]ChannelConfig
}

type ChannelConfig struct {
	Output Output
	Path   string
	File   FileConfig
}

type FileConfig struct {
	MaxSizeMiB          int
	MaxBackups          *int
	MaxAgeDays          *int
	Compress            *bool
	LocalTime           *bool
	RotateHourly        *bool
	BufferSize          *int
	BufferFlushInterval time.Duration
}
```

- `InitConfig.Output` 未设置时按 `OutputStdout` 解析。每一类日志可以通过 `Channels` 覆盖输出，`ChannelConfig.Output` 的零值继承全局输出。
- 文件配置逐字段解析，优先级依次为类别配置、全局配置、框架默认值。指针字段以 `nil` 表示省略，允许显式设置 `0` 或 `false`。`MaxSizeMiB` 和 `BufferFlushInterval` 的零值表示继承。
- `Dir` 默认为 `./log`。`Path` 省略时采用 `<类别>/<类别>.log`，相对路径以 `Dir` 为基准，绝对路径直接使用。配置解析后，同一文件路径只能分配给一个类别。
- `JSON: true` 启用现有 JSON 编码。`JSON` 为零值时使用现有控制台编码。`DisableCaller` 沿用现有 caller 开关语义。
- `GetLogger()` 和包级函数按现有级别分流，低于 `Warn` 走 `info`，从 `Warn` 开始走 `error`。`access`、`panic` 和 `dal` 的最低级别为 `Info`。

HTTP 客户端通过 `DalHttpClientConf.DalLog` 显式启用 DAL 日志，可传入 `logger.GetDalLog()`。现有 DAL 日志的请求头、请求载荷和响应载荷会进入调用方选定的输出，采集范围和访问权限由业务方配置。

#### ACK 全量 stdout

```go
if err := logger.Init(logger.InitConfig{JSON: true}); err != nil {
	return err
}
```

#### DAL 同时写 stdout 和文件

此处使用 16 MiB 和 8 份备份作为示例。`info`、`error`、`access` 和 `panic` 继承 stdout，DAL 同时写 `/app/log/dal/dal.log`。

```go
dalBackups := 8
if err := logger.Init(logger.InitConfig{
	JSON: true,
	Dir:  "/app/log",
	Channels: map[logger.Channel]logger.ChannelConfig{
		logger.ChannelDAL: {
			Output: logger.OutputBoth,
			File: logger.FileConfig{
				MaxSizeMiB: 16,
				MaxBackups: &dalBackups,
			},
		},
	},
}); err != nil {
	return err
}
```

### 文件行为

| 配置项 | 新接口的文件默认值 | 语义 |
| --- | --- | --- |
| `MaxSizeMiB` | `30` | 一次写入将使当前文件超过上限时先轮转。单条编码后已超过上限的记录产生文件写入错误。 |
| `MaxBackups` | `info`、`access`、`dal` 为 `169`，`error`、`panic` 为 `420` | 备份份数上限，当前文件不计入。`0` 取消份数限制。 |
| `MaxAgeDays` | `info`、`access`、`dal` 为 `7`，`error`、`panic` 为 `14` | 备份保留天数，按每 `24h` 计。`0` 取消时间限制。 |
| `Compress` | `false` | 启用后压缩轮转备份。 |
| `LocalTime` | `false` | 备份文件名默认使用 UTC，便于按文件名解析时使用一致时区。设为 `true` 时沿用 lumberjack 的本地时间命名。 |
| `RotateHourly` | `false` | 启用后在本地时间整点轮转已存在且非空的文件。大小轮转独立生效。 |
| `BufferSize` | `0` | 文件缓冲字节数。`0` 表示同步写文件。 |
| `BufferFlushInterval` | `100ms` | 启用文件缓冲时的周期刷新间隔。 |

`Stdout` 同步写 stdout，跳过文件写入器、缓冲和轮转注册。`File` 只写文件。`Both` 将同一条编码后的记录写到两个目的地，文件写入失败时 stdout 仍会尝试写入。同步双写会等待两个目的地返回，文件侧缓冲可减少业务线程等待磁盘的次数。仅当至少一个文件启用了整点轮转时，才启动整点任务。

继续使用 lumberjack 做大小轮转、备份压缩和过期清理。份数与时间限制独立生效，首次打开和轮转时触发后台清理。空闲期间的过期备份可能留到下一次清理，因此保留天数或份数不能作为 Pod 的硬磁盘配额。同一个日志文件应只由一个进程负责写入和轮转，多 Pod 使用各自独立的文件。

当前 lumberjack 从备份文件名解析时间时使用 UTC，开启 `LocalTime` 后，保留时间的判断可能受本地时区偏移影响。备份命名精度为毫秒，高频轮转时同毫秒内的两次轮转可能生成相同备份名。对备份保留有严格要求的业务应按真实日志负载验证轮转行为。

`RotateHourly` 开启时复用现有整点切分。启用文件缓冲后，日志按实际刷盘时点归档，整点前未刷新的记录可能进入下一份文件。

### 兼容入口与迁移

| 既有调用 | `info`、`error`、`access`、`panic` | `dal` |
| --- | --- | --- |
| `InitLogger()` | stdout 和文件 | 文件 |
| `InitLoggerWithConfig`，`AlsoStdout: false` | 文件 | 文件 |
| `InitLoggerWithConfig`，`AlsoStdout: true` | stdout 和文件 | 文件 |

兼容转换沿用旧接口的目录布局、JSON 和 caller 选项、压缩、缓冲及整点轮转，备份文件名沿用本地时间。旧配置的 `BufferSize <= 0` 表示关闭缓冲，启用缓冲时 `BufferFlushInterval <= 0` 回退到 `100ms`。`InitLogger()` 继续使用 `./log` 和控制台编码。迁移到新接口时，可按采集方式显式选择输出。

### 校验与生命周期

- `Init(InitConfig)` 在入口解析并校验一次。检查输出和类别是否有效，并对启用文件的类别检查数值、规范化后的绝对路径是否重复，以及缓冲容量是否超过文件大小上限。例如配置 `1 MiB` 文件与 `2 MiB` 缓冲时，一次刷新可能超过 lumberjack 的单次写入上限。各类别应配置各自的实际文件。内部按已解析的值组装输出。
- 日志目录和文件沿用 lumberjack 的按需创建机制，实际 I/O 错误沿用现有日志错误输出。
- 新旧入口复用现有的单次初始化机制。新接口校验失败时可修正并重试。首次成功初始化生效，后续新接口提交有效配置返回 `ErrAlreadyInitialized`，旧入口重复调用保持幂等。
- 调用方在启动时完成初始化，停止业务日志写入后执行 `Shutdown()`。关闭时复用现有顺序，先停止整点任务，再刷新和停止文件缓冲，最后关闭写入器。
- 复用现有 zap Core、级别和 caller 规则，以及文件缓冲和整点轮转逻辑。

### 日志验收

1. `Init(InitConfig{JSON: true})` 下，五类日志各输出一条有效 JSON 到 stdout。初始化、写入、整点时刻和关闭后均无本地日志文件，无文件缓冲和轮转任务。
2. `File` 下记录只出现于指定文件，`Both` 下 stdout 和文件各出现一次。覆盖某一类别后，其余类别继续使用全局配置。
3. 用小文件上限触发轮转，在后台清理完成后验证当前文件、保留份数、过期清理和压缩。验证省略配置与显式 `0`、关闭整点与启用整点。
4. 验证非法配置在初始化时返回错误，修正后可重试。沿用重复关闭以及关闭时刷新文件缓冲的已有回归测试。
5. 旧接口回归覆盖调用签名、输出位置、文件布局、日志级别、caller、默认轮转参数与初始化幂等。验证 `Both` 运行中文件出错时 stdout 仍写入。

## Redis 分布式锁

### 迁入范围

将 `accident-car-leads/backend/internal/util/distlock` 迁入框架的 `util/distlock` 子包。源实现只依赖 Go 标准库和框架已有的 `github.com/redis/go-redis/v9`，与事故车项目的配置和采集逻辑独立。保留 `New(*redis.Client)`、`Lock`、`UnLock` 及 `ErrLockNotHold`，方便业务在后续接入时替换导入路径。

Redis 客户端由调用方创建和关闭。锁 key 的命名空间、每次加锁的唯一 token、有效期和业务超时仍由调用方管理。源业务客户端使用 `ContextTimeoutEnabled: true` 和 `MaxRetries: -1`，框架直接使用传入的客户端配置。

### 加锁与释放

源代码使用 `SET` 的 `NX` 和 `EX` 选项加锁，但会先把 `time.Duration` 截断为整秒，导致 `500ms` 的 TTL 被拒绝，`1500ms` 只保留 `1s`。业务当前以整秒配置 TTL，迁入框架后支持毫秒精度。`Lock` 入口校验 TTL 至少为 `1ms`，随后直接调用 Redis 客户端。零值会创建无过期时间的键，客户端按毫秒处理 TTL，不足整毫秒的部分向下取整。

加锁调用 go-redis 的 `SetNX(ctx, key, token, ttl)`。在框架使用的 `go-redis/v9 v9.22.0` 中，传入 `1500ms` 会发送以下 Redis 命令。

```redis
SET lock:key owner-token PX 1500 NX
```

整秒 TTL 使用 `EX`，其他有效 TTL 使用 `PX`。`NX` 和过期参数由同一条 `SET` 命令提交。`SetArgs` 设置 `Mode: "NX"` 和 `TTL` 也能发出等效命令。选用 `SetNX` 是因为它的 `(bool, error)` 结果与现有 `Lock` 契约一致，Redis 确认写入时返回 `true, nil`，条件不满足时返回 `false, nil`，Redis 或上下文错误继续向上传递。网络错误可能发生在 Redis 已执行命令但响应未到达时。遇到这种错误应跳过受保护的操作，Redis 中可能已写入的锁会按 TTL 到期。

`UnLock` 保留原 Lua 脚本，在一次 Redis 操作中核对 token 并删除 key。锁已到期或 token 不匹配时返回 `ErrLockNotHold`。业务上下文可能在收尾时已经取消，释放使用独立且有超时的上下文。

### 互斥边界

这是单个 Redis 主节点上的限时租约。调用方要从发起加锁请求时估算剩余有效期，预留网络和任务执行时间，确认拿到锁且仍在有效期内再开始业务操作。租约过期后其他实例可以取得锁，先前持有者仍可能继续执行。异步复制下切换主节点也可能使已确认的锁丢失。用于关键写入时，业务还需用幂等键、存储约束或等效机制防止重复生效。参见 [Redis 分布式锁文档](https://redis.io/docs/latest/develop/clients/patterns/distributed-locks/#why-failover-based-implementations-are-not-enough)。

### 分布式锁验收

- 两个独立客户端竞争同一 key 时只有一个取得锁，竞争失败保持持有者的 token 和 TTL。
- 持有者可以释放锁，非持有者和过期的旧持有者无法删除当前锁。
- 锁到期后可重新取得。`500ms` 和 `1500ms` 的 TTL 按毫秒生效，低于 `1ms` 的输入报错且无锁 key 产生。
- 已到期的调用上下文保留 `context.DeadlineExceeded`，Redis 连接后无响应时能按配置的调用期限退出并返回错误。

迁入时复用原有竞争、到期、所有权和超时测试，并补上 TTL 边界测试。`miniredis` 仅用于测试。

已在独立临时模块中用框架当前的 `go-redis/v9 v9.22.0` 运行源实现和六个原有测试，均通过。另用 `miniredis` 复现了上述两个非整秒 TTL 的行为。

## Go 1.26.11 升级

仓库的 `go.mod` 使用 `go 1.26.11` 声明最低版本，README 和变更记录同步注明下游工具链要求。参见 [Go 工具链版本管理](https://go.dev/doc/toolchain#managing-go-version-module-requirements-with-go-get)。

现有 `race-gate` 工作流通过 `go-version-file: go.mod` 选择 Go 版本，会随模块声明升级。下游若固定了 Go 工具链，需同步调整到 `1.26.11` 或更高版本。本次 `go.mod` 的依赖调整范围是工具链声明与本次功能所需的测试依赖。已盘点的第三方依赖新版本作为独立的升级候选。

### Go 升级验收

- 确认 `go.mod` 与 README 均声明最低版本为 `1.26.11`。CI 沿用从 `go.mod` 选择工具链的配置。
- 用 Go 1.26.11 运行 `go build ./...`、`go vet ./...` 和 `go test ./...`，再用 `go mod tidy -diff` 检查模块声明与实际依赖是否一致。
- 在 Linux CI 中通过现有 `go test -race -count=1 -timeout=15m ./...` 检查。
