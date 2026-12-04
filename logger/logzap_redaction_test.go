package logger

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/TomWu-Alchemi/project-framework/redact"
	"github.com/gin-gonic/gin"
)

// partialErrReader 首次 Read 返回非空前缀，随后返回非 EOF 读体错误，用于验证 ReadErr 残缺前缀 fail-closed。
type partialErrReader struct {
	prefix []byte
	offset int
	err    error
}

func (r *partialErrReader) Read(p []byte) (int, error) {
	if r.offset < len(r.prefix) {
		n := copy(p, r.prefix[r.offset:])
		r.offset += n
		return n, nil
	}
	return 0, r.err
}

func decodeLogLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &m); err != nil {
		t.Fatalf("log line is not valid JSON: %v\n%s", err, line)
	}
	return m
}

func TestGinzapWithConfig_ExtraHeadersDerivedFieldsAndFullLine(t *testing.T) {
	policy, err := redact.Compile(redact.Config{
		ExtraHeaders: []string{"User-Agent", "X-Forwarded-For", "Host", "Transfer-Encoding"},
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("X-Forwarded-For differs from RemoteIP", func(t *testing.T) {
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(GinzapWithConfig(zl, &Config{Redaction: policy}))
		r.GET("/h", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/h", nil)
		req.RemoteAddr = "10.0.0.1:12345"
		req.Header.Set("User-Agent", "SecretUA/9.9")
		req.Header.Set("X-Forwarded-For", "203.0.113.77")
		req.Header.Set("Host", "secret-hdr-host.internal")
		req.Header.Set("Transfer-Encoding", "secret-hdr-te")
		req.Header.Set("X-Trace-Id", "trace-keep")

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		line := buf.String()
		for _, leak := range []string{"SecretUA/9.9", "203.0.113.77", "secret-hdr-host.internal", "secret-hdr-te"} {
			if strings.Contains(line, leak) {
				t.Fatalf("full serialized JSON log leaked %q: %s", leak, line)
			}
		}
		m := decodeLogLine(t, line)
		if m["ip"] != redact.FilteredHeaderValue {
			t.Fatalf("derived ip = %v, want %q", m["ip"], redact.FilteredHeaderValue)
		}
		if m["user-agent"] != redact.FilteredHeaderValue {
			t.Fatalf("derived user-agent = %v, want %q", m["user-agent"], redact.FilteredHeaderValue)
		}
		if !strings.Contains(line, "trace-keep") {
			t.Fatalf("non-sensitive header lost: %s", line)
		}
	})

	t.Run("X-Forwarded-For equals RemoteIP still masks derived ip", func(t *testing.T) {
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(GinzapWithConfig(zl, &Config{Redaction: policy}))
		r.GET("/h", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/h", nil)
		req.RemoteAddr = "203.0.113.88:54321"
		req.Header.Set("X-Forwarded-For", "203.0.113.88")

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		line := buf.String()
		if strings.Contains(line, "203.0.113.88") {
			t.Fatalf("derived ip echoed X-Forwarded-For when equal to RemoteIP: %s", line)
		}
		m := decodeLogLine(t, line)
		if m["ip"] != redact.FilteredHeaderValue {
			t.Fatalf("derived ip = %v, want %q", m["ip"], redact.FilteredHeaderValue)
		}
	})

	t.Run("default policy keeps ip and user-agent when not configured as sensitive", func(t *testing.T) {
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(GinzapWithConfig(zl, &Config{}))
		r.GET("/h", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(http.MethodGet, "/h", nil)
		req.RemoteAddr = "10.0.0.2:1234"
		req.Header.Set("X-Forwarded-For", "198.51.100.42")
		req.Header.Set("User-Agent", "NormalUA/1.0")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		m := decodeLogLine(t, buf.String())
		if m["ip"] != "198.51.100.42" || m["user-agent"] != "NormalUA/1.0" {
			t.Fatalf("unexpected normal ip/user-agent: %v", m)
		}
	})

	t.Run("custom RemoteIPHeaders and TrustedPlatform masked when configured in ExtraHeaders", func(t *testing.T) {
		customPolicy, err := redact.Compile(redact.Config{
			ExtraHeaders: []string{"X-Custom-Client-Ip", "X-Cdn-Ip"},
		})
		if err != nil {
			t.Fatal(err)
		}

		// 1) Custom RemoteIPHeaders
		{
			zl, buf := ginZapBuffer(t)
			r := gin.New()
			r.RemoteIPHeaders = []string{"X-Custom-Client-Ip"}
			r.Use(GinzapWithConfig(zl, &Config{Redaction: customPolicy}))
			r.GET("/h", func(c *gin.Context) { c.Status(http.StatusOK) })

			req := httptest.NewRequest(http.MethodGet, "/h", nil)
			req.RemoteAddr = "10.0.0.5:1234"
			req.Header.Set("X-Custom-Client-Ip", "198.51.100.77, 10.0.0.5")
			r.ServeHTTP(httptest.NewRecorder(), req)

			line := buf.String()
			if strings.Contains(line, "198.51.100.77") {
				t.Fatalf("custom RemoteIPHeaders leaked into log: %s", line)
			}
			if m := decodeLogLine(t, line); m["ip"] != redact.FilteredHeaderValue {
				t.Fatalf("derived ip = %v, want %q", m["ip"], redact.FilteredHeaderValue)
			}
		}

		// 2) Custom TrustedPlatform (including when equal to RemoteIP)
		{
			zl, buf := ginZapBuffer(t)
			r := gin.New()
			r.TrustedPlatform = "X-Cdn-Ip"
			r.Use(GinzapWithConfig(zl, &Config{Redaction: customPolicy}))
			r.GET("/h", func(c *gin.Context) { c.Status(http.StatusOK) })

			req := httptest.NewRequest(http.MethodGet, "/h", nil)
			req.RemoteAddr = "198.51.100.88:443"
			req.Header.Set("X-Cdn-Ip", "198.51.100.88")
			r.ServeHTTP(httptest.NewRecorder(), req)

			line := buf.String()
			if strings.Contains(line, "198.51.100.88") {
				t.Fatalf("custom TrustedPlatform leaked into log: %s", line)
			}
			if m := decodeLogLine(t, line); m["ip"] != redact.FilteredHeaderValue {
				t.Fatalf("derived ip = %v, want %q", m["ip"], redact.FilteredHeaderValue)
			}
		}

		// 3) Custom TrustedPlatform with verbatim comma-separated value
		{
			zl, buf := ginZapBuffer(t)
			r := gin.New()
			r.TrustedPlatform = "X-Cdn-Ip"
			r.Use(GinzapWithConfig(zl, &Config{Redaction: customPolicy}))
			r.GET("/h", func(c *gin.Context) { c.Status(http.StatusOK) })

			req := httptest.NewRequest(http.MethodGet, "/h", nil)
			req.RemoteAddr = "10.0.0.5:443"
			req.Header.Set("X-Cdn-Ip", "198.51.100.88, 203.0.113.10")
			r.ServeHTTP(httptest.NewRecorder(), req)

			line := buf.String()
			if strings.Contains(line, "198.51.100.88") || strings.Contains(line, "203.0.113.10") {
				t.Fatalf("verbatim multi-entry TrustedPlatform leaked into log: %s", line)
			}
			if m := decodeLogLine(t, line); m["ip"] != redact.FilteredHeaderValue {
				t.Fatalf("derived ip = %v, want %q", m["ip"], redact.FilteredHeaderValue)
			}
		}
	})
}

func TestCustomRecoveryWithConfig_CustomPolicyRedaction(t *testing.T) {
	policy, err := redact.Compile(redact.Config{
		ExtraHeaders: []string{"Host", "Transfer-Encoding", "X-Internal-Auth"},
		ExtraFields:  []string{"token"},
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("strips URL userinfo, masks Host/Transfer-Encoding/Headers/Query without mutating Request", func(t *testing.T) {
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(CustomRecoveryWithConfig(zl, &RecoveryConfig{
			Stack:     false,
			Redaction: policy,
		}))
		r.GET("/panic", func(c *gin.Context) { panic("boom-custom") })

		u, err := url.Parse("http://alice:userinfo-secret@secret-host.internal/panic?password=pw-secret&token=tok-secret&keep=ok")
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, u.String(), nil)
		req.Host = "secret-host.internal"
		req.RequestURI = u.String()
		req.TransferEncoding = []string{"secret-te"}
		req.Header.Set("X-Internal-Auth", "internal-secret")
		req.Header.Set("Authorization", "Bearer auth-secret")
		req.Header.Set("Transfer-Encoding", "secret-hdr-te")
		req.Header.Set("X-Trace-Id", "trace-keep")

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d, want 500", w.Code)
		}
		// 原请求不得被篡改。
		if req.Host != "secret-host.internal" || len(req.TransferEncoding) != 1 || req.TransferEncoding[0] != "secret-te" {
			t.Fatalf("original request mutated: Host=%q TE=%v", req.Host, req.TransferEncoding)
		}
		if req.URL.User == nil || req.Header.Get("X-Internal-Auth") != "internal-secret" {
			t.Fatalf("original request URL/Header mutated")
		}

		line := buf.String()
		for _, leak := range []string{
			"alice", "userinfo-secret",
			"secret-host.internal", "secret-te", "secret-hdr-te",
			"internal-secret", "auth-secret", "pw-secret", "tok-secret",
		} {
			if strings.Contains(line, leak) {
				t.Fatalf("recovery log leaked %q: %s", leak, line)
			}
		}
		m := decodeLogLine(t, line)
		dump, _ := m["request"].(string)
		if !strings.Contains(dump, "Host: [FILTERED]") {
			t.Fatalf("Host line not masked in DumpRequest: %q", dump)
		}
		if !strings.Contains(dump, "X-Internal-Auth: [FILTERED]") || !strings.Contains(dump, "Authorization: [FILTERED]") {
			t.Fatalf("sensitive headers not masked in DumpRequest: %q", dump)
		}
		if !strings.Contains(dump, "keep=ok") || !strings.Contains(dump, "trace-keep") {
			t.Fatalf("non-sensitive data missing from DumpRequest: %q", dump)
		}
	})

	t.Run("noop CustomRecoveryWithConfig preserves Host, Transfer-Encoding, userinfo, and headers", func(t *testing.T) {
		noop, err := redact.Compile(redact.Config{DisableDefault: true})
		if err != nil {
			t.Fatal(err)
		}
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(CustomRecoveryWithConfig(zl, &RecoveryConfig{
			Stack:     false,
			Redaction: noop,
		}))
		r.GET("/panic", func(c *gin.Context) { panic("boom-noop") })

		req := httptest.NewRequest(http.MethodGet, "http://alice:clear-pass@clear-host.internal/panic?password=clear-q", nil)
		req.Host = "clear-host.internal"
		req.Header.Set("Authorization", "Bearer clear-auth")

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		line := buf.String()
		for _, want := range []string{"clear-host.internal", "clear-q", "clear-auth"} {
			if !strings.Contains(line, want) {
				t.Fatalf("noop recovery must keep %q: %s", want, line)
			}
		}
	})

	t.Run("nil logger and nil RecoveryConfig safe", func(t *testing.T) {
		r := gin.New()
		r.Use(CustomRecoveryWithConfig(nil, nil))
		r.GET("/p", func(c *gin.Context) { panic("boom") })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/p", nil))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status=%d", w.Code)
		}
	})
}

func TestGinzapWithConfig_InvalidFormFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		secrets []string
	}{
		{
			name:    "missing equals sign",
			body:    "password=FORM-BAD-1&broken",
			secrets: []string{"FORM-BAD-1", "broken"},
		},
		{
			name:    "invalid percent escape",
			body:    "password=%ZZ&other=FORM-BAD-2",
			secrets: []string{"%ZZ", "FORM-BAD-2"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			zl, buf := ginZapBuffer(t)
			r := gin.New()
			r.Use(Ginzap(zl, "", false))

			var handlerBody string
			r.POST("/f", func(c *gin.Context) {
				b, _ := io.ReadAll(c.Request.Body)
				handlerBody = string(b)
				c.Status(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodPost, "/f", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if handlerBody != tc.body {
				t.Fatalf("handler body mutated: got %q, want %q", handlerBody, tc.body)
			}

			line := buf.String()
			for _, leak := range tc.secrets {
				if strings.Contains(line, leak) {
					t.Fatalf("invalid form leaked %q: %s", leak, line)
				}
			}
			m := decodeLogLine(t, line)
			if m["body"] != redact.Placeholder(len(tc.body)) {
				t.Fatalf("body=%v, want %q", m["body"], redact.Placeholder(len(tc.body)))
			}
			if m["body_size"] != float64(len(tc.body)) || m["body_truncated"] != false {
				t.Fatalf("unexpected body metadata: size=%v trunc=%v", m["body_size"], m["body_truncated"])
			}
		})
	}
}

func TestGinzapWithConfig_FallbackDisabledVsNoop(t *testing.T) {
	noFallbackPolicy, err := redact.Compile(redact.Config{FallbackFields: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	noopPolicy, err := redact.Compile(redact.Config{DisableDefault: true})
	if err != nil {
		t.Fatal(err)
	}

	run := func(policy *redact.Policy, method, target, contentType, body string, headers map[string]string) string {
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(GinzapWithConfig(zl, &Config{Redaction: policy}))
		r.Handle(method, "/x", func(c *gin.Context) { c.Status(http.StatusOK) })

		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return buf.String()
	}

	t.Run("unrecognized media type preserved by both", func(t *testing.T) {
		const txtBody = "password=PLAIN-TEXT-VAL"
		for _, tc := range []struct {
			name   string
			policy *redact.Policy
		}{
			{"empty FallbackFields", noFallbackPolicy},
			{"noop", noopPolicy},
		} {
			line := run(tc.policy, http.MethodPost, "/x", "text/plain", txtBody, nil)
			if loggedBodyField(t, line) != txtBody {
				t.Fatalf("%s must preserve text/plain verbatim: %s", tc.name, line)
			}
		}

		const mpBody = "--b\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\nMP-VAL\r\n--b--\r\n"
		line := run(noFallbackPolicy, http.MethodPost, "/x", "multipart/form-data; boundary=b", mpBody, nil)
		if loggedBodyField(t, line) != mpBody {
			t.Fatalf("empty FallbackFields must preserve multipart verbatim: %s", line)
		}
	})

	t.Run("structured JSON, headers, query, and fail-closed remain active with empty FallbackFields but off in noop", func(t *testing.T) {
		const jsonBody = `{"password":"JSON-SECRET","k":"v"}`
		hdrs := map[string]string{"Authorization": "Bearer HDR-SECRET"}

		nfLine := run(noFallbackPolicy, http.MethodPost, "/x?password=Q-SECRET", "application/json", jsonBody, hdrs)
		for _, leak := range []string{"JSON-SECRET", "HDR-SECRET", "Q-SECRET"} {
			if strings.Contains(nfLine, leak) {
				t.Fatalf("FallbackFields=[]string{} must still redact %q: %s", leak, nfLine)
			}
		}

		noopLine := run(noopPolicy, http.MethodPost, "/x?password=Q-SECRET", "application/json", jsonBody, hdrs)
		for _, want := range []string{"JSON-SECRET", "HDR-SECRET", "Q-SECRET"} {
			if !strings.Contains(noopLine, want) {
				t.Fatalf("noop must preserve %q: %s", want, noopLine)
			}
		}

		// 非法 JSON 与缺失 Content-Type：FallbackFields=[]string{} 仍占位，noop 仍明文。
		const badJSON = `{"password":"BAD-JSON-SECRET",`
		nfBad := run(noFallbackPolicy, http.MethodPost, "/x", "application/json", badJSON, nil)
		if strings.Contains(nfBad, "BAD-JSON-SECRET") || loggedBodyField(t, nfBad) != redact.Placeholder(len(badJSON)) {
			t.Fatalf("FallbackFields=[]string{} must fail-closed invalid JSON: %s", nfBad)
		}
		noopBad := run(noopPolicy, http.MethodPost, "/x", "application/json", badJSON, nil)
		if loggedBodyField(t, noopBad) != badJSON {
			t.Fatalf("noop must preserve invalid JSON: %s", noopBad)
		}

		nfNoCT := run(noFallbackPolicy, http.MethodPost, "/x", "", badJSON, nil)
		if strings.Contains(nfNoCT, "BAD-JSON-SECRET") || loggedBodyField(t, nfNoCT) != redact.Placeholder(len(badJSON)) {
			t.Fatalf("FallbackFields=[]string{} must fail-closed missing Content-Type: %s", nfNoCT)
		}
	})
}

func TestGinzapWithConfig_ReadErrorPartialPrefixFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name        string
		contentType string
		prefix      string
	}{
		{
			name:        "json read error with partial secret prefix",
			contentType: "application/json",
			prefix:      `{"password":"PARTIAL-ERR-SECRET",`,
		},
		{
			name:        "text/plain read error with partial secret prefix",
			contentType: "text/plain",
			prefix:      "prefix password=PARTIAL-ERR-SECRET",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zl, buf := ginZapBuffer(t)
			r := gin.New()
			r.Use(Ginzap(zl, "", false))

			var gotBytes []byte
			var gotErr error
			r.POST("/err", func(c *gin.Context) {
				gotBytes, gotErr = io.ReadAll(c.Request.Body)
				c.Status(http.StatusOK)
			})

			readBoom := errors.New("stream reset")
			req := httptest.NewRequest(http.MethodPost, "/err", nil)
			req.Header.Set("Content-Type", tc.contentType)
			req.Body = io.NopCloser(&partialErrReader{prefix: []byte(tc.prefix), err: readBoom})

			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if !bytes.Equal(gotBytes, []byte(tc.prefix)) || !errors.Is(gotErr, readBoom) {
				t.Fatalf("handler must receive partial prefix and original read error: bytes=%q err=%v", gotBytes, gotErr)
			}

			line := buf.String()
			if strings.Contains(line, "PARTIAL-ERR-SECRET") {
				t.Fatalf("read error leaked sensitive prefix: %s", line)
			}
			m := decodeLogLine(t, line)
			if m["body"] != redact.Placeholder(len(tc.prefix)) {
				t.Fatalf("body=%v, want %q", m["body"], redact.Placeholder(len(tc.prefix)))
			}
			if m["body_size"] != float64(len(tc.prefix)) || m["body_truncated"] != false {
				t.Fatalf("unexpected body metadata: size=%v trunc=%v", m["body_size"], m["body_truncated"])
			}
			if m["error"] != readBoom.Error() {
				t.Fatalf("error field=%v, want %q", m["error"], readBoom.Error())
			}
		})
	}

	t.Run("partial read error uses Content-Length when larger than prefix", func(t *testing.T) {
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(Ginzap(zl, "", false))
		r.POST("/err-cl", func(c *gin.Context) {
			_, _ = io.ReadAll(c.Request.Body)
			c.Status(http.StatusOK)
		})

		prefix := `{"password":"CL-SECRET",`
		req := httptest.NewRequest(http.MethodPost, "/err-cl", nil)
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = 4096
		req.Body = io.NopCloser(&partialErrReader{prefix: []byte(prefix), err: errors.New("eof reset")})
		r.ServeHTTP(httptest.NewRecorder(), req)

		line := buf.String()
		if strings.Contains(line, "CL-SECRET") {
			t.Fatalf("leaked partial prefix: %s", line)
		}
		m := decodeLogLine(t, line)
		if m["body"] != redact.Placeholder(4096) || m["body_size"] != float64(4096) {
			t.Fatalf("body=%v body_size=%v, want placeholder/4096", m["body"], m["body_size"])
		}
	})

	t.Run("zero-byte read error with positive Content-Length emits placeholder and body_size", func(t *testing.T) {
		zl, buf := ginZapBuffer(t)
		r := gin.New()
		r.Use(Ginzap(zl, "", false))
		r.POST("/err-zero-cl", func(c *gin.Context) {
			_, _ = io.ReadAll(c.Request.Body)
			c.Status(http.StatusOK)
		})

		req := httptest.NewRequest(http.MethodPost, "/err-zero-cl", nil)
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = 2048
		req.Body = io.NopCloser(&partialErrReader{prefix: nil, err: errors.New("immediate reset")})
		r.ServeHTTP(httptest.NewRecorder(), req)

		m := decodeLogLine(t, buf.String())
		if m["body"] != redact.Placeholder(2048) || m["body_size"] != float64(2048) {
			t.Fatalf("body=%v body_size=%v, want placeholder/2048", m["body"], m["body_size"])
		}
	})
}

func TestGinzapWithConfig_ProblemJSONAndExtraFields(t *testing.T) {
	policy, err := redact.Compile(redact.Config{
		ExtraFields: []string{"token"},
	})
	if err != nil {
		t.Fatal(err)
	}

	zl, buf := ginZapBuffer(t)
	r := gin.New()
	r.Use(GinzapWithConfig(zl, &Config{Redaction: policy}))

	const rawBody = `{"title":"bad","password":"PROB-SECRET","token":"TOK-SECRET","id":9007199254740993}`
	var handlerBody string
	r.POST("/prob", func(c *gin.Context) {
		b, _ := io.ReadAll(c.Request.Body)
		handlerBody = string(b)
		c.Status(http.StatusBadRequest)
	})

	req := httptest.NewRequest(http.MethodPost, "/prob", strings.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/problem+json; charset=utf-8")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if handlerBody != rawBody {
		t.Fatalf("handler body mutated: got %q, want %q", handlerBody, rawBody)
	}

	line := buf.String()
	for _, leak := range []string{"PROB-SECRET", "TOK-SECRET"} {
		if strings.Contains(line, leak) {
			t.Fatalf("problem+json leaked %q: %s", leak, line)
		}
	}
	bodyField := loggedBodyField(t, line)
	if !strings.Contains(bodyField, "9007199254740993") ||
		!strings.Contains(bodyField, `"title":"bad"`) ||
		strings.Count(bodyField, `"******"`) != 2 {
		t.Fatalf("unexpected problem+json logged body: %q", bodyField)
	}
	m := decodeLogLine(t, line)
	if m["body_size"] != float64(len(rawBody)) {
		t.Fatalf("body_size=%v, want %d", m["body_size"], len(rawBody))
	}
}
