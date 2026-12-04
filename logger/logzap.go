package logger

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"os"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/TomWu-Alchemi/project-framework/internal/logutil"
	"github.com/TomWu-Alchemi/project-framework/redact"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

type Fn func(c *gin.Context) []zapcore.Field

// Skipper is a function to skip logs based on provided Context
type Skipper func(c *gin.Context) bool

// ZapLogger is the minimal logger interface compatible with zap.Logger
type ZapLogger interface {
	Info(msg string, fields ...zap.Field)
	Error(msg string, fields ...zap.Field)
}

// levelLogger is an optional capability probed by GinzapWithConfig: loggers
// implementing it can emit at an arbitrary zapcore.Level, so conf.DefaultLevel
// is honored exactly instead of being mapped onto Info/Error.
//
// *zap.Logger satisfies this interface natively (its Log method has exactly
// this signature; zap.Field is an alias of zapcore.Field).
type levelLogger interface {
	Log(lvl zapcore.Level, msg string, fields ...zap.Field)
}

// Config is config setting for Ginzap
type Config struct {
	TimeFormat      string
	UTC             bool
	SkipPaths       []string
	SkipPathRegexps []*regexp.Regexp
	Context         Fn
	DefaultLevel    zapcore.Level
	// Skipper indicates which logs should not be written. Optional.
	Skipper Skipper
	// Redaction 控制访问日志脱敏策略；nil 时使用 redact.DefaultPolicy()。
	Redaction *redact.Policy
}

// RecoveryConfig 控制 CustomRecoveryWithConfig 的堆栈输出、恢复回调与日志脱敏策略。
type RecoveryConfig struct {
	Stack     bool
	Recovery  gin.RecoveryFunc
	Redaction *redact.Policy
}

// Ginzap returns a gin.HandlerFunc (middleware) that logs requests using uber-go/zap.
//
// Requests with errors are logged using zap.Error().
// Requests without errors are logged using conf.DefaultLevel (InfoLevel by default).
//
// It receives:
//  1. A time package format string (e.g. time.RFC3339).
//  2. A boolean stating whether to use UTC time zone or local.
func Ginzap(logger ZapLogger, timeFormat string, utc bool) gin.HandlerFunc {
	return GinzapWithConfig(logger, &Config{TimeFormat: timeFormat, UTC: utc, DefaultLevel: zapcore.InfoLevel})
}

// GinzapWithConfig returns a gin.HandlerFunc using configs
func GinzapWithConfig(logger ZapLogger, conf *Config) gin.HandlerFunc {
	if logger == nil {
		logger = zap.NewNop()
	}
	if conf == nil {
		// P3-11: 防御 nil conf；TimeFormat 空、DefaultLevel=Info 与旧默认一致。
		conf = &Config{DefaultLevel: zapcore.InfoLevel}
	}
	policy := redact.Effective(conf.Redaction)
	skipPaths := make(map[string]bool, len(conf.SkipPaths))
	for _, path := range conf.SkipPaths {
		skipPaths[path] = true
	}

	return func(c *gin.Context) {
		start := time.Now()
		// some evil middlewares modify this values
		path := c.Request.URL.Path
		query := c.Request.URL.RawQuery
		skipByPath := skipPaths[path]
		if !skipByPath {
			for _, reg := range conf.SkipPathRegexps {
				if reg.MatchString(path) {
					skipByPath = true
					break
				}
			}
		}

		bodyStr := ""
		var bodyReadErr error
		var bodyTruncatedAtRead bool
		// bodyOriginalLen 是"日志口径的原始 body 长度"，供占位符 N 与下方 body_size 复用。
		// 未截断时即 len(bodyStr)；截断时 bodyStr 只剩已读前缀（恒为 MaxLogBytes），
		// 需要用 ContentLength 尽量还原真实长度；ContentLength 不可用（未知为 -1，
		// 或不大于已读前缀）时退化为已读到的下界。必须在本块内、bodyStr 被占位/脱敏
		// 替换之前算出——替换后 len(bodyStr) 不再代表原始长度。
		bodyOriginalLen := 0
		if !skipByPath {
			var logged []byte
			logged, bodyTruncatedAtRead, bodyReadErr = snapshotRequestBody(c.Request)
			bodyStr = string(logged)
			bodyOriginalLen = len(bodyStr)
			if bodyTruncatedAtRead || bodyReadErr != nil {
				if cl := c.Request.ContentLength; cl > int64(bodyOriginalLen) && cl <= int64(math.MaxInt) {
					bodyOriginalLen = int(cl)
				}
			}
			// 空 body（如未带 Content-Type 的 GET 或未知长度的 0 字节读错误）不占位、不脱敏，保持空串；
			// 若读体出错前已由 Content-Length 明确声明非空载荷，则仍须输出占位符与 body_size。
			if bodyStr != "" || bodyTruncatedAtRead || (bodyReadErr != nil && bodyOriginalLen > 0) {
				bodyStr, _ = policy.RedactBody(redact.BodyInput{
					Body:            bodyStr,
					OriginalLen:     bodyOriginalLen,
					ContentType:     c.GetHeader("Content-Type"),
					ContentEncoding: c.GetHeader("Content-Encoding"),
					Truncated:       bodyTruncatedAtRead,
					ReadErr:         bodyReadErr != nil,
				})
			}
		}
		c.Next()
		track := !skipByPath
		if track && conf.Skipper != nil && conf.Skipper(c) {
			track = false
		}

		if track {
			end := time.Now()
			latency := end.Sub(start)
			if conf.UTC {
				end = end.UTC()
			}

			loggedQuery, queryTruncated, querySize := logutil.TruncateString(policy.RedactQuery(query))
			clientIP := c.ClientIP()
			if isClientIPRedacted(clientIP, c.Request.Header, policy) {
				clientIP = redact.FilteredHeaderValue
			}
			userAgent := c.Request.UserAgent()
			if policy.IsSensitiveHeader("User-Agent") && len(c.Request.Header["User-Agent"]) > 0 {
				userAgent = redact.FilteredHeaderValue
			}

			fields := []zapcore.Field{
				zap.Int("status", c.Writer.Status()),
				zap.String("method", c.Request.Method),
				zap.String("path", path),
				zap.String("query", loggedQuery),
				zap.Bool("query_truncated", queryTruncated),
				zap.Int("query_size", querySize),
				zap.String("ip", clientIP),
				zap.String("user-agent", userAgent),
				zap.Int64("latency", latency.Milliseconds()),
				zap.Object("headers", headerLogObject{headers: c.Request.Header, policy: policy}),
			}
			if conf.TimeFormat != "" {
				fields = append(fields, zap.String("time", end.Format(conf.TimeFormat)))
			}
			if bodyReadErr != nil {
				fields = append(fields, zap.Error(bodyReadErr))
			}
			if len(bodyStr) > 0 || bodyTruncatedAtRead || (bodyReadErr != nil && bodyOriginalLen > 0) {
				loggedBody, bodyTruncated, _ := logutil.TruncateString(bodyStr)
				if bodyTruncatedAtRead {
					bodyTruncated = true
				}
				fields = append(fields,
					zap.String("body", loggedBody),
					zap.Bool("body_truncated", bodyTruncated),
					zap.Int("body_size", bodyOriginalLen),
				)
			}

			ctxFields := ContextFields(c.Request.Context())
			if conf.Context != nil {
				fields = append(fields, mergeContextFields(ctxFields, conf.Context(c))...)
			} else if len(ctxFields) > 0 {
				fields = append(fields, ctxFields...)
			}

			if len(c.Errors) > 0 {
				// 多条 gin 错误合并为一条日志，避免 body/header 重复 N 遍。
				msgs := c.Errors.Errors()
				fields = append(fields, zap.Strings("errors", msgs))
				logger.Error(msgs[0], fields...)
			} else if ll, ok := logger.(levelLogger); ok {
				ll.Log(conf.DefaultLevel, "http", fields...)
			} else if conf.DefaultLevel <= zapcore.InfoLevel {
				logger.Info("http", fields...)
			} else {
				logger.Error("http", fields...)
			}
		}
	}
}

// isClientIPRedacted 检查派生的 clientIP 是否命中任一敏感请求头（含逗号分隔条目与
// Forwarded 的 for=... 形式），覆盖 Gin 默认及任意自定义 RemoteIPHeaders / TrustedPlatform，
// 即使转发头值恰好等于 RemoteIP() 也会同步脱敏。
func isClientIPRedacted(clientIP string, headers http.Header, policy *redact.Policy) bool {
	if clientIP == "" || policy.IsNoop() || len(headers) == 0 {
		return false
	}
	clientAddr, err := netip.ParseAddr(clientIP)
	clientIsAddr := err == nil
	if clientIsAddr {
		clientAddr = clientAddr.Unmap()
	}
	for k, vals := range headers {
		if !policy.IsSensitiveHeader(k) {
			continue
		}
		for _, raw := range vals {
			// Gin 的 TrustedPlatform 会原样返回整个头值（可能含逗号），须先与原始头值比对再拆分。
			if raw == clientIP || strings.TrimSpace(raw) == clientIP {
				return true
			}
			for part := range strings.SplitSeq(raw, ",") {
				if headerEntryMatchesIP(part, clientIP, clientAddr, clientIsAddr) {
					return true
				}
			}
		}
	}
	return false
}

func headerEntryMatchesIP(entry, clientIP string, clientAddr netip.Addr, clientIsAddr bool) bool {
	s := strings.TrimSpace(entry)
	if s == "" {
		return false
	}
	if matchesIPCandidate(s, clientIP, clientAddr, clientIsAddr) {
		return true
	}
	// 兼容 RFC 7239 Forwarded 头（例如 for="203.0.113.77:8080";proto=https）。
	if strings.ContainsRune(s, ';') || len(s) >= 4 && strings.EqualFold(s[:4], "for=") {
		for param := range strings.SplitSeq(s, ";") {
			p := strings.TrimSpace(param)
			if len(p) >= 4 && strings.EqualFold(p[:4], "for=") {
				cand := strings.Trim(strings.TrimSpace(p[4:]), `"`)
				if matchesIPCandidate(cand, clientIP, clientAddr, clientIsAddr) {
					return true
				}
			}
		}
	}
	return false
}

func matchesIPCandidate(cand, clientIP string, clientAddr netip.Addr, clientIsAddr bool) bool {
	if cand == clientIP {
		return true
	}
	if !clientIsAddr {
		return false
	}
	if addr, err := netip.ParseAddr(cand); err == nil {
		return addr.Unmap() == clientAddr
	}
	if ap, err := netip.ParseAddrPort(cand); err == nil {
		return ap.Addr().Unmap() == clientAddr
	}
	if strings.HasPrefix(cand, "[") && strings.HasSuffix(cand, "]") {
		if addr, err := netip.ParseAddr(cand[1 : len(cand)-1]); err == nil {
			return addr.Unmap() == clientAddr
		}
	}
	return false
}

type bodyRestore struct {
	io.Reader
	c io.Closer
}

func (b bodyRestore) Close() error {
	if b.c == nil {
		return nil
	}
	return b.c.Close()
}

// snapshotRequestBody copies at most logutil.MaxLogBytes+1 from the request for
// logging, then restores the full body (prefix + remainder) for downstream handlers.
func snapshotRequestBody(r *http.Request) ([]byte, bool, error) {
	if r == nil || r.Body == nil {
		return nil, false, nil
	}
	orig := r.Body
	buf, err := io.ReadAll(io.LimitReader(orig, int64(logutil.MaxLogBytes)+1))
	r.Body = bodyRestore{Reader: io.MultiReader(bytes.NewReader(buf), orig), c: orig}
	if err != nil {
		return buf, false, err
	}
	logged, truncated, _ := logutil.TruncateBytes(buf)
	return logged, truncated, nil
}

func defaultHandleRecovery(c *gin.Context, err any) {
	c.AbortWithStatus(http.StatusInternalServerError)
}

// RecoveryWithZap returns a gin.HandlerFunc (middleware)
// that recovers from any panics and logs requests using uber-go/zap.
func RecoveryWithZap(logger ZapLogger, stack bool) gin.HandlerFunc {
	return CustomRecoveryWithZap(logger, stack, defaultHandleRecovery)
}

// CustomRecoveryWithZap returns a gin.HandlerFunc (middleware) with a custom recovery handler
// that recovers from any panics and logs requests using uber-go/zap.
func CustomRecoveryWithZap(logger ZapLogger, stack bool, recovery gin.RecoveryFunc) gin.HandlerFunc {
	return CustomRecoveryWithConfig(logger, &RecoveryConfig{
		Stack:    stack,
		Recovery: recovery,
	})
}

// CustomRecoveryWithConfig returns a gin.HandlerFunc (middleware) with configurable
// stack trace, custom recovery handler, and redaction policy.
func CustomRecoveryWithConfig(logger ZapLogger, conf *RecoveryConfig) gin.HandlerFunc {
	if logger == nil {
		logger = zap.NewNop()
	}
	if conf == nil {
		conf = &RecoveryConfig{}
	}
	recovery := conf.Recovery
	if recovery == nil {
		recovery = defaultHandleRecovery
	}
	stack := conf.Stack
	policy := redact.Effective(conf.Redaction)

	return func(c *gin.Context) {
		defer func() {
			if err := recover(); err != nil {
				// F-30：errors.As 识别包装过的 *net.OpError（直接断言会漏判）；
				// panic 值可能不是 error，先做类型断言再 As。
				var brokenPipe bool
				if e, ok := err.(error); ok {
					var ne *net.OpError
					if errors.As(e, &ne) {
						if se, ok := ne.Err.(*os.SyscallError); ok {
							msg := strings.ToLower(se.Error())
							brokenPipe = strings.Contains(msg, "broken pipe") ||
								strings.Contains(msg, "connection reset by peer")
						}
					}
				}

				// F-21：dump 前对克隆请求脱敏（敏感头 + 派生 Host/TransferEncoding + query），
				// 避免凭据明文进入 panic 日志。Clone 不消费 Body，不影响原请求。
				reqCopy := c.Request.Clone(c.Request.Context())
				reqCopy.Header = filterSensitiveHeadersWithPolicy(reqCopy.Header, policy)
				if policy.IsSensitiveHeader("Host") && reqCopy.Host != "" {
					reqCopy.Host = redact.FilteredHeaderValue
				}
				if policy.IsSensitiveHeader("Transfer-Encoding") {
					reqCopy.TransferEncoding = nil
				}
				if !policy.IsNoop() && reqCopy.URL.User != nil {
					reqCopy.URL.User = nil
				}
				reqCopy.URL.RawQuery = policy.RedactQuery(reqCopy.URL.RawQuery)
				reqCopy.RequestURI = reqCopy.URL.RequestURI()
				httpRequest, _ := httputil.DumpRequest(reqCopy, false)
				ctxFields := ContextFields(c.Request.Context())
				if brokenPipe {
					fields := []zap.Field{
						zap.Any("error", err),
						zap.String("request", string(httpRequest)),
					}
					if len(ctxFields) > 0 {
						fields = append(fields, ctxFields...)
					}
					logger.Error(c.Request.URL.Path, fields...)
					if e, ok := err.(error); ok {
						_ = c.Error(e)
					} else {
						_ = c.Error(fmt.Errorf("%v", err))
					}
					c.Abort()
					return
				}

				fields := []zap.Field{
					zap.Time("time", time.Now()),
					zap.Any("error", err),
					zap.String("request", string(httpRequest)),
				}
				if stack {
					fields = append(fields, zap.String("stack", string(debug.Stack())))
				}
				if len(ctxFields) > 0 {
					fields = append(fields, ctxFields...)
				}
				logger.Error("[Recovery from panic]", fields...)
				recovery(c, err)
			}
		}()
		c.Next()
	}
}

// 下面四个包内辅助函数委托给 redact.DefaultPolicy()，保留供包内既有单元测试与基准测试直接调用。

func filterSensitiveDataForJson(body string) string {
	return redact.DefaultPolicy().RedactJSON(body)
}

func filterSensitiveQuery(raw string) string {
	return redact.DefaultPolicy().RedactQuery(raw)
}

func hasUnmaskedPassword(s string) bool {
	return redact.DefaultPolicy().HasUnmaskedSensitiveValue(s)
}

func isSensitiveHeader(name string) bool {
	return redact.DefaultPolicy().IsSensitiveHeader(name)
}

func filterSensitiveHeaders(headers http.Header) map[string][]string {
	return filterSensitiveHeadersWithPolicy(headers, redact.DefaultPolicy())
}

// filterSensitiveHeadersWithPolicy 过滤敏感请求头，仅 Recovery 路径使用（DumpRequest 需要 map 形态）。
func filterSensitiveHeadersWithPolicy(headers http.Header, policy *redact.Policy) map[string][]string {
	filtered := make(map[string][]string, len(headers))
	for k, v := range headers {
		if policy.IsSensitiveHeader(k) {
			filtered[k] = filteredHeaderValue
		} else {
			filtered[k] = v
		}
	}
	return filtered
}

// maxStackHeaderKeys 是栈上排序缓冲可容纳的头数量：常见请求头 10~30 个，落在
// 该阈值内时键切片不逃逸到堆；超出才退化为一次堆分配。
const maxStackHeaderKeys = 32

// headerLogObject 是绑定了 *redact.Policy 的 http.Header 日志编码视图（P-1.4 零中间 map、零反射）。
type headerLogObject struct {
	headers http.Header
	policy  *redact.Policy
}

// headerValues 把 []string 适配为 zapcore.ArrayMarshaler，逐元素 AppendString，
// 保持编码形态为字符串数组（不收成单个 string）。
type headerValues []string

func (v headerValues) MarshalLogArray(enc zapcore.ArrayEncoder) error {
	for _, s := range v {
		enc.AppendString(s)
	}
	return nil
}

// filteredHeaderValue 是敏感头的占位值：包级只读、仅被读取，避免每次分配。
var filteredHeaderValue = []string{redact.FilteredHeaderValue}

// MarshalLogObject 逐个头写出，命中敏感头时改用只读占位值。空 header 自然输出 {}。
func (p headerLogObject) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	h := p.headers
	policy := redact.Effective(p.policy)
	var stack [maxStackHeaderKeys]string
	keys := stack[:0]
	if len(h) > len(stack) {
		keys = make([]string, 0, len(h))
	}
	for k := range h {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		vs := h[k]
		if policy.IsSensitiveHeader(k) {
			vs = filteredHeaderValue
		}
		if err := enc.AddArray(k, headerValues(vs)); err != nil {
			return err
		}
	}
	return nil
}
