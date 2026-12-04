package httpclient_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TomWu-Alchemi/project-framework/httpclient"
	"github.com/TomWu-Alchemi/project-framework/logger"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const testRequestID = "req-http-1"

// newObservedClient 构造 DAL 日志由 observer 捕获的客户端（Info 起步，Info/Warn 均可见）。
func newObservedClient(t *testing.T) (*httpclient.DalHttpClient, *observer.ObservedLogs) {
	t.Helper()
	core, observed := observer.New(zap.InfoLevel)
	c := httpclient.NewDalHttpClient(httpclient.DalHttpClientConf{
		Timeout: 5 * time.Second,
		DalLog:  zap.New(core),
	})
	return c, observed
}

// assertRequestID 断言日志条目带有期望的 request_id。
func assertRequestID(t *testing.T, entry observer.LoggedEntry, want string) {
	t.Helper()
	if got := entry.ContextMap()["request_id"]; got != want {
		t.Fatalf("message %q request_id = %#v, want %q (fields=%v)", entry.Message, got, want, entry.ContextMap())
	}
}

// PostJson 的 2xx / 非 2xx DAL 日志均携带 request_id；且出站请求头不自动带 X-Request-ID。
func TestPostJson_RequestIDWithoutHeaderPropagation(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		wantErr   bool
		wantLevel zapcore.Level
	}{
		{name: "2xx", status: http.StatusOK, wantLevel: zap.InfoLevel},
		{name: "non-2xx", status: http.StatusInternalServerError, wantErr: true, wantLevel: zap.WarnLevel},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			receivedHeader := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				receivedHeader <- r.Header.Get("X-Request-ID")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			t.Cleanup(srv.Close)

			c, observed := newObservedClient(t)
			ctx := logger.WithRequestID(t.Context(), testRequestID)
			err := c.PostJson(ctx, srv.URL, map[string]string{"X-Biz-Header": "biz"}, map[string]int{"n": 1}, nil)

			if tc.wantErr {
				if err == nil {
					t.Fatal("expected non-2xx error")
				}
				if !errors.Is(err, httpclient.ErrFailedRequest) {
					t.Fatalf("err = %v, want ErrFailedRequest chain", err)
				}
			} else if err != nil {
				t.Fatalf("PostJson error = %v", err)
			}

			logs := observed.FilterMessage("PostJson").All()
			if len(logs) != 1 {
				t.Fatalf("PostJson DAL log entries = %d, want 1", len(logs))
			}
			if logs[0].Level != tc.wantLevel {
				t.Fatalf("DAL log level = %v, want %v", logs[0].Level, tc.wantLevel)
			}
			assertRequestID(t, logs[0], testRequestID)

			// 边界契约：DAL 日志携带 request_id，但绝不自动向下游写 X-Request-ID 头。
			if got := <-receivedHeader; got != "" {
				t.Fatalf("server received X-Request-ID = %q, want empty", got)
			}
		})
	}
}

// GetWithRetry 正常响应（Info）与重试告警（Warn）均携带 request_id。
func TestGetWithRetry_RequestIDOnSuccessAndRetry(t *testing.T) {
	t.Run("normal response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(srv.Close)

		c, observed := newObservedClient(t)
		ctx := logger.WithRequestID(t.Context(), testRequestID)
		body, err := c.GetWithRetry(ctx, srv.URL, nil, nil, 1)
		if err != nil {
			t.Fatalf("GetWithRetry error = %v", err)
		}
		if string(body) != `{"ok":true}` {
			t.Fatalf("body = %q", body)
		}

		logs := observed.FilterMessage("GetWithRetry").All()
		if len(logs) != 1 {
			t.Fatalf("DAL log entries = %d, want 1", len(logs))
		}
		if logs[0].Level != zap.InfoLevel {
			t.Fatalf("level = %v, want Info", logs[0].Level)
		}
		assertRequestID(t, logs[0], testRequestID)
	})

	t.Run("retry warning and final info", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if hits.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(srv.Close)

		c, observed := newObservedClient(t)
		ctx := logger.WithRequestID(t.Context(), testRequestID)
		if _, err := c.GetWithRetry(ctx, srv.URL, nil, nil, 2); err != nil {
			t.Fatalf("GetWithRetry error = %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("server hits = %d, want 2", hits.Load())
		}

		logs := observed.FilterMessage("GetWithRetry").All()
		if len(logs) != 2 {
			t.Fatalf("DAL log entries = %d, want 2 (retry Warn + final Info)", len(logs))
		}
		if logs[0].Level != zap.WarnLevel {
			t.Fatalf("first entry level = %v, want Warn", logs[0].Level)
		}
		if logs[1].Level != zap.InfoLevel {
			t.Fatalf("second entry level = %v, want Info", logs[1].Level)
		}
		for _, entry := range logs {
			assertRequestID(t, entry, testRequestID)
		}
	})
}
