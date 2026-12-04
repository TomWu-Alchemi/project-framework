package logger

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"time"

	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Output 指定日志的输出位置。
type Output string

const (
	OutputStdout Output = "stdout"
	OutputFile   Output = "file"
	OutputBoth   Output = "both"
)

// Channel 标识一类日志，供 InitConfig.Channels 覆盖配置。
type Channel string

const (
	ChannelInfo   Channel = "info"
	ChannelError  Channel = "error"
	ChannelAccess Channel = "access"
	ChannelPanic  Channel = "panic"
	ChannelDAL    Channel = "dal"
)

var logChannels = [...]Channel{ChannelInfo, ChannelError, ChannelAccess, ChannelPanic, ChannelDAL}

// Level 指定业务日志（info/error 通道）的最低输出级别。
type Level string

const (
	LevelDebug Level = "debug"
	LevelInfo  Level = "info"
	LevelWarn  Level = "warn"
	LevelError Level = "error"
)

// InitConfig 配置全局 logger。Output 省略时写 stdout，Dir 省略时使用 ./log，Level 省略时使用 LevelInfo。
type InitConfig struct {
	Output        Output
	Level         Level
	JSON          bool
	DisableCaller bool
	Dir           string
	File          FileConfig
	Channels      map[Channel]ChannelConfig
}

// ChannelConfig 按类别覆盖全局配置。相对 Path 基于 InitConfig.Dir，省略时使用 <类别>/<类别>.log。
type ChannelConfig struct {
	Output Output
	Path   string
	File   FileConfig
}

// FileConfig 逐字段继承上一级。nil 指针和非指针字段的零值表示继承。
type FileConfig struct {
	MaxSizeMiB          int
	MaxBackups          *int // 0 表示不限备份份数。
	MaxAgeDays          *int // 0 表示不限保留时间。
	Compress            *bool
	LocalTime           *bool
	RotateHourly        *bool
	BufferSize          *int // 字节数，0 表示同步写文件。
	BufferFlushInterval time.Duration
}

// ErrAlreadyInitialized 表示此前已有一次成功的初始化。
var ErrAlreadyInitialized = errors.New("logger: already initialized")

type loggerSettings struct {
	json          bool
	disableCaller bool
	level         zapcore.Level
	channels      map[Channel]channelSettings
}

type channelSettings struct {
	output              Output
	writer              *lumberjack.Logger
	rotateHourly        bool
	bufferSize          int
	bufferFlushInterval time.Duration
}

// Init 按 cfg 初始化全局 logger。配置错误可以修正后重试。
func Init(cfg InitConfig) error {
	settings, err := cfg.resolve()
	if err != nil {
		return err
	}
	initialized := false
	initOnce.Do(func() {
		initLogger(settings)
		initialized = true
	})
	if !initialized {
		return ErrAlreadyInitialized
	}
	return nil
}

func (cfg InitConfig) resolve() (loggerSettings, error) {
	level, err := parseLevel(cmp.Or(cfg.Level, LevelInfo))
	if err != nil {
		return loggerSettings{}, err
	}
	settings := loggerSettings{
		json:          cfg.JSON,
		disableCaller: cfg.DisableCaller,
		level:         level,
		channels:      make(map[Channel]channelSettings, len(logChannels)),
	}
	output := cmp.Or(cfg.Output, OutputStdout)
	if !validOutput(output) {
		return settings, fmt.Errorf("logger: invalid output %q", output)
	}
	for channel, override := range cfg.Channels {
		if !slices.Contains(logChannels[:], channel) {
			return settings, fmt.Errorf("logger: unknown channel %q", channel)
		}
		if override.Output != "" && !validOutput(override.Output) {
			return settings, fmt.Errorf("logger: invalid %s output %q", channel, override.Output)
		}
	}

	dir := cmp.Or(cfg.Dir, defaultLogDir)
	paths := make(map[string]Channel)
	for _, channel := range logChannels {
		override := cfg.Channels[channel]
		log := channelSettings{output: cmp.Or(override.Output, output)}
		if log.output == OutputStdout {
			settings.channels[channel] = log
			continue
		}

		path := cmp.Or(override.Path, filepath.Join(string(channel), string(channel)+".log"))
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		path, err := filepath.Abs(path)
		if err != nil {
			return settings, fmt.Errorf("logger: resolve %s path: %w", channel, err)
		}
		if previous, exists := paths[path]; exists {
			return settings, fmt.Errorf("logger: channels %s and %s share file %q", previous, channel, path)
		}
		paths[path] = channel

		writer := newLogWriter(channel, path)
		writer.MaxSize = cmp.Or(override.File.MaxSizeMiB, cfg.File.MaxSizeMiB, writer.MaxSize)
		if maxBackups := cmp.Or(override.File.MaxBackups, cfg.File.MaxBackups); maxBackups != nil {
			writer.MaxBackups = *maxBackups
		}
		if maxAge := cmp.Or(override.File.MaxAgeDays, cfg.File.MaxAgeDays); maxAge != nil {
			writer.MaxAge = *maxAge
		}
		if compress := cmp.Or(override.File.Compress, cfg.File.Compress); compress != nil {
			writer.Compress = *compress
		}
		if localTime := cmp.Or(override.File.LocalTime, cfg.File.LocalTime); localTime != nil {
			writer.LocalTime = *localTime
		}
		if rotateHourly := cmp.Or(override.File.RotateHourly, cfg.File.RotateHourly); rotateHourly != nil {
			log.rotateHourly = *rotateHourly
		}
		if bufferSize := cmp.Or(override.File.BufferSize, cfg.File.BufferSize); bufferSize != nil {
			log.bufferSize = *bufferSize
		}
		log.bufferFlushInterval = cmp.Or(override.File.BufferFlushInterval, cfg.File.BufferFlushInterval, defaultBufferFlushInterval)

		const bytesPerMiB = 1 << 20
		switch {
		case writer.MaxSize < 1 || int64(writer.MaxSize) > math.MaxInt64/bytesPerMiB:
			return settings, fmt.Errorf("logger: invalid %s MaxSizeMiB %d", channel, writer.MaxSize)
		case writer.MaxBackups < 0:
			return settings, fmt.Errorf("logger: invalid %s MaxBackups %d", channel, writer.MaxBackups)
		case writer.MaxAge < 0 || int64(writer.MaxAge) > math.MaxInt64/int64(24*time.Hour):
			return settings, fmt.Errorf("logger: invalid %s MaxAgeDays %d", channel, writer.MaxAge)
		case log.bufferSize < 0 || int64(log.bufferSize) > int64(writer.MaxSize)*bytesPerMiB:
			return settings, fmt.Errorf("logger: invalid %s BufferSize %d for a %d MiB file", channel, log.bufferSize, writer.MaxSize)
		case log.bufferFlushInterval < 0:
			return settings, fmt.Errorf("logger: invalid %s BufferFlushInterval %s", channel, log.bufferFlushInterval)
		}

		log.writer = writer
		settings.channels[channel] = log
	}
	return settings, nil
}

func validOutput(output Output) bool {
	return output == OutputStdout || output == OutputFile || output == OutputBoth
}

func parseLevel(level Level) (zapcore.Level, error) {
	switch level {
	case LevelDebug:
		return zapcore.DebugLevel, nil
	case LevelInfo:
		return zapcore.InfoLevel, nil
	case LevelWarn:
		return zapcore.WarnLevel, nil
	case LevelError:
		return zapcore.ErrorLevel, nil
	default:
		return zapcore.InfoLevel, fmt.Errorf("logger: invalid level %q", level)
	}
}

func newLogWriter(channel Channel, path string) *lumberjack.Logger {
	writer := &lumberjack.Logger{
		Filename:   path,
		MaxSize:    30,
		MaxBackups: 169,
		MaxAge:     7,
	}
	if channel == ChannelError || channel == ChannelPanic {
		writer.MaxBackups = 420
		writer.MaxAge = 14
	}
	return writer
}
