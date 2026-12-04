package logger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// syncJSONBuffer 是并发安全的内存 JSON 日志接收器，供多 goroutine 并发测试使用。
type syncJSONBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncJSONBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncJSONBuffer) Sync() error {
	return nil
}

func (s *syncJSONBuffer) lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := strings.TrimSpace(s.buf.String())
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func newSyncJSONLogger(level zapcore.Level) (*zap.Logger, *syncJSONBuffer) {
	sb := &syncJSONBuffer{}
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = ""
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), sb, level)
	return zap.New(core), sb
}

// topLevelJSONKeyCount 统计单个 JSON 对象顶层键名等于 targetKey 的出现次数。
// 不能用 map 反序列化替代：encoding/json 会静默覆盖重复 key。
func topLevelJSONKeyCount(t *testing.T, raw, targetKey string) int {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		t.Fatalf("expected JSON object start, tok=%v err=%v raw=%s", tok, err, raw)
	}
	count := 0
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			t.Fatalf("read JSON key: %v raw=%s", err, raw)
		}
		key, ok := keyTok.(string)
		if !ok {
			t.Fatalf("expected string key, got %T (%v) raw=%s", keyTok, keyTok, raw)
		}
		if key == targetKey {
			count++
		}
		var discard json.RawMessage
		if err := dec.Decode(&discard); err != nil {
			t.Fatalf("skip value for key %q: %v raw=%s", key, err, raw)
		}
	}
	if endTok, err := dec.Token(); err != nil || endTok != json.Delim('}') {
		t.Fatalf("expected JSON object end, tok=%v err=%v raw=%s", endTok, err, raw)
	}
	return count
}

func decodeJSONLine(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("unmarshal JSON line failed: %v (raw=%s)", err, raw)
	}
	return m
}

func assertSingleRequestID(t *testing.T, rawLine, wantReqID string) map[string]any {
	t.Helper()
	if n := topLevelJSONKeyCount(t, rawLine, "request_id"); n != 1 {
		t.Fatalf("top-level request_id key count = %d, want 1 (line=%s)", n, rawLine)
	}
	m := decodeJSONLine(t, rawLine)
	if got, _ := m["request_id"].(string); got != wantReqID {
		t.Fatalf("request_id = %#v, want %q (line=%s)", m["request_id"], wantReqID, rawLine)
	}
	return m
}

func TestWithContext_NilBaseAndEmptyContext(t *testing.T) {
	ctxWithID := WithRequestID(context.Background(), "req-with-ctx-1")

	for name, ctx := range map[string]context.Context{
		"nil":        nil,
		"background": context.Background(),
		"with_id":    ctxWithID,
	} {
		t.Run("nil_base/"+name, func(t *testing.T) {
			got := WithContext(ctx, nil)
			if got != nopLogger {
				t.Fatalf("WithContext(%s, nil) returned %p, want nopLogger %p", name, got, nopLogger)
			}
			got.Error("chaining on nopLogger must not panic", zap.String("case", name))
		})
	}

	base, buf := ginZapBuffer(t)
	if got := WithContext(nil, base); got != base {
		t.Fatalf("WithContext(nil, base) = %p, want exact base %p", got, base)
	}
	if got := WithContext(context.Background(), base); got != base {
		t.Fatalf("WithContext(background, base) = %p, want exact base %p", got, base)
	}
	if got := WithContext(WithRequestID(context.Background(), " \t\n "), base); got != base {
		t.Fatalf("WithContext(blank-id, base) = %p, want exact base %p", got, base)
	}

	bound := WithContext(ctxWithID, base)
	if bound == base {
		t.Fatal("WithContext with valid request_id must return derived logger")
	}
	bound.Info("bound-log")
	line := strings.TrimSpace(buf.String())
	m := assertSingleRequestID(t, line, "req-with-ctx-1")
	if m["msg"] != "bound-log" {
		t.Fatalf("msg = %#v, want bound-log", m["msg"])
	}
}

func TestFromContext_UninitializedAndInitialized(t *testing.T) {
	prev := baseLogPtr.Load()
	t.Cleanup(func() { baseLogPtr.Store(prev) })

	baseLogPtr.Store(nil)
	for name, ctx := range map[string]context.Context{
		"nil":        nil,
		"background": context.Background(),
		"with_id":    WithRequestID(context.Background(), "req-uninit"),
	} {
		t.Run("uninitialized/"+name, func(t *testing.T) {
			got := FromContext(ctx)
			if got != nopLogger {
				t.Fatalf("FromContext(%s) when uninitialized = %p, want nopLogger %p", name, got, nopLogger)
			}
			got.Error("uninitialized FromContext must not panic", zap.String("case", name))
		})
	}

	base, buf := ginZapBuffer(t)
	baseLogPtr.Store(base)
	if got := FromContext(nil); got != base {
		t.Fatalf("FromContext(nil) when initialized = %p, want base %p", got, base)
	}
	if got := FromContext(context.Background()); got != base {
		t.Fatalf("FromContext(background) when initialized = %p, want base %p", got, base)
	}

	FromContext(WithRequestID(context.Background(), "req-from-init")).Info("app-event")
	line := strings.TrimSpace(buf.String())
	m := assertSingleRequestID(t, line, "req-from-init")
	if m["msg"] != "app-event" {
		t.Fatalf("msg = %#v, want app-event", m["msg"])
	}
}

// 验证同一请求经 FromContext（业务）、GinzapWithConfig（访问）、
// RecoveryWithZap（Recovery，覆盖 stack=true/false 与 brokenPipe）、WithContext（DAL）
// 在真实 JSON 日志中输出完全一致的 request_id。
func TestContext_FourChannelConsistencyInOneRequest(t *testing.T) {
	cases := []struct {
		name         string
		reqID        string
		stack        bool
		brokenPipe   bool
		panicVal     any
		wantStatus   int
		wantPanicMsg string
		wantStack    bool
	}{
		{
			name:         "panic_stack_true",
			reqID:        "req-4ch-stack-true",
			stack:        true,
			panicVal:     "boom-with-stack",
			wantStatus:   http.StatusInternalServerError,
			wantPanicMsg: "[Recovery from panic]",
			wantStack:    true,
		},
		{
			name:         "panic_stack_false",
			reqID:        "req-4ch-stack-false",
			stack:        false,
			panicVal:     "boom-without-stack",
			wantStatus:   http.StatusInternalServerError,
			wantPanicMsg: "[Recovery from panic]",
			wantStack:    false,
		},
		{
			name:       "broken_pipe",
			reqID:      "req-4ch-broken-pipe",
			stack:      true,
			brokenPipe: true,
			panicVal: &net.OpError{
				Op:  "write",
				Err: &os.SyscallError{Syscall: "write", Err: errors.New("broken pipe")},
			},
			wantStatus:   http.StatusOK, // brokenPipe 只 Abort 不写状态码，httptest.ResponseRecorder 默认 200
			wantPanicMsg: "/work",
			wantStack:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			initOnce = sync.Once{}
			if err := Init(InitConfig{
				Output: OutputFile,
				JSON:   true,
				Dir:    dir,
			}); err != nil {
				t.Fatalf("Init failed: %v", err)
			}
			t.Cleanup(Shutdown)

			r := gin.New()
			r.Use(func(c *gin.Context) {
				if id := c.GetHeader("X-Request-ID"); id != "" {
					c.Request = c.Request.WithContext(WithRequestID(c.Request.Context(), id))
				}
				c.Next()
			})
			r.Use(GinzapWithConfig(GetAccessLog(), &Config{DefaultLevel: zapcore.InfoLevel}))
			r.Use(RecoveryWithZap(GetRecoveryLog(), tc.stack))
			r.GET("/work", func(c *gin.Context) {
				ctx := c.Request.Context()
				FromContext(ctx).Info("app-step")
				WithContext(ctx, GetDalLog()).Info("dal-step")
				panic(tc.panicVal)
			})

			req := httptest.NewRequest(http.MethodGet, "/work", nil)
			req.Header.Set("X-Request-ID", tc.reqID)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}

			Shutdown()

			checkSingleLine := func(rel, wantChannel string) map[string]any {
				data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
				if err != nil {
					t.Fatalf("read %s: %v", rel, err)
				}
				lines := strings.Split(strings.TrimSpace(string(data)), "\n")
				if len(lines) != 1 || lines[0] == "" {
					t.Fatalf("%s expected 1 JSON line, got %d: %q", rel, len(lines), string(data))
				}
				m := assertSingleRequestID(t, lines[0], tc.reqID)
				if ch, _ := m["channel"].(string); ch != wantChannel {
					t.Fatalf("%s channel = %#v, want %q (line=%s)", rel, m["channel"], wantChannel, lines[0])
				}
				return m
			}

			appRec := checkSingleLine("info/info.log", string(ChannelInfo))
			if appRec["msg"] != "app-step" {
				t.Fatalf("app msg = %#v, want app-step", appRec["msg"])
			}

			dalRec := checkSingleLine("dal/dal.log", string(ChannelDAL))
			if dalRec["msg"] != "dal-step" {
				t.Fatalf("dal msg = %#v, want dal-step", dalRec["msg"])
			}

			accessRec := checkSingleLine("access/access.log", string(ChannelAccess))
			if accessRec["path"] != "/work" {
				t.Fatalf("access path = %#v, want /work", accessRec["path"])
			}
			if tc.brokenPipe {
				if errs, ok := accessRec["errors"].([]any); !ok || len(errs) == 0 {
					t.Fatalf("brokenPipe access log must record gin error, got %v", accessRec)
				}
			} else if accessRec["status"] != float64(http.StatusInternalServerError) {
				t.Fatalf("access status = %#v, want 500", accessRec["status"])
			}

			panicRec := checkSingleLine("panic/panic.log", string(ChannelPanic))
			if panicRec["msg"] != tc.wantPanicMsg {
				t.Fatalf("panic msg = %#v, want %q", panicRec["msg"], tc.wantPanicMsg)
			}
			stackVal, hasStack := panicRec["stack"].(string)
			if tc.wantStack && (!hasStack || strings.TrimSpace(stackVal) == "") {
				t.Fatalf("expected non-empty stack in recovery log, got %v", panicRec)
			}
			if !tc.wantStack && hasStack {
				t.Fatalf("did not expect stack in recovery log, got %q", stackVal)
			}
		})
	}
}

// 并发隔离验收：多 goroutine 并发发送带不同 request_id 的请求（含正常请求与 panic 请求），
// 核对 app / access / recovery / dal 四路日志的 request_id 与请求 tag 严格一一对应，零串号。
func TestContext_ConcurrentRequestIsolation(t *testing.T) {
	prevBase := baseLogPtr.Load()
	t.Cleanup(func() { baseLogPtr.Store(prevBase) })

	appLog, appBuf := newSyncJSONLogger(zapcore.InfoLevel)
	accessLog, accessBuf := newSyncJSONLogger(zapcore.InfoLevel)
	recoveryLog, recoveryBuf := newSyncJSONLogger(zapcore.InfoLevel)
	dalLog, dalBuf := newSyncJSONLogger(zapcore.InfoLevel)
	baseLogPtr.Store(appLog)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		if id := c.GetHeader("X-Request-ID"); id != "" {
			c.Request = c.Request.WithContext(WithRequestID(c.Request.Context(), id))
		}
		c.Next()
	})
	r.Use(GinzapWithConfig(accessLog, &Config{DefaultLevel: zapcore.InfoLevel}))
	r.Use(RecoveryWithZap(recoveryLog, false))

	r.GET("/ok/:tag", func(c *gin.Context) {
		tag := c.Param("tag")
		ctx := c.Request.Context()
		FromContext(ctx).Info("app-ok", zap.String("tag", tag))
		WithContext(ctx, dalLog).Info("dal-ok", zap.String("tag", tag))
		c.String(http.StatusOK, RequestID(ctx))
	})
	r.GET("/panic/:tag", func(c *gin.Context) {
		tag := c.Param("tag")
		ctx := c.Request.Context()
		FromContext(ctx).Info("app-panic", zap.String("tag", tag))
		WithContext(ctx, dalLog).Info("dal-panic", zap.String("tag", tag))
		panic("boom-" + tag)
	})

	const (
		goroutines   = 16
		perGoroutine = 8
	)
	totalRequests := goroutines * perGoroutine
	expectedPanicTags := make(map[string]bool, totalRequests/2)
	expectedAllTags := make(map[string]bool, totalRequests)
	for g := range goroutines {
		for i := range perGoroutine {
			tag := fmt.Sprintf("g%02d-i%02d", g, i)
			expectedAllTags[tag] = true
			if i%2 == 1 {
				expectedPanicTags[tag] = true
			}
		}
	}

	start := make(chan struct{})
	errCh := make(chan string, totalRequests)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			<-start
			for i := range perGoroutine {
				tag := fmt.Sprintf("g%02d-i%02d", gid, i)
				reqID := "req-" + tag
				path := "/ok/" + tag
				wantCode := http.StatusOK
				if i%2 == 1 {
					path = "/panic/" + tag
					wantCode = http.StatusInternalServerError
				}
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("X-Request-ID", reqID)
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != wantCode {
					errCh <- fmt.Sprintf("%s status=%d want %d", path, w.Code, wantCode)
					continue
				}
				if i%2 == 0 && w.Body.String() != reqID {
					errCh <- fmt.Sprintf("%s body=%q want %q", path, w.Body.String(), reqID)
				}
			}
		}(g)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}

	verifyTaggedLogs := func(channelName string, lines []string, wantCount int, extractTag func(map[string]any) string) map[string]bool {
		if len(lines) != wantCount {
			t.Fatalf("%s log count = %d, want %d", channelName, len(lines), wantCount)
		}
		seen := make(map[string]bool, wantCount)
		for _, line := range lines {
			m := decodeJSONLine(t, line)
			if n := topLevelJSONKeyCount(t, line, "request_id"); n != 1 {
				t.Fatalf("%s top-level request_id count = %d, want 1 (line=%s)", channelName, n, line)
			}
			tag := extractTag(m)
			if tag == "" {
				t.Fatalf("%s failed to extract tag from %s", channelName, line)
			}
			wantReqID := "req-" + tag
			if gotReqID, _ := m["request_id"].(string); gotReqID != wantReqID {
				t.Fatalf("%s cross-request leak: tag=%q got request_id=%q want %q", channelName, tag, gotReqID, wantReqID)
			}
			if seen[tag] {
				t.Fatalf("%s duplicate log for tag %q", channelName, tag)
			}
			seen[tag] = true
		}
		return seen
	}

	seenApp := verifyTaggedLogs("app", appBuf.lines(), totalRequests, func(m map[string]any) string {
		tag, _ := m["tag"].(string)
		return tag
	})
	seenDAL := verifyTaggedLogs("dal", dalBuf.lines(), totalRequests, func(m map[string]any) string {
		tag, _ := m["tag"].(string)
		return tag
	})
	seenAccess := verifyTaggedLogs("access", accessBuf.lines(), totalRequests, func(m map[string]any) string {
		p, _ := m["path"].(string)
		p = strings.TrimPrefix(p, "/ok/")
		p = strings.TrimPrefix(p, "/panic/")
		return p
	})
	seenRecovery := verifyTaggedLogs("recovery", recoveryBuf.lines(), len(expectedPanicTags), func(m map[string]any) string {
		e, _ := m["error"].(string)
		return strings.TrimPrefix(e, "boom-")
	})

	for tag := range expectedAllTags {
		if !seenApp[tag] || !seenDAL[tag] || !seenAccess[tag] {
			t.Fatalf("missing tag %q in channels (app=%v dal=%v access=%v)", tag, seenApp[tag], seenDAL[tag], seenAccess[tag])
		}
	}
	for tag := range expectedPanicTags {
		if !seenRecovery[tag] {
			t.Fatalf("missing panic tag %q in recovery channel", tag)
		}
	}
}

func TestGinzapWithConfig_ContextMergeDedupJSON(t *testing.T) {
	const autoReqID = "req-auto-gin"

	serve := func(t *testing.T, ctxFn Fn, setupReq func(c *gin.Context)) string {
		t.Helper()
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(GinzapWithConfig(zl, &Config{
			DefaultLevel: zapcore.InfoLevel,
			Context:      ctxFn,
		}))
		r.GET("/merge", func(c *gin.Context) {
			if setupReq != nil {
				setupReq(c)
			}
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodGet, "/merge", nil)
		req = req.WithContext(WithRequestID(req.Context(), autoReqID))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		return strings.TrimSpace(buf.String())
	}

	t.Run("nil Context injects top-level request_id", func(t *testing.T) {
		line := serve(t, nil, nil)
		assertSingleRequestID(t, line, autoReqID)
	})

	t.Run("top-level Config.Context overrides request_id with single key", func(t *testing.T) {
		line := serve(t, func(*gin.Context) []zapcore.Field {
			return []zapcore.Field{
				zap.String("request_id", "req-override"),
				zap.String("tenant", "t-1"),
			}
		}, nil)
		m := assertSingleRequestID(t, line, "req-override")
		if m["tenant"] != "t-1" {
			t.Fatalf("tenant = %#v, want t-1", m["tenant"])
		}
	})

	t.Run("non-conflicting Config.Context coexists with request_id", func(t *testing.T) {
		line := serve(t, func(*gin.Context) []zapcore.Field {
			return []zapcore.Field{zap.String("user_id", "u-42")}
		}, nil)
		m := assertSingleRequestID(t, line, autoReqID)
		if m["user_id"] != "u-42" {
			t.Fatalf("user_id = %#v, want u-42", m["user_id"])
		}
	})

	t.Run("Namespace meta with request_id does not suppress top-level request_id", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			fields []zapcore.Field
		}{
			{
				name:   "namespace_first",
				fields: []zapcore.Field{zap.Namespace("meta"), zap.String("request_id", "req-nested")},
			},
			{
				name:   "top_field_then_namespace",
				fields: []zapcore.Field{zap.String("env", "prod"), zap.Namespace("meta"), zap.String("request_id", "req-nested")},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fields := tc.fields
				line := serve(t, func(*gin.Context) []zapcore.Field { return fields }, nil)
				m := assertSingleRequestID(t, line, autoReqID)
				meta, ok := m["meta"].(map[string]any)
				if !ok || meta["request_id"] != "req-nested" {
					t.Fatalf("meta.request_id = %#v, want req-nested (line=%s)", m["meta"], line)
				}
			})
		}
	})

	t.Run("zap.Skip does not suppress top-level request_id", func(t *testing.T) {
		lineOnlySkip := serve(t, func(*gin.Context) []zapcore.Field {
			return []zapcore.Field{zap.Skip()}
		}, nil)
		assertSingleRequestID(t, lineOnlySkip, autoReqID)

		lineSkipAndExtra := serve(t, func(*gin.Context) []zapcore.Field {
			return []zapcore.Field{zap.Skip(), zap.String("extra", "kept")}
		}, nil)
		m := assertSingleRequestID(t, lineSkipAndExtra, autoReqID)
		if m["extra"] != "kept" {
			t.Fatalf("extra = %#v, want kept", m["extra"])
		}

		lineSkipThenOverride := serve(t, func(*gin.Context) []zapcore.Field {
			return []zapcore.Field{zap.Skip(), zap.String("request_id", "req-after-skip")}
		}, nil)
		assertSingleRequestID(t, lineSkipThenOverride, "req-after-skip")
	})

	t.Run("downstream WithRequestID after GinzapWithConfig is captured", func(t *testing.T) {
		line := serve(t, nil, func(c *gin.Context) {
			c.Request = c.Request.WithContext(WithRequestID(c.Request.Context(), "req-late-middleware"))
		})
		assertSingleRequestID(t, line, "req-late-middleware")
	})
}
