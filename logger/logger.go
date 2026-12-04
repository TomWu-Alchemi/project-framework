package logger

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

// defaultLogDir 是 InitLogger 使用的默认日志根目录（保持既有文件布局）。
const (
	defaultLogDir = "./log"
	logTimeLayout = "2006-01-02 15:04:05.000"
	// defaultBufferFlushInterval 是 BufferSize>0 且 BufferFlushInterval<=0 时的回退刷新周期。
	// 注意：100ms 是本库自定义语义；zapcore.BufferedWriteSyncer 自身的零值默认是 30s。
	defaultBufferFlushInterval = 100 * time.Millisecond
)

// 全局 logger 用 atomic.Pointer 发布：InitLogger 与业务 goroutine 的
// Info/Warn/Error 之间不再有数据竞争。Load() 为 nil 表示尚未初始化，
// 所有入口静默丢弃（与既有语义一致，不 panic）。
var (
	logPtr         atomic.Pointer[zap.SugaredLogger]
	baseLogPtr     atomic.Pointer[zap.Logger] // 无 Skip 的 *zap.Logger，供 GetLogger / 热路径结构化打点
	accessLogPtr   atomic.Pointer[zap.Logger]
	recoveryLogPtr atomic.Pointer[zap.Logger]
	dalLogPtr      atomic.Pointer[zap.Logger]

	// runtimePtr 指向最近一次 initLogger 创建的运行期资源。
	runtimePtr atomic.Pointer[loggerRuntime]

	// initOnce 由新旧入口共享，首次成功初始化生效。
	initOnce sync.Once
)

// loggerRuntime 聚合单次初始化需要回收的全部资源。
type loggerRuntime struct {
	writers       []*lumberjack.Logger
	rotateWriters []*lumberjack.Logger
	// rotateOne 默认 nil => rotateIfNotEmpty；测试可替换。
	rotateOne func(*lumberjack.Logger)
	// sleepAfterPanic 默认 nil => time.Sleep；测试可替换以免满睡 1s。
	sleepAfterPanic func(time.Duration)
	// untilNextRotate 默认 nil => 等到下一整点；测试可返回极短时长。
	untilNextRotate func() time.Duration
	// buffers 汇总本次初始化为各文件 writer 创建的独立缓冲。
	// stop() 必须严格「先 Stop buffers、
	// 后 Close writers」，否则未 flush 的数据会写向已关闭的 writer。
	buffers      []*zapcore.BufferedWriteSyncer
	rotateDone   chan struct{} // close 之后要求轮转 goroutine 退出
	rotateExited chan struct{} // 轮转 goroutine 返回时 close

	stopOnce sync.Once // 单个生命周期内 Shutdown 幂等
}

// stop 停止轮转、刷新并停止文件缓冲，再关闭 lumberjack writer。
// 可重复调用。
func (rt *loggerRuntime) stop() {
	rt.stopOnce.Do(func() {
		close(rt.rotateDone)
		<-rt.rotateExited // 等 goroutine 真正退出，测试可确定性断言
		if l := logPtr.Load(); l != nil {
			_ = l.Sync()
		}

		// 先 Stop 全部缓冲：Stop 内部会 Flush 未落盘数据并停掉 flushLoop/ticker。
		// 必须早于下面的 writer.Close()，顺序反了会把未 flush 的数据写向已关闭的 writer。
		// Stop 自身幂等（未初始化或已停止时直接返回），因此二次 Shutdown 安全。
		//
		// 语义边界：Stop 只停刷新循环、并不关闭缓冲写入——之后再有写入仍会进内存，而
		// flushLoop 已退出，这些数据可能滞留到进程退出。与既有 F-29「Shutdown 后进程应
		// 尽快退出」的语义一致。
		for _, b := range rt.buffers {
			if err := b.Stop(); err != nil {
				Warnf("logger: stop log buffer failed: %v", err)
			}
		}
		for _, w := range rt.writers {
			if err := w.Close(); err != nil {
				Warnf("logger: close %s failed: %v", w.Filename, err)
			}
		}
	})
}

// rotateLoop 每小时整点切分已启用整点轮转的文件。
func (rt *loggerRuntime) rotateLoop() {
	defer close(rt.rotateExited)
	for {
		if rt.rotateOnce() {
			return
		}
	}
}

func (rt *loggerRuntime) rotateOnce() (stop bool) {
	defer func() {
		if r := recover(); r != nil {
			Errorf("panic in log rotating: %v, stack: %s", r, debug.Stack())
			sleep := rt.sleepAfterPanic
			if sleep == nil {
				sleep = time.Sleep
			}
			sleep(time.Second)
		}
	}()

	var wait time.Duration
	if rt.untilNextRotate != nil {
		wait = rt.untilNextRotate()
	} else {
		now := time.Now()
		next := now.Add(time.Hour)
		next = time.Date(next.Year(), next.Month(), next.Day(), next.Hour(), 0, 0, 0, next.Location())
		wait = time.Until(next)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-rt.rotateDone:
		return true
	case <-timer.C:
	}

	rotate := rt.rotateOne
	if rotate == nil {
		rotate = rotateIfNotEmpty
	}
	for _, w := range rt.rotateWriters {
		rotate(w)
	}
	return false
}

// LoggerConfig 控制 InitLoggerWithConfig 的编码、目录、stdout 与压缩。
type LoggerConfig struct {
	Dir        string // empty => defaultLogDir (./log)
	JSON       bool   // false => ConsoleEncoder（当前 InitLogger）；true => JSONEncoder
	AlsoStdout bool   // 为 true 时，info/error/access/panic 同时写 stdout，DAL 只写文件。
	Compress   bool   // lumberjack Compress
	// DisableCaller 为 true 时关闭 AddCaller（不走栈、日志无文件:行号）。
	// 零值 false 保持当前 InitLogger 行为。热路径可改用 GetLogger() 打结构化字段。
	DisableCaller bool
	// BufferSize 为文件侧 WriteSyncer 的内存缓冲字节数；<=0 表示关闭缓冲（当前行为）。
	// 仅缓冲文件侧（lumberjack），stdout 始终同步写。
	BufferSize int
	// BufferFlushInterval 为缓冲刷新周期；BufferSize>0 且本字段 <=0 时回退 100ms。
	// 注意：100ms 是本库自定义语义（zapcore.BufferedWriteSyncer 默认 30s）。
	BufferFlushInterval time.Duration
}

// InitLogger 初始化各全局 logger。幂等：重复调用为 no-op，文件句柄与
// 轮转 goroutine 每进程至多创建一次。行为等价于 InitLoggerWithConfig 使用
// 控制台编码、AlsoStdout true、Compress false、目录 ./log。
func InitLogger() {
	InitLoggerWithConfig(LoggerConfig{
		Dir:        defaultLogDir,
		JSON:       false,
		AlsoStdout: true,
		Compress:   false,
	})
}

// InitLoggerWithConfig 按 cfg 初始化各全局 logger，与 InitLogger 共享 initOnce（先到者生效）。
// 空 Dir 回退 defaultLogDir。
func InitLoggerWithConfig(cfg LoggerConfig) {
	initOnce.Do(func() {
		initLoggerWithConfig(cfg)
	})
}

// Shutdown 刷新落盘、停止轮转 goroutine 并关闭初始化时创建的全部
// lumberjack writer。仅用于进程退出阶段的最后一步调用；重复调用安全（幂等）。
//
// 语义边界（F-29）：lumberjack 的 Close 只关闭当前句柄（file 置 nil），之后的
// Write 会经 openExistingOrNew 重新打开文件并写入成功——该句柄不再受本函数
// 管理（轮转、最终关闭均失效）。因此"返回后日志不再落盘"并不成立，实际语义是
// "后续日志仍会写入、但不再受控"。Shutdown 之后进程应尽快退出，不要依赖日志
// 系统的轮转 / 关闭行为。
//
// 缓冲语义（BufferSize>0）：Shutdown 会 Stop 全部文件侧缓冲并 Flush；因 zapcore.
// BufferedWriteSyncer.Stop 不会关闭缓冲写入，之后再写日志只会进内存（flushLoop 已停），
// 直到进程退出都不会落盘。
func Shutdown() {
	if rt := runtimePtr.Load(); rt != nil {
		rt.stop()
	}
}

// initLoggerWithConfig 将旧配置映射到同一套 logger 设置。
func initLoggerWithConfig(cfg LoggerConfig) {
	if cfg.Dir == "" {
		cfg.Dir = defaultLogDir
	}
	if cfg.BufferFlushInterval <= 0 {
		cfg.BufferFlushInterval = defaultBufferFlushInterval
	}
	settings := loggerSettings{
		json:          cfg.JSON,
		disableCaller: cfg.DisableCaller,
		level:         zapcore.DebugLevel,
		channels:      make(map[Channel]channelSettings, len(logChannels)),
	}
	for _, channel := range logChannels {
		name := string(channel)
		writer := newLogWriter(channel, getAbsPath(filepath.Join(cfg.Dir, name, name+".log")))
		writer.LocalTime = true
		writer.Compress = cfg.Compress
		output := OutputFile
		if cfg.AlsoStdout && channel != ChannelDAL {
			output = OutputBoth
		}
		settings.channels[channel] = channelSettings{
			output:              output,
			writer:              writer,
			rotateHourly:        true,
			bufferSize:          cfg.BufferSize,
			bufferFlushInterval: cfg.BufferFlushInterval,
		}
	}
	initLogger(settings)
}

func initLogger(settings loggerSettings) {
	// 测试可重置 initOnce 或直接调用内部入口，复用前先回收上一轮资源。
	if old := runtimePtr.Load(); old != nil {
		old.stop()
	}

	// 编码器
	encoderConfig := zap.NewProductionEncoderConfig()
	// TimeEncoderOfLayout：JSON encoder 走 AppendTimeLayout（写入内部 buf，避免 t.Format 分配）；
	// ConsoleEncoder 仍回退 Format，版式与原来一致（F-31 毫秒）。
	encoderConfig.EncodeTime = zapcore.TimeEncoderOfLayout(logTimeLayout)
	encoderConfig.EncodeLevel = zapcore.CapitalLevelEncoder
	// 硬性约定：zap 的 Encoder 非并发安全，每个 zapcore.NewCore 必须持有独立的
	// encoder.Clone()，禁止把同一个 encoder 实例跨 Core 共享（依据 zap 官方约定：
	// Encoder 不可并发使用，Core 需各自持有 Clone）。encoder 本身仅作 Clone 源，
	// 构造完成后不再被任何 Core 持有。
	var encoder zapcore.Encoder
	if settings.json {
		encoder = zapcore.NewJSONEncoder(encoderConfig)
	} else {
		encoder = zapcore.NewConsoleEncoder(encoderConfig)
	}

	lowPriority := zap.LevelEnablerFunc(func(lvl zapcore.Level) bool {
		return lvl >= settings.level && lvl < zap.WarnLevel
	})
	highLevel := max(settings.level, zap.WarnLevel)
	highPriority := zap.LevelEnablerFunc(func(lvl zapcore.Level) bool {
		return lvl >= highLevel
	})

	rt := &loggerRuntime{
		rotateDone:   make(chan struct{}),
		rotateExited: make(chan struct{}),
	}
	stdout := zapcore.AddSync(os.Stdout)
	newCore := func(channel Channel, level zapcore.LevelEnabler) zapcore.Core {
		log := settings.channels[channel]
		channelField := []zap.Field{zap.String("channel", string(channel))}
		if log.output == OutputStdout {
			return zapcore.NewCore(encoder.Clone(), stdout, level).With(channelField)
		}

		rt.writers = append(rt.writers, log.writer)
		if log.rotateHourly {
			rt.rotateWriters = append(rt.rotateWriters, log.writer)
		}
		sink := zapcore.AddSync(log.writer)
		if log.bufferSize > 0 {
			buffer := &zapcore.BufferedWriteSyncer{
				WS:            sink,
				Size:          log.bufferSize,
				FlushInterval: log.bufferFlushInterval,
			}
			rt.buffers = append(rt.buffers, buffer)
			sink = buffer
		}
		if log.output == OutputBoth {
			sink = zapcore.NewMultiWriteSyncer(sink, stdout)
		}
		return zapcore.NewCore(encoder.Clone(), sink, level).With(channelField)
	}

	infoCore := newCore(ChannelInfo, lowPriority)
	errorCore := newCore(ChannelError, highPriority)
	baseOpts := make([]zap.Option, 0, 1)
	if !settings.disableCaller {
		baseOpts = append(baseOpts, zap.AddCaller())
	}
	base := zap.New(zapcore.NewTee(infoCore, errorCore), baseOpts...)
	baseLogPtr.Store(base)
	// Info/Warn/Error 包一层函数，Sugar 需要 Skip(1) 才能指到业务行号；
	// GetLogger() 返回的 base 不加 Skip，避免业务直接 Info 时多跳一帧。
	if settings.disableCaller {
		logPtr.Store(base.Sugar())
	} else {
		logPtr.Store(base.WithOptions(zap.AddCallerSkip(1)).Sugar())
	}

	accessLogPtr.Store(zap.New(newCore(ChannelAccess, zap.InfoLevel)))
	recoveryLogPtr.Store(zap.New(newCore(ChannelPanic, zap.InfoLevel)))
	dalLogPtr.Store(zap.New(newCore(ChannelDAL, zap.InfoLevel)))

	runtimePtr.Store(rt)
	if len(rt.rotateWriters) == 0 {
		close(rt.rotateExited)
		return
	}
	go rt.rotateLoop()
}

func Info(args ...any) {
	if l := logPtr.Load(); l != nil {
		l.Info(args...)
	}
}

func Warn(args ...any) {
	if l := logPtr.Load(); l != nil {
		l.Warn(args...)
	}
}

func Error(args ...any) {
	if l := logPtr.Load(); l != nil {
		l.Error(args...)
	}
}

func Infof(template string, args ...any) {
	if l := logPtr.Load(); l != nil {
		l.Infof(template, args...)
	}
}

func Warnf(template string, args ...any) {
	if l := logPtr.Load(); l != nil {
		l.Warnf(template, args...)
	}
}

func Errorf(template string, args ...any) {
	if l := logPtr.Load(); l != nil {
		l.Errorf(template, args...)
	}
}

// StackedError 打印带堆栈的错误；err 为 nil 时静默丢弃（P3-16）。
func StackedError(err error) {
	if err == nil {
		return
	}
	if l := logPtr.Load(); l != nil {
		l.Error(fmt.Sprintf("[%+v]", err))
	}
}

// GetLogger 返回未加 CallerSkip 的 *zap.Logger，供热路径用结构化字段打点。
// 未 Init 时返回 nil。包级 Info/Infof 仍走 SugaredLogger。
func GetLogger() *zap.Logger {
	return baseLogPtr.Load()
}

func GetAccessLog() *zap.Logger {
	return accessLogPtr.Load()
}

func GetRecoveryLog() *zap.Logger {
	return recoveryLogPtr.Load()
}

func GetDalLog() *zap.Logger {
	return dalLogPtr.Load()
}

func rotateIfNotEmpty(writer *lumberjack.Logger) {
	// 检查文件是否存在且不为空（不存在/为空静默跳过，行为与现状一致）
	info, err := os.Stat(writer.Filename)
	if err != nil || info.Size() == 0 {
		return
	}
	if err := writer.Rotate(); err != nil {
		Warnf("logger: rotate %s failed: %v", writer.Filename, err)
	}
}

func getAbsPath(path string) string {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return absPath
}
