package httpclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/TomWu-Alchemi/project-framework/internal/logctx"
	"github.com/TomWu-Alchemi/project-framework/internal/logutil"
	"github.com/TomWu-Alchemi/project-framework/redact"
	"github.com/bytedance/sonic"
	"go.uber.org/zap"
)

const (
	maxResponseBytes       = 10 << 20
	retryBaseDelay         = 50 * time.Millisecond
	retryMaxDelay          = 2 * time.Second
	defaultTimeout         = 10 * time.Second
	defaultMaxConnsPerHost = 256
	maxRetryAfter          = 30 * time.Second
)

type DalHttpClient struct {
	httpClient *http.Client
	dalLog     *zap.Logger
	redaction  *redact.Policy
}

type DalHttpClientConf struct {
	Timeout time.Duration
	// MaxConnsPerHost 限制每个主机的最大在途连接数。<=0 时使用 defaultMaxConnsPerHost（256）。
	MaxConnsPerHost int
	// DalLog 为 DAL 日志器（记录本条请求的全量 path/header/data/response）。
	// nil 表示**不记录任何 DAL 日志**：这是显式 opt-in 设计——DAL 日志是全量
	// 请求/响应记录，未注入时既不产生日志，也不占用全局日志通道（本字段与
	// logger.GetDalLog() 相互独立，nil 不会回退全局 DAL 日志）。
	DalLog *zap.Logger
	// Redaction 控制 DAL 日志脱敏策略；nil 时使用 redact.DefaultPolicy()。
	Redaction *redact.Policy
}

var (
	ErrFailedRequest    = errors.New("failed request")
	ErrNilClient        = errors.New("httpclient: nil client")
	errTooManyRedirects = errors.New("stopped after 10 redirects")
)

func NewDalHttpClient(conf DalHttpClientConf) *DalHttpClient {
	if conf.Timeout <= 0 {
		conf.Timeout = defaultTimeout
	}
	maxConns := conf.MaxConnsPerHost
	if maxConns <= 0 {
		maxConns = defaultMaxConnsPerHost
	}
	// F-26：宿主可能替换 http.DefaultTransport（测试注入 / APM 仪器化的常见做法），
	// 硬类型断言会让构造直接 panic。ok 断言失败时兜底自建 Transport，
	// 其余字段对齐 http.DefaultTransport 的默认值。
	t, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		t = t.Clone()
	} else {
		t = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ForceAttemptHTTP2:     true,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
	}
	t.MaxIdleConns = 100
	t.MaxIdleConnsPerHost = 100
	t.IdleConnTimeout = 60 * time.Second
	t.MaxConnsPerHost = maxConns
	return &DalHttpClient{
		httpClient: &http.Client{
			Timeout:       conf.Timeout,
			Transport:     t,
			CheckRedirect: checkRedirect,
		},
		dalLog:    conf.DalLog,
		redaction: redact.Effective(conf.Redaction),
	}
}

func (c *DalHttpClient) policy() *redact.Policy {
	if c == nil {
		return redact.DefaultPolicy()
	}
	return redact.Effective(c.redaction)
}

// checkRedirect 最多跟随 10 次；跨主机时删除 X-Api-Key（Authorization/Cookie 等仍由标准库剥离）。
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errTooManyRedirects
	}
	if len(via) > 0 && req.URL.Hostname() != via[0].URL.Hostname() {
		req.Header.Del("X-Api-Key")
	}
	return nil
}

func isSuccessStatus(code int) bool {
	return code >= 200 && code < 300
}

// isRetryableStatus 仅对可能瞬时的状态码重试：429 / 500 / 502 / 503 / 504。
// 501、505 及其它未列出的 5xx 不重试。
func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func retryBackoff(attempt int) time.Duration {
	backoff := retryMaxDelay
	if attempt < 6 {
		backoff = min(retryBaseDelay<<attempt, retryMaxDelay)
	}
	j := backoff / 10
	if j > 0 {
		backoff += time.Duration(rand.Int64N(int64(2*j)+1)) - j
	}
	if backoff < 0 {
		backoff = 0
	}
	return backoff
}

func parseRetryAfter(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	if sec, err := strconv.Atoi(v); err == nil {
		if sec < 0 {
			return 0, true
		}
		return time.Duration(sec) * time.Second, true
	}
	t, err := time.Parse(http.TimeFormat, v)
	if err != nil {
		return 0, false
	}
	d := time.Until(t)
	if d < 0 {
		d = 0
	}
	return d, true
}

// combineRetryWait 将 backoff 与（可选的）Retry-After 合并并封顶，便于单测且不 sleep。
func combineRetryWait(backoff time.Duration, status int, retryAfter string) time.Duration {
	wait := backoff
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		if d, ok := parseRetryAfter(retryAfter); ok && d > wait {
			wait = d
		}
	}
	if wait > maxRetryAfter {
		return maxRetryAfter
	}
	return wait
}

func retryWait(resp *http.Response, attempt int) time.Duration {
	backoff := retryBackoff(attempt)
	if resp == nil {
		return combineRetryWait(backoff, 0, "")
	}
	return combineRetryWait(backoff, resp.StatusCode, resp.Header.Get("Retry-After"))
}

func waitRetry(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ctxErrWithLast 在 ctx 已结束的返回点上附带最后一次业务错误，避免调用方
// 只看到 context deadline exceeded / canceled 而丢失真实失败原因。
// 双 %w 保留两条错误链：errors.Is/As 对 ctx 错误与 lastErr 均可命中。
func ctxErrWithLast(ctxErr, lastErr error) error {
	if ctxErr == nil {
		// 防御分支：调用点的 ctxErr 均取自 ctx.Err()/waitRetry，实际不会为 nil。
		return lastErr
	}
	if lastErr == nil || errors.Is(lastErr, ctxErr) {
		// 去重：请求因 ctx 结束而失败时 lastErr 常与 ctxErr 同源（如 *url.Error
		// 包装 context.DeadlineExceeded），此时只返回 ctxErr，避免输出重复的
		// "context deadline exceeded (last err: context deadline exceeded)"。
		return ctxErr
	}
	return fmt.Errorf("%w (last err: %w)", ctxErr, lastErr)
}

// readResponseBody 成功响应最多读取 maxResponseBytes（MaxBytesReader）；
// 非 2xx 最多读取 logutil.MaxLogBytes（LimitReader，超限不返回 MaxBytesError）。
// 当 probeForLog 为 true（即开启 DAL 日志）且非 2xx 正好读满 logutil.MaxLogBytes 时，
// 额外探测 1 字节以区分「恰好 256KiB 完整」「已截断」与「完整性未知」，探测错误绝不影响业务重试。
func readResponseBody(resp *http.Response, probeForLog bool) (body []byte, truncated bool, originalLen int, incomplete bool, err error) {
	defer resp.Body.Close()
	if isSuccessStatus(resp.StatusCode) {
		resp.Body = http.MaxBytesReader(nil, resp.Body, maxResponseBytes)
		body, err = io.ReadAll(resp.Body)
		return body, false, len(body), false, err
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, int64(logutil.MaxLogBytes)))
	if err != nil {
		return body, false, len(body), false, err
	}
	if !probeForLog || len(body) < logutil.MaxLogBytes {
		return body, false, len(body), false, nil
	}

	var probe [1]byte
	n, probeErr := resp.Body.Read(probe[:1])
	switch {
	case n > 0:
		return body, true, maxContentLength(resp.ContentLength, len(body)+n), false, nil
	case errors.Is(probeErr, io.EOF):
		return body, false, len(body), false, nil
	default:
		// (0, nil) 与 (0, 非 EOF 错误) 均视为完整性未知：仅在日志侧占位，不触发业务重试。
		return body, false, maxContentLength(resp.ContentLength, len(body)), true, nil
	}
}

func maxContentLength(contentLength int64, lowerBound int) int {
	if contentLength > int64(lowerBound) && contentLength <= int64(math.MaxInt) {
		return int(contentLength)
	}
	return lowerBound
}

func formatHeadersForLog(headers map[string]string, policy *redact.Policy) string {
	if len(headers) == 0 {
		return ""
	}
	noop := policy.IsNoop()
	var sb strings.Builder
	sb.Grow(len(headers) * 20)
	for k, v := range headers {
		sb.WriteByte('(')
		sb.WriteString(k)
		sb.WriteByte(':')
		if !noop && policy.IsSensitiveHeader(k) {
			sb.WriteString(redact.FilteredHeaderValue)
		} else {
			sb.WriteString(v)
		}
		sb.WriteString("),")
	}
	return sb.String()
}

func zapDataFields(policy *redact.Policy, jsonData []byte) []zap.Field {
	if policy.IsNoop() {
		return logutil.ZapTruncatedBytes("data", jsonData)
	}
	if len(jsonData) > logutil.MaxLogBytes {
		return []zap.Field{
			zap.String("data", redact.Placeholder(len(jsonData))),
			zap.Bool("data_truncated", true),
			zap.Int("data_size", len(jsonData)),
		}
	}
	logged, _ := policy.RedactBody(redact.BodyInput{
		Body:        string(jsonData),
		OriginalLen: len(jsonData),
		ContentType: "application/json",
	})
	logged, truncated, _ := logutil.TruncateString(logged)
	return []zap.Field{
		zap.String("data", logged),
		zap.Bool("data_truncated", truncated),
		zap.Int("data_size", len(jsonData)),
	}
}

func zapResponseFields(policy *redact.Policy, resp *http.Response, bodyBytes []byte, truncated bool, originalLen int, incomplete bool) []zap.Field {
	if policy.IsNoop() {
		if len(bodyBytes) > logutil.MaxLogBytes {
			return logutil.ZapTruncatedBytes("response", bodyBytes)
		}
		origLen := max(originalLen, len(bodyBytes))
		return []zap.Field{
			zap.ByteString("response", bodyBytes),
			zap.Bool("response_truncated", truncated),
			zap.Int("response_size", origLen),
		}
	}
	if len(bodyBytes) > logutil.MaxLogBytes {
		return []zap.Field{
			zap.String("response", redact.Placeholder(len(bodyBytes))),
			zap.Bool("response_truncated", true),
			zap.Int("response_size", len(bodyBytes)),
		}
	}
	origLen := max(originalLen, len(bodyBytes))
	var contentType, contentEncoding string
	var uncompressed bool
	if resp != nil {
		contentType = resp.Header.Get("Content-Type")
		contentEncoding = resp.Header.Get("Content-Encoding")
		uncompressed = resp.Uncompressed
	}
	logged, _ := policy.RedactBody(redact.BodyInput{
		Body:            string(bodyBytes),
		OriginalLen:     origLen,
		ContentType:     contentType,
		ContentEncoding: contentEncoding,
		Uncompressed:    uncompressed,
		Truncated:       truncated,
		ReadErr:         incomplete,
	})
	logged, postTrunc, _ := logutil.TruncateString(logged)
	return []zap.Field{
		zap.String("response", logged),
		zap.Bool("response_truncated", truncated || postTrunc),
		zap.Int("response_size", origLen),
	}
}

func buildExchangeLogFields(
	policy *redact.Policy,
	status int,
	method string,
	latency int64,
	loggedURL string,
	headerStr string,
	jsonData []byte,
	includeData bool,
	resp *http.Response,
	bodyBytes []byte,
	truncated bool,
	originalLen int,
	incomplete bool,
) []zap.Field {
	logFields := []zap.Field{
		zap.Int("status", status),
		zap.String("method", method),
		zap.Int64("latency_ms", latency),
	}
	logFields = append(logFields, logutil.ZapTruncatedString("path", loggedURL)...)
	if includeData {
		logFields = append(logFields, zapDataFields(policy, jsonData)...)
	}
	logFields = append(logFields, logutil.ZapTruncatedString("header", headerStr)...)
	logFields = append(logFields, zapResponseFields(policy, resp, bodyBytes, truncated, originalLen, incomplete)...)
	return logFields
}

func buildRetryWarnFields(policy *redact.Policy, attempt int, latency int64, loggedURL string, err error, fromReadBody bool) []zap.Field {
	errField := zap.Error(err)
	if !policy.IsNoop() {
		kind := classifyRetryError(err)
		if fromReadBody && kind == "transport_error" {
			kind = "read_error"
		}
		errField = zap.String("error_kind", kind)
	}
	fields := []zap.Field{
		zap.Int("attempt", attempt),
		zap.Int64("latency_ms", latency),
		errField,
	}
	return append(fields, logutil.ZapTruncatedString("path", loggedURL)...)
}

func classifyRetryError(err error) string {
	if err == nil {
		return "transport_error"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return "timeout"
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return "timeout"
	}
	inner := unwrapURLErrors(err)
	if inner != err {
		if netErr, ok := errors.AsType[net.Error](inner); ok && netErr.Timeout() {
			return "timeout"
		}
	}
	if isRedirectError(err, inner) {
		return "redirect_error"
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "dns_error"
	}
	if isTLSError(err, inner) {
		return "tls_error"
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		switch opErr.Op {
		case "dial", "connect":
			return "connect_error"
		case "read":
			return "read_error"
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "read_error"
	}
	return "transport_error"
}

func unwrapURLErrors(err error) error {
	for {
		ue, ok := errors.AsType[*url.Error](err)
		if !ok || ue.Err == nil {
			return err
		}
		err = ue.Err
	}
}

func isRedirectError(err, inner error) bool {
	if errors.Is(err, errTooManyRedirects) || errors.Is(err, http.ErrUseLastResponse) {
		return true
	}
	if inner == nil {
		return false
	}
	msg := inner.Error()
	return strings.HasPrefix(msg, "failed to parse Location header ") || msg == "stopped after 10 redirects"
}

func isTLSError(err, inner error) bool {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*tls.RecordHeaderError](err); ok {
		return true
	}
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*tls.ECHRejectionError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.SystemRootsError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.InsecureAlgorithmError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.ConstraintViolationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnhandledCriticalExtension](err); ok {
		return true
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok && opErr.Op == "remote error" {
		if opErr.Err != nil && strings.HasPrefix(opErr.Err.Error(), "tls: ") {
			return true
		}
	}
	if inner != nil {
		msg := inner.Error()
		if strings.HasPrefix(msg, "tls: ") || strings.HasPrefix(msg, "x509: ") {
			return true
		}
	}
	return false
}

func failedRequest(status int) error {
	return fmt.Errorf("%w: status=%d", ErrFailedRequest, status)
}

func wrapReadBody(err error) error {
	if maxErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return fmt.Errorf("response body exceeds size limit (%d bytes): %w", maxErr.Limit, maxErr)
	}
	return fmt.Errorf("failed to read response body: %w", err)
}

// info 在 DalLog 非 nil 时打一条 Info 级 DAL 日志。
// DalLog == nil 表示**不记录任何 DAL 日志**（显式 opt-in，见 DalHttpClientConf.DalLog），
// 此情况下静默返回，不写日志、不占用全局日志通道。
func (c *DalHttpClient) info(ctx context.Context, msg string, fields ...zap.Field) {
	if c.dalLog == nil {
		return
	}
	c.dalLog.Info(msg, logctx.AppendFields(fields, ctx)...)
}

// warn 在 DalLog 非 nil 时打一条 Warn 级 DAL 日志。
// DalLog == nil 表示**不记录任何 DAL 日志**（显式 opt-in，见 DalHttpClientConf.DalLog），
// 此情况下静默返回，不写日志、不占用全局日志通道。
func (c *DalHttpClient) warn(ctx context.Context, msg string, fields ...zap.Field) {
	if c.dalLog == nil {
		return
	}
	c.dalLog.Warn(msg, logctx.AppendFields(fields, ctx)...)
}

// PostJson marshals data as JSON, POSTs it to rawURL and, unless resp is nil
// or the response is 204/empty, unmarshals the response body into resp.
//
// Design note (P3-5): PostJson never retries, unlike GetWithRetry. POST is not
// idempotent, so replaying it automatically could duplicate the server-side
// effect. Callers that need retries must implement them on top of PostJson
// and guarantee idempotency themselves (for example with an idempotency key).
func (c *DalHttpClient) PostJson(ctx context.Context, rawURL string, headers map[string]string, data any, resp any) error {
	if c == nil || c.httpClient == nil {
		return ErrNilClient
	}
	jsonData, err := sonic.Marshal(data)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}

	var start time.Time
	if c.dalLog != nil {
		start = time.Now()
	}
	rawResponse, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}

	bodyBytes, truncated, originalLen, incomplete, err := readResponseBody(rawResponse, c.dalLog != nil)
	if err != nil {
		return wrapReadBody(err)
	}

	if c.dalLog != nil {
		policy := c.policy()
		logFields := buildExchangeLogFields(
			policy,
			rawResponse.StatusCode,
			http.MethodPost,
			time.Since(start).Milliseconds(),
			policy.SanitizeURL(rawURL),
			formatHeadersForLog(headers, policy),
			jsonData,
			true,
			rawResponse,
			bodyBytes,
			truncated,
			originalLen,
			incomplete,
		)
		if !isSuccessStatus(rawResponse.StatusCode) {
			c.warn(ctx, "PostJson", logFields...)
		} else {
			c.info(ctx, "PostJson", logFields...)
		}
	}

	if !isSuccessStatus(rawResponse.StatusCode) {
		return failedRequest(rawResponse.StatusCode)
	}
	if resp == nil || rawResponse.StatusCode == http.StatusNoContent || len(bodyBytes) == 0 {
		return nil
	}
	return sonic.Unmarshal(bodyBytes, resp)
}

// GetWithRetry issues a GET request and retries on network errors and
// retryable statuses (429 / 500 / 502 / 503 / 504).
//
// maxAttempts is the total number of attempts, not the number of extra
// retries: values below 1 are treated as a single attempt. When all attempts
// are exhausted, the returned error is wrapped as "after %d attempts".
func (c *DalHttpClient) GetWithRetry(ctx context.Context, baseUrl string, params map[string]string, headers map[string]string, maxAttempts int) ([]byte, error) {
	if c == nil || c.httpClient == nil {
		return nil, ErrNilClient
	}
	fullURL := baseUrl
	if len(params) > 0 {
		u, err := url.Parse(baseUrl)
		if err != nil {
			return nil, err
		}
		q := u.Query()
		for k, v := range params {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
		fullURL = u.String()
	}

	var (
		policy    *redact.Policy
		loggedURL string
		headerStr string
	)
	if c.dalLog != nil {
		policy = c.policy()
		loggedURL = policy.SanitizeURL(fullURL)
		headerStr = formatHeadersForLog(headers, policy)
	}

	attempts := max(maxAttempts, 1)
	var lastErr error
	for i := range attempts {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		var start time.Time
		if c.dalLog != nil {
			start = time.Now()
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, ctxErrWithLast(ctx.Err(), lastErr)
			}
			if i == attempts-1 {
				break
			}
			// The network-error retry path used to be completely silent
			// (P3-4): warn once per retried attempt so operators can see the
			// failed attempt (1-based), its latency and the safe error kind.
			if c.dalLog != nil {
				latency := time.Since(start).Milliseconds()
				c.warn(ctx, "GetWithRetry", buildRetryWarnFields(policy, i+1, latency, loggedURL, err, false)...)
			}
			if waitErr := waitRetry(ctx, retryWait(nil, i)); waitErr != nil {
				return nil, ctxErrWithLast(waitErr, lastErr)
			}
			continue
		}

		bodyBytes, truncated, originalLen, incomplete, err := readResponseBody(resp, c.dalLog != nil)
		if err != nil {
			// MaxBytesError 不是瞬时故障：响应体已确定超限，重试也不会变小，
			// 因此保持「立即返回、不打日志」。
			if maxErr, ok := errors.AsType[*http.MaxBytesError](err); ok {
				return nil, fmt.Errorf("response body exceeds size limit (%d bytes): %w", maxErr.Limit, maxErr)
			}
			lastErr = err
			if i == attempts-1 {
				break
			}
			// 与网络错误重试路径（P3-4）同级：重试前 Warn 一次，避免这条 body 读取失败的重试路径静默。
			if c.dalLog != nil {
				latency := time.Since(start).Milliseconds()
				c.warn(ctx, "GetWithRetry", buildRetryWarnFields(policy, i+1, latency, loggedURL, err, true)...)
			}
			if waitErr := waitRetry(ctx, retryWait(nil, i)); waitErr != nil {
				return nil, ctxErrWithLast(waitErr, lastErr)
			}
			continue
		}

		if c.dalLog != nil {
			latency := time.Since(start).Milliseconds()
			logFields := buildExchangeLogFields(
				policy,
				resp.StatusCode,
				http.MethodGet,
				latency,
				loggedURL,
				headerStr,
				nil,
				false,
				resp,
				bodyBytes,
				truncated,
				originalLen,
				incomplete,
			)
			// F-27：重试类失败状态与网络错误路径（P3-4）同为 Warn 级，
			// 便于基于级别的告警捕捉重试风暴；成功与其余 4xx 保持 Info。
			if isRetryableStatus(resp.StatusCode) {
				c.warn(ctx, "GetWithRetry", logFields...)
			} else {
				c.info(ctx, "GetWithRetry", logFields...)
			}
		}

		if isSuccessStatus(resp.StatusCode) {
			return bodyBytes, nil
		}

		lastErr = failedRequest(resp.StatusCode)
		if !isRetryableStatus(resp.StatusCode) {
			return nil, lastErr
		}
		if i == attempts-1 {
			break
		}
		if waitErr := waitRetry(ctx, retryWait(resp, i)); waitErr != nil {
			return nil, ctxErrWithLast(waitErr, lastErr)
		}
	}

	if lastErr == nil {
		lastErr = ErrFailedRequest
	}
	return nil, fmt.Errorf("after %d attempts: %w", attempts, lastErr)
}
