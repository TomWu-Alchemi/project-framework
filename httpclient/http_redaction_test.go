package httpclient

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TomWu-Alchemi/project-framework/internal/logutil"
	"github.com/TomWu-Alchemi/project-framework/redact"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func newObservedJSONLogger(level zapcore.Level) (*zap.Logger, *observer.ObservedLogs, *syncBuffer) {
	obsCore, observed := observer.New(level)
	buf := &syncBuffer{}
	encCfg := zap.NewProductionEncoderConfig()
	jsonCore := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(buf), level)
	return zap.New(zapcore.NewTee(obsCore, jsonCore)), observed, buf
}

// scriptedReadCloser 在读完 payload 后，再由 probeFunc 控制后续每次 Read 的返回，
// 用于精确构造非 2xx 1 字节探测的各类 (n, err) 边界。
type scriptedReadCloser struct {
	r         io.Reader
	probeFunc func([]byte) (int, error)
}

func (s *scriptedReadCloser) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 || !errors.Is(err, io.EOF) {
		return n, err
	}
	if s.probeFunc != nil {
		return s.probeFunc(p)
	}
	return 0, io.EOF
}

func (s *scriptedReadCloser) Close() error { return nil }

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeExactJSONWithPassword(t *testing.T, totalLen int, secret string) string {
	t.Helper()
	prefix := fmt.Sprintf(`{"password":%q,"pad":"`, secret)
	suffix := `"}`
	padLen := totalLen - len(prefix) - len(suffix)
	if padLen < 0 {
		t.Fatalf("totalLen %d too small for prefix+suffix (%d)", totalLen, len(prefix)+len(suffix))
	}
	out := prefix + strings.Repeat("a", padLen) + suffix
	if len(out) != totalLen {
		t.Fatalf("len=%d, want %d", len(out), totalLen)
	}
	return out
}

func assertNonePresent(t *testing.T, haystack string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(haystack, s) {
			t.Fatalf("serialized log leaked secret %q: %s", s, haystack)
		}
	}
}

func TestDalHttpClient_DefaultBaseline_PostJsonAndGetWithRetry(t *testing.T) {
	t.Run("PostJson masks headers URL request and response while preserving wire and caller data", func(t *testing.T) {
		var (
			gotAuth        string
			gotAPIKey      string
			gotCookie      string
			gotTrace       string
			gotRawQuery    string
			gotReqBody     []byte
			gotUserinfoErr string
		)
		const respJSON = `{"password":"resp-secret","big":9007199254740995,"msg":"world"}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotAPIKey = r.Header.Get("X-Api-Key")
			gotCookie = r.Header.Get("Cookie")
			gotTrace = r.Header.Get("X-Trace-Id")
			gotRawQuery = r.URL.RawQuery
			var err error
			gotReqBody, err = io.ReadAll(r.Body)
			if err != nil {
				gotUserinfoErr = err.Error()
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(respJSON))
		}))
		t.Cleanup(srv.Close)

		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword("alice", "userpass-secret")
		u.Path = "/v1/login"
		u.RawQuery = "password=q-secret&keep=ok"
		u.Fragment = "frag-secret"
		rawURL := u.String()

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{
			Timeout: 5 * time.Second,
			DalLog:  dalLog,
		})

		headers := map[string]string{
			"authorization":       "Bearer auth-secret",
			"Cookie":              "sid=cookie-secret",
			"Set-Cookie":          "sid=setcookie-secret",
			"x-api-key":           "apikey-secret",
			"Proxy-Authorization": "Basic proxy-secret",
			"Www-Authenticate":    "Bearer www-secret",
			"X-Trace-Id":          "trace-1",
		}
		reqPayload := map[string]any{
			"password": "req-secret",
			"nested": map[string]any{
				"password": "nested-secret",
			},
			"items": []any{
				map[string]any{"password": "arr-secret"},
			},
			"big": int64(9007199254740993),
			"ok":  "hello",
		}
		var out struct {
			Password string `json:"password"`
			Big      int64  `json:"big"`
			Msg      string `json:"msg"`
		}
		if err := c.PostJson(t.Context(), rawURL, headers, reqPayload, &out); err != nil {
			t.Fatalf("PostJson failed: %v", err)
		}
		if gotUserinfoErr != "" {
			t.Fatalf("server read err: %s", gotUserinfoErr)
		}

		// 业务入参、真实请求头、Query、Body 与返回值均保持原样。
		if gotAuth != "Bearer auth-secret" || gotAPIKey != "apikey-secret" || gotCookie != "sid=cookie-secret" || gotTrace != "trace-1" {
			t.Fatalf("wire headers altered: auth=%q key=%q cookie=%q trace=%q", gotAuth, gotAPIKey, gotCookie, gotTrace)
		}
		if gotRawQuery != "password=q-secret&keep=ok" {
			t.Fatalf("wire query altered: %q", gotRawQuery)
		}
		if !strings.Contains(string(gotReqBody), "req-secret") || !strings.Contains(string(gotReqBody), "nested-secret") || !strings.Contains(string(gotReqBody), "arr-secret") {
			t.Fatalf("wire request body altered: %s", gotReqBody)
		}
		if out.Password != "resp-secret" || out.Big != 9007199254740995 || out.Msg != "world" {
			t.Fatalf("caller response altered: %+v", out)
		}

		// 验证完整序列化日志不含任何敏感值，且保留大整数精度与结构化掩码。
		assertNonePresent(t, rawBuf.String(),
			"userpass-secret", "q-secret", "frag-secret",
			"auth-secret", "cookie-secret", "setcookie-secret",
			"apikey-secret", "proxy-secret", "www-secret",
			"req-secret", "nested-secret", "arr-secret", "resp-secret",
		)
		entries := observed.All()
		if len(entries) != 1 {
			t.Fatalf("log entries = %d, want 1", len(entries))
		}
		m := entries[0].ContextMap()
		headerLog, _ := m["header"].(string)
		if !strings.Contains(headerLog, "(authorization:"+redact.FilteredHeaderValue+"),") ||
			!strings.Contains(headerLog, "(x-api-key:"+redact.FilteredHeaderValue+"),") ||
			!strings.Contains(headerLog, "(X-Trace-Id:trace-1),") {
			t.Fatalf("unexpected header log: %q", headerLog)
		}
		pathLog, _ := m["path"].(string)
		if strings.Contains(pathLog, "alice") || strings.Contains(pathLog, "#") || !strings.Contains(pathLog, "keep=ok") {
			t.Fatalf("unexpected sanitized path: %q", pathLog)
		}
		dataLog, _ := m["data"].(string)
		if !strings.Contains(dataLog, "9007199254740993") || !strings.Contains(dataLog, redact.MaskedFieldValue) {
			t.Fatalf("unexpected data log: %q", dataLog)
		}
		respLog, _ := m["response"].(string)
		if !strings.Contains(respLog, "9007199254740995") || !strings.Contains(respLog, `"msg":"world"`) || !strings.Contains(respLog, redact.MaskedFieldValue) {
			t.Fatalf("unexpected response log: %q", respLog)
		}
	})

	t.Run("GetWithRetry masks headers URL and JSON response while returning raw bytes", func(t *testing.T) {
		var gotAuth, gotQuery string
		const respJSON = `{"password":"get-resp-secret","big":9007199254740997,"status":"ok"}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(respJSON))
		}))
		t.Cleanup(srv.Close)

		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword("bob", "bob-pass-secret")
		u.Path = "/items"
		u.Fragment = "get-frag-secret"

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{
			Timeout: 5 * time.Second,
			DalLog:  dalLog,
		})

		got, err := c.GetWithRetry(
			t.Context(),
			u.String(),
			map[string]string{"password": "param-secret", "k": "v"},
			map[string]string{"Authorization": "Bearer get-auth-secret", "X-Biz": "biz1"},
			1,
		)
		if err != nil {
			t.Fatalf("GetWithRetry failed: %v", err)
		}
		if string(got) != respJSON {
			t.Fatalf("returned body altered: %q, want %q", got, respJSON)
		}
		if gotAuth != "Bearer get-auth-secret" {
			t.Fatalf("wire Authorization altered: %q", gotAuth)
		}
		parsedQ, _ := url.ParseQuery(gotQuery)
		if parsedQ.Get("password") != "param-secret" || parsedQ.Get("k") != "v" {
			t.Fatalf("wire query altered: %q", gotQuery)
		}

		assertNonePresent(t, rawBuf.String(), "bob-pass-secret", "get-frag-secret", "param-secret", "get-auth-secret", "get-resp-secret")
		m := observed.All()[0].ContextMap()
		if !strings.Contains(fmt.Sprint(m["header"]), "(Authorization:"+redact.FilteredHeaderValue+"),") {
			t.Fatalf("header not masked: %v", m["header"])
		}
		if !strings.Contains(fmt.Sprint(m["response"]), "9007199254740997") {
			t.Fatalf("large int lost in response log: %v", m["response"])
		}
	})
}

func TestDalHttpClient_InvalidRedirectRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 含无效端口与敏感参数的 Location，触发 net/http 解析 Location 失败。
		w.Header().Set("Location", "http://[::1]:badport/cb?password=loc-secret&token=tok-secret#frag-loc")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("u", "url-pass-secret")
	u.Path = "/start"
	u.RawQuery = "password=query-secret&keep=1"
	u.Fragment = "frag-url-secret"
	startURL := u.String()

	t.Run("default policy hides Location and URL in error_kind while returning raw error", func(t *testing.T) {
		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{
			Timeout: 5 * time.Second,
			DalLog:  dalLog,
		})

		_, err := c.GetWithRetry(t.Context(), startURL, nil, nil, 2)
		if err == nil {
			t.Fatal("expected redirect parse error")
		}
		if !strings.Contains(err.Error(), "loc-secret") {
			t.Fatalf("caller must receive unmodified raw error, got: %v", err)
		}

		assertNonePresent(t, rawBuf.String(),
			"url-pass-secret", "query-secret", "frag-url-secret",
			"loc-secret", "tok-secret", "frag-loc", "badport",
		)

		logs := observed.All()
		if len(logs) != 1 || logs[0].Level != zap.WarnLevel {
			t.Fatalf("want 1 Warn entry, got %d entries", len(logs))
		}
		m := logs[0].ContextMap()
		if _, hasErr := m["error"]; hasErr {
			t.Fatalf("must not log zap.Error under default redaction: %v", m)
		}
		if kind, _ := m["error_kind"].(string); kind != "redirect_error" {
			t.Fatalf("error_kind = %q, want %q", kind, "redirect_error")
		}
		if path, _ := m["path"].(string); !strings.Contains(path, "keep=1") || strings.Contains(path, "u:") {
			t.Fatalf("unexpected sanitized path: %q", path)
		}
	})

	t.Run("noop policy preserves raw error and original URL", func(t *testing.T) {
		noopPolicy, err := redact.Compile(redact.Config{DisableDefault: true})
		if err != nil {
			t.Fatal(err)
		}
		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{
			Timeout:   5 * time.Second,
			DalLog:    dalLog,
			Redaction: noopPolicy,
		})

		_, err = c.GetWithRetry(t.Context(), startURL, nil, nil, 2)
		if err == nil {
			t.Fatal("expected error")
		}
		logs := observed.All()
		if len(logs) != 1 {
			t.Fatalf("entries = %d, want 1", len(logs))
		}
		m := logs[0].ContextMap()
		if _, hasKind := m["error_kind"]; hasKind {
			t.Fatalf("noop must not emit error_kind: %v", m)
		}
		if !strings.Contains(rawBuf.String(), "loc-secret") || !strings.Contains(rawBuf.String(), "query-secret") {
			t.Fatalf("noop must keep raw error and URL in logs: %s", rawBuf.String())
		}
	})
}

type staticTimeoutError struct{}

func (staticTimeoutError) Error() string   { return "simulated timeout" }
func (staticTimeoutError) Timeout() bool   { return true }
func (staticTimeoutError) Temporary() bool { return true }

func TestClassifyRetryError_AllKinds(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", err: nil, want: "transport_error"},
		{name: "canceled", err: &url.Error{Op: "Get", URL: "http://x", Err: context.Canceled}, want: "canceled"},
		{name: "deadline exceeded", err: &url.Error{Op: "Get", URL: "http://x", Err: context.DeadlineExceeded}, want: "timeout"},
		{name: "os deadline exceeded", err: &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, want: "timeout"},
		{name: "wrapped custom net timeout", err: &url.Error{Op: "Get", URL: "http://x", Err: fmt.Errorf("wrap: %w", staticTimeoutError{})}, want: "timeout"},
		{name: "too many redirects", err: &url.Error{Op: "Get", URL: "http://x", Err: errTooManyRedirects}, want: "redirect_error"},
		{name: "invalid Location", err: &url.Error{Op: "Get", URL: "http://x", Err: errors.New(`failed to parse Location header "://bad": missing protocol scheme`)}, want: "redirect_error"},
		{name: "dns error inside OpError", err: &url.Error{Op: "Get", URL: "http://x", Err: &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host"}}}, want: "dns_error"},
		{name: "tls CertificateVerificationError", err: &url.Error{Op: "Get", URL: "https://x", Err: &tls.CertificateVerificationError{Err: errors.New("bad cert")}}, want: "tls_error"},
		{name: "tls RecordHeaderError", err: &url.Error{Op: "Get", URL: "https://x", Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}}, want: "tls_error"},
		{name: "tls AlertError", err: tls.AlertError(40), want: "tls_error"},
		{name: "x509 UnknownAuthorityError", err: &url.Error{Op: "Get", URL: "https://x", Err: x509.UnknownAuthorityError{}}, want: "tls_error"},
		{name: "net OpError remote tls", err: &net.OpError{Op: "remote error", Err: errors.New("tls: handshake failure")}, want: "tls_error"},
		{name: "connect error even when URL contains redirect", err: &url.Error{Op: "Get", URL: "https://example.com/oauth/redirect?token=secret", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}, want: "connect_error"},
		{name: "read OpError", err: &net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, want: "read_error"},
		{name: "io.UnexpectedEOF", err: io.ErrUnexpectedEOF, want: "read_error"},
		{name: "generic transport error", err: &url.Error{Op: "Get", URL: "ftp://x", Err: errors.New(`unsupported protocol scheme "ftp"`)}, want: "transport_error"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyRetryError(tc.err); got != tc.want {
				t.Fatalf("classifyRetryError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}

	t.Run("GetWithRetry body read error maps to read_error", func(t *testing.T) {
		dalLog, observed, rawBuf := newObservedJSONLogger(zap.WarnLevel)
		c := NewDalHttpClient(DalHttpClientConf{
			Timeout: 5 * time.Second,
			DalLog:  dalLog,
		})
		c.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: &scriptedReadCloser{
					r:         strings.NewReader(""),
					probeFunc: func([]byte) (int, error) { return 0, errors.New("stream reset with secret=123") },
				},
				Request: req,
			}, nil
		})
		_, err := c.GetWithRetry(t.Context(), "http://example.invalid/?password=psecret", nil, nil, 2)
		if err == nil {
			t.Fatal("expected error")
		}
		assertNonePresent(t, rawBuf.String(), "psecret", "secret=123")
		logs := observed.All()
		if len(logs) != 1 {
			t.Fatalf("entries=%d, want 1", len(logs))
		}
		if kind, _ := logs[0].ContextMap()["error_kind"].(string); kind != "read_error" {
			t.Fatalf("error_kind=%q, want read_error", kind)
		}
	})
}

func TestDalHttpClient_Non2xxProbeBranches(t *testing.T) {
	t.Run("dalLog nil never triggers 1-byte probe and stays <= MaxLogBytes", func(t *testing.T) {
		payload := strings.Repeat("x", logutil.MaxLogBytes+4096)
		var readBytes atomic.Int64
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second})
		c.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       &countingReadCloser{r: strings.NewReader(payload), n: &readBytes},
				Request:    req,
			}, nil
		})
		_, err := c.GetWithRetry(t.Context(), "http://example.invalid/", nil, nil, 2)
		if !errors.Is(err, ErrFailedRequest) {
			t.Fatalf("err=%v", err)
		}
		if readBytes.Load() > int64(logutil.MaxLogBytes) {
			t.Fatalf("read %d bytes, want <= %d", readBytes.Load(), logutil.MaxLogBytes)
		}
	})

	t.Run("exact 256KiB non-2xx with probe (0, io.EOF) redacts normally", func(t *testing.T) {
		exactBody := makeExactJSONWithPassword(t, logutil.MaxLogBytes, "exact-256k-secret")
		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})
		c.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusBadRequest,
				ContentLength: int64(len(exactBody)),
				Header:        http.Header{"Content-Type": []string{"application/json"}},
				Body:          io.NopCloser(strings.NewReader(exactBody)),
				Request:       req,
			}, nil
		})

		_, err := c.GetWithRetry(t.Context(), "http://example.invalid/", nil, nil, 1)
		if !errors.Is(err, ErrFailedRequest) {
			t.Fatalf("err=%v", err)
		}
		assertNonePresent(t, rawBuf.String(), "exact-256k-secret")
		m := observed.All()[0].ContextMap()
		if m["response_truncated"] != false || m["response_size"] != int64(logutil.MaxLogBytes) {
			t.Fatalf("unexpected truncation/size: %v", m)
		}
		if !strings.Contains(fmt.Sprint(m["response"]), redact.MaskedFieldValue) {
			t.Fatalf("expected masked JSON response, got: %v", m["response"])
		}
	})

	t.Run("probe n > 0 including trailing non-EOF error sets truncated=true and triggers no extra retry", func(t *testing.T) {
		exactPrefix := makeExactJSONWithPassword(t, logutil.MaxLogBytes, "probe-gt0-secret")

		cases := []struct {
			name          string
			contentLength int64
			probeFn       func([]byte) (int, error)
			wantLen       int
			noop          bool
		}{
			{
				name:          "unknown ContentLength n=1 err=nil",
				contentLength: -1,
				probeFn: func(p []byte) (int, error) {
					p[0] = 'z'
					return 1, nil
				},
				wantLen: logutil.MaxLogBytes + 1,
			},
			{
				name:          "known ContentLength n=1 err=nil",
				contentLength: int64(logutil.MaxLogBytes + 512),
				probeFn: func(p []byte) (int, error) {
					p[0] = 'z'
					return 1, nil
				},
				wantLen: logutil.MaxLogBytes + 512,
			},
			{
				name:          "n=1 with accompanying non-EOF error",
				contentLength: -1,
				probeFn: func(p []byte) (int, error) {
					p[0] = 'z'
					return 1, errors.New("probe trailing error")
				},
				wantLen: logutil.MaxLogBytes + 1,
			},
			{
				name:          "noop mode keeps plaintext prefix and truncated metadata",
				contentLength: int64(logutil.MaxLogBytes + 100),
				probeFn: func(p []byte) (int, error) {
					p[0] = 'z'
					return 1, nil
				},
				wantLen: logutil.MaxLogBytes + 100,
				noop:    true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				var policy *redact.Policy
				if tc.noop {
					var err error
					policy, err = redact.Compile(redact.Config{DisableDefault: true})
					if err != nil {
						t.Fatal(err)
					}
				}
				dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
				c := NewDalHttpClient(DalHttpClientConf{
					Timeout:   5 * time.Second,
					DalLog:    dalLog,
					Redaction: policy,
				})
				c.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{
						StatusCode:    http.StatusBadRequest,
						ContentLength: tc.contentLength,
						Header:        http.Header{"Content-Type": []string{"application/json"}},
						Body: &scriptedReadCloser{
							r:         strings.NewReader(exactPrefix),
							probeFunc: tc.probeFn,
						},
						Request: req,
					}, nil
				})

				_, err := c.GetWithRetry(t.Context(), "http://example.invalid/", nil, nil, 3)
				if !errors.Is(err, ErrFailedRequest) {
					t.Fatalf("want ErrFailedRequest, got %v", err)
				}
				if hits.Load() != 1 {
					t.Fatalf("hits=%d, probe error must not trigger retry", hits.Load())
				}
				m := observed.All()[0].ContextMap()
				if m["response_truncated"] != true || m["response_size"] != int64(tc.wantLen) {
					t.Fatalf("got truncated=%v size=%v, want true / %d", m["response_truncated"], m["response_size"], tc.wantLen)
				}
				if tc.noop {
					respStr, ok := m["response"].(string)
					if !ok || respStr != exactPrefix {
						t.Fatalf("noop must keep 256KiB plaintext prefix (ok=%v len=%d)", ok, len(respStr))
					}
				} else {
					assertNonePresent(t, rawBuf.String(), "probe-gt0-secret")
					if gotResp, _ := m["response"].(string); gotResp != redact.Placeholder(tc.wantLen) {
						t.Fatalf("response=%q, want %q", gotResp, redact.Placeholder(tc.wantLen))
					}
				}
			})
		}
	})

	t.Run("probe (0, nil) and (0, non-EOF error) placeholder without extra retry", func(t *testing.T) {
		exactPrefix := makeExactJSONWithPassword(t, logutil.MaxLogBytes, "probe-incomplete-secret")

		cases := []struct {
			name          string
			contentLength int64
			probeFn       func([]byte) (int, error)
			wantLen       int
		}{
			{
				name:          "(0, nil) unknown length",
				contentLength: -1,
				probeFn:       func([]byte) (int, error) { return 0, nil },
				wantLen:       logutil.MaxLogBytes,
			},
			{
				name:          "(0, non-EOF error) with larger ContentLength",
				contentLength: 300000,
				probeFn:       func([]byte) (int, error) { return 0, errors.New("probe io boom") },
				wantLen:       300000,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
				c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})
				c.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					hits.Add(1)
					return &http.Response{
						StatusCode:    http.StatusBadRequest,
						ContentLength: tc.contentLength,
						Header:        http.Header{"Content-Type": []string{"application/json"}},
						Body: &scriptedReadCloser{
							r:         strings.NewReader(exactPrefix),
							probeFunc: tc.probeFn,
						},
						Request: req,
					}, nil
				})

				_, err := c.GetWithRetry(t.Context(), "http://example.invalid/", nil, nil, 3)
				if !errors.Is(err, ErrFailedRequest) {
					t.Fatalf("GetWithRetry err=%v, want ErrFailedRequest", err)
				}
				if hits.Load() != 1 {
					t.Fatalf("hits=%d, probe must not trigger retry", hits.Load())
				}
				assertNonePresent(t, rawBuf.String(), "probe-incomplete-secret")
				m := observed.All()[0].ContextMap()
				if m["response_truncated"] != false || m["response_size"] != int64(tc.wantLen) {
					t.Fatalf("truncated=%v size=%v, want false / %d", m["response_truncated"], m["response_size"], tc.wantLen)
				}
				if gotResp, _ := m["response"].(string); gotResp != redact.Placeholder(tc.wantLen) {
					t.Fatalf("response=%q, want %q", gotResp, redact.Placeholder(tc.wantLen))
				}

				// PostJson 非 2xx 同样不受 probeErr 影响业务返回 ErrFailedRequest。
				err = c.PostJson(t.Context(), "http://example.invalid/", nil, map[string]int{"n": 1}, nil)
				if !errors.Is(err, ErrFailedRequest) {
					t.Fatalf("PostJson err=%v, want ErrFailedRequest", err)
				}
			})
		}
	})
}

func TestDalHttpClient_OverMaxLogBytesPreParseShortCircuit(t *testing.T) {
	bigReqJSON := map[string]string{
		"password": "big-req-secret",
		"pad":      strings.Repeat("r", logutil.MaxLogBytes+1024),
	}
	bigRespStr := makeExactJSONWithPassword(t, logutil.MaxLogBytes+4096, "big-resp-secret")

	t.Run("default redaction short-circuits >256KiB request and 2xx response to placeholder", func(t *testing.T) {
		var gotWireReq []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				var err error
				gotWireReq, err = io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(bigRespStr))
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})

		var out struct {
			Password string `json:"password"`
			Pad      string `json:"pad"`
		}
		if err := c.PostJson(t.Context(), srv.URL, nil, bigReqJSON, &out); err != nil {
			t.Fatalf("PostJson failed: %v", err)
		}
		if !strings.Contains(string(gotWireReq), "big-req-secret") {
			t.Fatalf("wire request altered")
		}
		if out.Password != "big-resp-secret" || len(out.Pad) == 0 {
			t.Fatalf("caller response altered: password=%q padLen=%d", out.Password, len(out.Pad))
		}

		gotBytes, err := c.GetWithRetry(t.Context(), srv.URL, nil, nil, 1)
		if err != nil {
			t.Fatalf("GetWithRetry failed: %v", err)
		}
		if string(gotBytes) != bigRespStr {
			t.Fatalf("GetWithRetry returned altered body len=%d want=%d", len(gotBytes), len(bigRespStr))
		}

		assertNonePresent(t, rawBuf.String(), "big-req-secret", "big-resp-secret")

		entries := observed.All()
		if len(entries) != 2 {
			t.Fatalf("entries=%d, want 2", len(entries))
		}
		postMap := entries[0].ContextMap()
		if postMap["data"] != redact.Placeholder(len(gotWireReq)) || postMap["data_truncated"] != true || postMap["data_size"] != int64(len(gotWireReq)) {
			t.Fatalf("unexpected big data log: %v", postMap)
		}
		if postMap["response"] != redact.Placeholder(len(bigRespStr)) || postMap["response_truncated"] != true || postMap["response_size"] != int64(len(bigRespStr)) {
			t.Fatalf("unexpected big response log: %v", postMap)
		}
		getMap := entries[1].ContextMap()
		if getMap["response"] != redact.Placeholder(len(bigRespStr)) || getMap["response_truncated"] != true || getMap["response_size"] != int64(len(bigRespStr)) {
			t.Fatalf("unexpected big GetWithRetry response log: %v", getMap)
		}
	})

	t.Run("noop keeps plaintext prefix truncation for >256KiB request and 2xx response", func(t *testing.T) {
		noopPolicy, err := redact.Compile(redact.Config{DisableDefault: true})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(bigRespStr))
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, _ := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{
			Timeout:   5 * time.Second,
			DalLog:    dalLog,
			Redaction: noopPolicy,
		})

		if err := c.PostJson(t.Context(), srv.URL, nil, bigReqJSON, nil); err != nil {
			t.Fatalf("PostJson failed: %v", err)
		}
		m := observed.All()[0].ContextMap()
		dataStr, ok := m["data"].(string)
		if !ok || len(dataStr) != logutil.MaxLogBytes || !strings.Contains(dataStr, "big-req-secret") || m["data_truncated"] != true {
			t.Fatalf("noop data truncation unexpected: ok=%v len=%d trunc=%v", ok, len(dataStr), m["data_truncated"])
		}
		respStr, ok := m["response"].(string)
		if !ok || respStr != bigRespStr[:logutil.MaxLogBytes] || m["response_truncated"] != true || m["response_size"] != int64(len(bigRespStr)) {
			t.Fatalf("noop response truncation unexpected: ok=%v len=%d trunc=%v size=%v", ok, len(respStr), m["response_truncated"], m["response_size"])
		}
	})

	t.Run("under-256KiB JSON expanding past 256KiB after masking is capped with original size", func(t *testing.T) {
		type item struct {
			Password string `json:"password"`
		}
		items := make([]item, 14000)
		for i := range items {
			items[i].Password = "a"
		}
		var sb strings.Builder
		sb.WriteByte('[')
		for i := range 14000 {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`{"password":"a"}`)
		}
		sb.WriteByte(']')
		expandingJSON := sb.String()
		if len(expandingJSON) >= logutil.MaxLogBytes {
			t.Fatalf("fixture len=%d must be < %d", len(expandingJSON), logutil.MaxLogBytes)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(expandingJSON))
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, _ := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})

		if err := c.PostJson(t.Context(), srv.URL, nil, items, nil); err != nil {
			t.Fatalf("PostJson failed: %v", err)
		}
		m := observed.All()[0].ContextMap()
		dataStr, _ := m["data"].(string)
		if len(dataStr) != logutil.MaxLogBytes || m["data_truncated"] != true || m["data_size"] != int64(len(expandingJSON)) {
			t.Fatalf("expanded data not capped: len=%d trunc=%v size=%v (orig=%d)", len(dataStr), m["data_truncated"], m["data_size"], len(expandingJSON))
		}
		respStr, _ := m["response"].(string)
		if len(respStr) != logutil.MaxLogBytes || m["response_truncated"] != true || m["response_size"] != int64(len(expandingJSON)) {
			t.Fatalf("expanded response not capped: len=%d trunc=%v size=%v (orig=%d)", len(respStr), m["response_truncated"], m["response_size"], len(expandingJSON))
		}
	})
}

func TestDalHttpClient_CompressionHandling(t *testing.T) {
	const plainJSON = `{"password":"gzip-secret","msg":"hello"}`
	gzPayload := gzipBytes(t, []byte(plainJSON))

	t.Run("default Transport auto-decompresses gzip (Uncompressed=true) and redacts plaintext", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzPayload)
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})

		got, err := c.GetWithRetry(t.Context(), srv.URL, nil, nil, 1)
		if err != nil {
			t.Fatalf("GetWithRetry failed: %v", err)
		}
		if string(got) != plainJSON {
			t.Fatalf("caller must receive uncompressed JSON %q, got %q", plainJSON, got)
		}
		assertNonePresent(t, rawBuf.String(), "gzip-secret")
		m := observed.All()[0].ContextMap()
		respLog, _ := m["response"].(string)
		if !strings.Contains(respLog, redact.MaskedFieldValue) || !strings.Contains(respLog, `"msg":"hello"`) {
			t.Fatalf("auto-decompressed gzip should be redacted normally, got: %q", respLog)
		}
		if m["response_size"] != int64(len(plainJSON)) {
			t.Fatalf("response_size=%v, want %d", m["response_size"], len(plainJSON))
		}
	})

	t.Run("un-decompressed Content-Encoding br fails closed with placeholder", func(t *testing.T) {
		rawBr := []byte("simulated-brotli-bytes-password=brsecret")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(rawBr)
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})

		got, err := c.GetWithRetry(t.Context(), srv.URL, nil, nil, 1)
		if err != nil {
			t.Fatalf("GetWithRetry failed: %v", err)
		}
		if !bytes.Equal(got, rawBr) {
			t.Fatalf("caller bytes altered")
		}
		assertNonePresent(t, rawBuf.String(), "brsecret", "simulated-brotli")
		m := observed.All()[0].ContextMap()
		if m["response"] != redact.Placeholder(len(rawBr)) {
			t.Fatalf("response=%v, want %q", m["response"], redact.Placeholder(len(rawBr)))
		}
	})

	t.Run("explicit Accept-Encoding gzip disables auto-decompression and fails closed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzPayload)
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, _ := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})

		got, err := c.GetWithRetry(t.Context(), srv.URL, nil, map[string]string{"Accept-Encoding": "gzip"}, 1)
		if err != nil {
			t.Fatalf("GetWithRetry failed: %v", err)
		}
		if !bytes.Equal(got, gzPayload) {
			t.Fatalf("caller must receive raw gzip bytes when Accept-Encoding is explicit")
		}
		m := observed.All()[0].ContextMap()
		if m["response"] != redact.Placeholder(len(gzPayload)) {
			t.Fatalf("response=%v, want %q", m["response"], redact.Placeholder(len(gzPayload)))
		}
	})
}

func TestDalHttpClient_MediaTypesAndFallback(t *testing.T) {
	t.Run("application/problem+json", func(t *testing.T) {
		const rawBody = `{"title":"bad","password":"prob-secret"}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(rawBody))
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})

		_, err := c.GetWithRetry(t.Context(), srv.URL, nil, nil, 1)
		if !errors.Is(err, ErrFailedRequest) {
			t.Fatalf("err=%v", err)
		}
		assertNonePresent(t, rawBuf.String(), "prob-secret")
		respLog := fmt.Sprint(observed.All()[0].ContextMap()["response"])
		if !strings.Contains(respLog, redact.MaskedFieldValue) || !strings.Contains(respLog, `"title":"bad"`) {
			t.Fatalf("unexpected problem+json log: %q", respLog)
		}
	})

	t.Run("application/x-www-form-urlencoded", func(t *testing.T) {
		const rawBody = "user=alice&password=form-secret"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(rawBody))
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second, DalLog: dalLog})

		got, err := c.GetWithRetry(t.Context(), srv.URL, nil, nil, 1)
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		if string(got) != rawBody {
			t.Fatalf("caller form body altered: %q", got)
		}
		assertNonePresent(t, rawBuf.String(), "form-secret")
		if gotResp := observed.All()[0].ContextMap()["response"]; gotResp != "user=alice&password="+redact.MaskedFieldValue {
			t.Fatalf("unexpected form log: %v", gotResp)
		}
	})

	t.Run("missing Content-Type fails closed", func(t *testing.T) {
		const rawBody = `{"password":"no-ct-secret"}`
		c := NewDalHttpClient(DalHttpClientConf{Timeout: 5 * time.Second})
		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c.dalLog = dalLog
		c.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(rawBody)),
				Request:    req,
			}, nil
		})

		got, err := c.GetWithRetry(t.Context(), "http://example.invalid/", nil, nil, 1)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != rawBody {
			t.Fatalf("body altered")
		}
		assertNonePresent(t, rawBuf.String(), "no-ct-secret")
		if gotResp := observed.All()[0].ContextMap()["response"]; gotResp != redact.Placeholder(len(rawBody)) {
			t.Fatalf("want placeholder, got %v", gotResp)
		}
	})
}

func TestDalHttpClient_PolicyCustomizationAndZeroValue(t *testing.T) {
	t.Run("ExtraHeaders and ExtraFields extend default baseline", func(t *testing.T) {
		policy, err := redact.Compile(redact.Config{
			ExtraHeaders: []string{"X-Custom-Token"},
			ExtraFields:  []string{"phone", "secret_code"},
		})
		if err != nil {
			t.Fatal(err)
		}

		var gotCustomHdr string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCustomHdr = r.Header.Get("X-Custom-Token")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"phone":"13800138000","secret_code":"code-999","ok":true}`))
		}))
		t.Cleanup(srv.Close)

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{
			Timeout:   5 * time.Second,
			DalLog:    dalLog,
			Redaction: policy,
		})

		err = c.PostJson(
			t.Context(),
			srv.URL+"?phone=13911112222&keep=1",
			map[string]string{
				"x-custom-token": "custom-tok-secret",
				"Authorization":  "Bearer auth-tok-secret",
				"X-Open":         "visible",
			},
			map[string]string{"secret_code": "req-code-123", "password": "req-pw-123"},
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		if gotCustomHdr != "custom-tok-secret" {
			t.Fatalf("wire X-Custom-Token altered: %q", gotCustomHdr)
		}
		assertNonePresent(t, rawBuf.String(), "custom-tok-secret", "auth-tok-secret", "13911112222", "13800138000", "code-999", "req-code-123", "req-pw-123")
		m := observed.All()[0].ContextMap()
		if !strings.Contains(fmt.Sprint(m["header"]), "(x-custom-token:"+redact.FilteredHeaderValue+"),") {
			t.Fatalf("custom header not masked: %v", m["header"])
		}
		if !strings.Contains(fmt.Sprint(m["header"]), "(X-Open:visible),") {
			t.Fatalf("non-sensitive header altered: %v", m["header"])
		}
	})

	t.Run("DisableDefault disables all header URL and body redaction", func(t *testing.T) {
		noopPolicy, err := redact.Compile(redact.Config{DisableDefault: true})
		if err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"password":"resp-clear"}`))
		}))
		t.Cleanup(srv.Close)

		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword("alice", "url-clear")
		u.RawQuery = "password=query-clear"
		u.Fragment = "frag-clear"

		dalLog, observed, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := NewDalHttpClient(DalHttpClientConf{
			Timeout:   5 * time.Second,
			DalLog:    dalLog,
			Redaction: noopPolicy,
		})

		if err := c.PostJson(t.Context(), u.String(), map[string]string{"Authorization": "Bearer hdr-clear"}, map[string]string{"password": "req-clear"}, nil); err != nil {
			t.Fatal(err)
		}
		logs := observed.All()
		if len(logs) != 1 {
			t.Fatalf("entries=%d", len(logs))
		}
		raw := rawBuf.String()
		for _, want := range []string{"url-clear", "query-clear", "frag-clear", "hdr-clear", "req-clear", "resp-clear"} {
			if !strings.Contains(raw, want) {
				t.Fatalf("noop should preserve %q in log: %s", want, raw)
			}
		}
	})

	t.Run("zero-value DalHttpClient without NewDalHttpClient falls back to default policy", func(t *testing.T) {
		dalLog, _, rawBuf := newObservedJSONLogger(zap.InfoLevel)
		c := &DalHttpClient{
			httpClient: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"password":"zero-resp-secret"}`)),
						Request:    req,
					}, nil
				}),
			},
			dalLog: dalLog,
		}
		if _, err := c.GetWithRetry(t.Context(), "http://example.invalid/?password=zero-url-secret", nil, map[string]string{"Authorization": "Bearer zero-hdr-secret"}, 1); err != nil {
			t.Fatal(err)
		}
		assertNonePresent(t, rawBuf.String(), "zero-resp-secret", "zero-url-secret", "zero-hdr-secret")
	})
}

func TestDalHttpClient_ConcurrentSharedPolicy(t *testing.T) {
	policy, err := redact.Compile(redact.Config{
		ExtraHeaders: []string{"X-Tenant-Secret"},
		ExtraFields:  []string{"api_secret"},
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"password":"p","api_secret":"s","ok":true}`))
	}))
	t.Cleanup(srv.Close)

	dalLog, _, rawBuf := newObservedJSONLogger(zap.InfoLevel)
	c := NewDalHttpClient(DalHttpClientConf{
		Timeout:   5 * time.Second,
		DalLog:    dalLog,
		Redaction: policy,
	})

	const workers = 8
	const iters = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters*2)
	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := range iters {
				hdrs := map[string]string{
					"Authorization":   fmt.Sprintf("Bearer auth-%d-%d", workerID, i),
					"X-Tenant-Secret": fmt.Sprintf("tenant-%d-%d", workerID, i),
				}
				if err := c.PostJson(t.Context(), srv.URL+"?api_secret=qsec", hdrs, map[string]string{"password": "pw", "api_secret": "bodysec"}, nil); err != nil {
					errs <- err
					return
				}
				body, err := c.GetWithRetry(t.Context(), srv.URL, map[string]string{"password": "gpw"}, hdrs, 1)
				if err != nil {
					errs <- err
					return
				}
				if !strings.Contains(string(body), `"api_secret":"s"`) {
					errs <- fmt.Errorf("unexpected response body: %s", body)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	assertNonePresent(t, rawBuf.String(), "qsec", "bodysec", "gpw", "tenant-", "auth-")
}
