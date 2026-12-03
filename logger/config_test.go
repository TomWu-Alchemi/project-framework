package logger

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func captureStdout(t *testing.T) *os.File {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	os.Stdout = file
	t.Cleanup(func() {
		os.Stdout = previous
		_ = file.Close()
	})
	return file
}

func TestInit_StdoutJSON(t *testing.T) {
	stdout := captureStdout(t)
	dir := filepath.Join(t.TempDir(), "logs")
	bufferSize := 4096
	initOnce = sync.Once{}
	if err := Init(InitConfig{JSON: true, Dir: dir, File: FileConfig{BufferSize: &bufferSize}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Shutdown)

	rt := runtimePtr.Load()
	if len(rt.writers) != 0 || len(rt.buffers) != 0 || len(rt.rotateWriters) != 0 {
		t.Fatal("stdout-only mode registered file resources")
	}
	select {
	case <-rt.rotateExited:
	default:
		t.Fatal("stdout-only mode must skip the rotation loop")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("log directory after Init: %v", err)
	}

	GetLogger().Info("info-line")
	Errorf("error-%s", "line")
	GetAccessLog().Info("access-line")
	GetRecoveryLog().Error("recovery-line")
	GetDalLog().Debug("filtered-dal-line")
	GetDalLog().Info("dal-line")

	if _, err := stdout.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(stdout)
	for _, want := range []string{"info-line", "error-line", "access-line", "recovery-line", "dal-line"} {
		var record struct {
			Msg string `json:"msg"`
		}
		if err := decoder.Decode(&record); err != nil || record.Msg != want {
			t.Fatalf("stdout record: got %q, want %q, err=%v", record.Msg, want, err)
		}
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		t.Fatalf("unexpected additional stdout record: %v", err)
	}
	Shutdown()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("log directory after writing and Shutdown: %v", err)
	}
}

func TestInit_ChannelOutputs(t *testing.T) {
	stdout := captureStdout(t)
	dir := t.TempDir()
	dalFile := filepath.Join(t.TempDir(), "dal.log")
	blocked := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocked, nil, 0600); err != nil {
		t.Fatal(err)
	}

	initOnce = sync.Once{}
	if err := Init(InitConfig{
		Output: OutputFile,
		Dir:    dir,
		Channels: map[Channel]ChannelConfig{
			ChannelError: {Output: OutputStdout},
			ChannelPanic: {Output: OutputBoth, Path: filepath.Join(blocked, "panic.log")},
			ChannelDAL:   {Output: OutputBoth, Path: dalFile},
		},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Shutdown)

	Info("file-only")
	Warn("stdout-only")
	GetDalLog().Info("both-outputs")
	GetRecoveryLog().Info("file-write-failed")
	if got := readLogFile(t, dir, "info/info.log"); strings.Count(got, "file-only") != 1 || strings.Contains(got, "stdout-only") {
		t.Fatalf("unexpected info file contents: %q", got)
	}
	if got := readLogFile(t, filepath.Dir(dalFile), filepath.Base(dalFile)); strings.Count(got, "both-outputs") != 1 {
		t.Fatalf("unexpected DAL file contents: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "error", "error.log")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stdout-only channel file: %v", err)
	}
	got := readLogFile(t, filepath.Dir(stdout.Name()), filepath.Base(stdout.Name()))
	for _, want := range []string{"stdout-only", "both-outputs", "file-write-failed"} {
		if strings.Count(got, want) != 1 {
			t.Fatalf("want one %q in stdout: %q", want, got)
		}
	}
	if strings.Contains(got, "file-only") {
		t.Fatalf("file-only channel wrote to stdout: %q", got)
	}
	select {
	case <-runtimePtr.Load().rotateExited:
	default:
		t.Fatal("file output must skip hourly rotation when disabled")
	}
}

func TestInit_InvalidConfigCanRetry(t *testing.T) {
	dir := t.TempDir()
	tooLarge := 2 << 20
	initOnce = sync.Once{}
	previous := runtimePtr.Load()
	for _, cfg := range []InitConfig{
		{Output: "invalid"},
		{Channels: map[Channel]ChannelConfig{"invalid": {}}},
		{Channels: map[Channel]ChannelConfig{ChannelDAL: {Output: "invalid"}}},
		{Output: OutputFile, Dir: dir, File: FileConfig{MaxSizeMiB: 1, BufferSize: &tooLarge}},
		{Output: OutputFile, Dir: dir, Channels: map[Channel]ChannelConfig{
			ChannelDAL: {Path: filepath.Join(dir, "info", "info.log")},
		}},
	} {
		if err := Init(cfg); err == nil {
			t.Fatalf("invalid config accepted: %+v", cfg)
		}
		if runtimePtr.Load() != previous {
			t.Fatal("invalid config replaced current runtime")
		}
	}

	if err := Init(InitConfig{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Shutdown)
	current := runtimePtr.Load()
	InitLoggerWithConfig(LoggerConfig{Dir: dir})
	if runtimePtr.Load() != current {
		t.Fatal("legacy initialization replaced current runtime")
	}
	if err := Init(InitConfig{}); !errors.Is(err, ErrAlreadyInitialized) {
		t.Fatalf("repeated Init: got %v, want ErrAlreadyInitialized", err)
	}
}

func TestInit_FileRotationSettings(t *testing.T) {
	dir := t.TempDir()
	zero, enabled, bufferSize := 0, true, 4096
	initOnce = sync.Once{}
	if err := Init(InitConfig{
		Dir: dir,
		File: FileConfig{
			MaxSizeMiB: 2, Compress: &enabled, MaxAgeDays: &zero,
			BufferSize: &bufferSize, BufferFlushInterval: 250 * time.Millisecond,
		},
		Channels: map[Channel]ChannelConfig{
			ChannelInfo: {Output: OutputFile, File: FileConfig{RotateHourly: &enabled}},
			ChannelDAL:  {Output: OutputFile, Path: "dal.log", File: FileConfig{MaxSizeMiB: 1, MaxBackups: &zero, BufferSize: &zero}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Shutdown)
	rt := runtimePtr.Load()
	if len(rt.writers) != 2 || len(rt.rotateWriters) != 1 || rt.rotateWriters[0] != rt.writers[0] {
		t.Fatal("only the info file should register hourly rotation")
	}
	select {
	case <-rt.rotateExited:
		t.Fatal("hourly rotation loop was not started")
	default:
	}
	info, dal := rt.writers[0], rt.writers[1]
	if info.MaxSize != 2 || info.MaxBackups != 169 || !info.Compress || info.LocalTime || info.MaxAge != 0 {
		t.Fatalf("info file did not inherit or default its settings: %+v", info)
	}
	if dal.MaxSize != 1 || dal.MaxBackups != 0 || !dal.Compress || dal.MaxAge != 0 {
		t.Fatalf("DAL file did not apply its overrides: %+v", dal)
	}
	if len(rt.buffers) != 1 || rt.buffers[0].Size != bufferSize || rt.buffers[0].FlushInterval != 250*time.Millisecond {
		t.Fatal("only the info file should inherit the configured buffer")
	}
}

func TestInit_SizeRotationAndRetention(t *testing.T) {
	dir := t.TempDir()
	one, enabled := 1, true
	oldFile := filepath.Join(dir, "dal-"+time.Now().UTC().Add(-48*time.Hour).Format("2006-01-02T15-04-05.000")+".log")
	if err := os.WriteFile(oldFile, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	initOnce = sync.Once{}
	if err := Init(InitConfig{Channels: map[Channel]ChannelConfig{
		ChannelDAL: {Output: OutputFile, Path: filepath.Join(dir, "dal.log"), File: FileConfig{
			MaxSizeMiB: 1, MaxBackups: &one, MaxAgeDays: &one, Compress: &enabled,
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(Shutdown)
	payload := strings.Repeat("x", 600<<10)
	GetDalLog().Info("first" + payload)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(oldFile); errors.Is(err, os.ErrNotExist) {
			if _, err := os.Stat(oldFile + ".gz"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expired backup should be deleted, not compressed: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired backup survived cleanup on first open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	GetDalLog().Info("second" + payload)
	// Backup filenames have millisecond precision.
	time.Sleep(2 * time.Millisecond)
	GetDalLog().Info("current" + payload)
	deadline = time.Now().Add(3 * time.Second)
	for {
		backups, err := filepath.Glob(filepath.Join(dir, "dal-*.log*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(backups) == 1 && strings.HasSuffix(backups[0], ".gz") {
			file, err := os.Open(backups[0])
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			reader, err := gzip.NewReader(file)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			data, err := io.ReadAll(reader)
			if err != nil || !strings.Contains(string(data), "second"+payload) {
				t.Fatalf("expected the newest backup to contain the second record, err=%v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected one compressed backup after cleanup, got %v", backups)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := readLogFile(t, dir, "dal.log"); !strings.Contains(got, "current"+payload) {
		t.Fatal("active file is missing the last record")
	}
}
