package rpc

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/TomWu-Alchemi/project-framework/internal/logutil"
	"github.com/TomWu-Alchemi/project-framework/redact"
	"github.com/nats-io/nats.go/micro"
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

func newRPCObservedLogger(level zapcore.Level) (*zap.Logger, *observer.ObservedLogs, *syncBuffer) {
	obsCore, observed := observer.New(level)
	buf := &syncBuffer{}
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.TimeKey = ""
	jsonCore := zapcore.NewCore(zapcore.NewJSONEncoder(encCfg), zapcore.AddSync(buf), level)
	return zap.New(zapcore.NewTee(obsCore, jsonCore)), observed, buf
}

func cloneMicroHeaders(h micro.Headers) micro.Headers {
	out := make(micro.Headers, len(h))
	for k, vs := range h {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func assertNonePresent(t *testing.T, haystack string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if strings.Contains(haystack, s) {
			t.Fatalf("serialized log leaked %q: %s", s, haystack)
		}
	}
}

func TestNatsRpcAccessLog_DefaultPolicyAccessAndRecovery(t *testing.T) {
	sensitiveHeaders := micro.Headers{
		"authorization":       {"Bearer auth-secret"},
		"Cookie":              {"sid=cookie-secret"},
		"Set-Cookie":          {"sid=setcookie-secret"},
		"x-api-key":           {"apikey-secret"},
		"Proxy-Authorization": {"Basic proxy-secret"},
		"WWW-Authenticate":    {"Bearer www-secret"},
		"X-Trace-Id":          {"trace-keep"},
	}

	t.Run("access log masks headers and nested JSON while preserving handler payload and big ints", func(t *testing.T) {
		accessLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
		rawJSON := []byte(`{"id":9007199254740993,"password":"top-secret","nested":{"Password":"nested-secret","uid":18446744073709551615},"items":[{"password":"arr-secret"}],"keep":"ok"}`)
		origData := bytes.Clone(rawJSON)
		hdrs := cloneMicroHeaders(sensitiveHeaders)
		origHdrs := cloneMicroHeaders(hdrs)

		var gotHandlerData []byte
		var gotHandlerHdrs micro.Headers
		h := natsRpcAccessLogWithPolicy(
			func(ctx context.Context, req micro.Request) {
				gotHandlerData = bytes.Clone(req.Data())
				gotHandlerHdrs = cloneMicroHeaders(req.Headers())
				_ = req.Respond([]byte("ok"))
			},
			nil, // nil => DefaultPolicy()
			false,
			func() *zap.Logger { return accessLog },
			func() *zap.Logger { return nil },
			func() *zap.Logger { return nil },
		)

		req := &fakeRequest{subject: "svc.login", data: rawJSON, headers: hdrs}
		h(t.Context(), req)

		if !bytes.Equal(gotHandlerData, origData) || !bytes.Equal(req.data, origData) {
			t.Fatalf("handler or request Data mutated")
		}
		if !reflect.DeepEqual(gotHandlerHdrs, origHdrs) || !reflect.DeepEqual(req.headers, origHdrs) {
			t.Fatalf("handler or request Headers mutated:\ngot=%#v\nwant=%#v", req.headers, origHdrs)
		}

		assertNonePresent(t, rawBuf.String(),
			"auth-secret", "cookie-secret", "setcookie-secret",
			"apikey-secret", "proxy-secret", "www-secret",
			"top-secret", "nested-secret", "arr-secret",
		)

		entries := observed.All()
		if len(entries) != 1 {
			t.Fatalf("entries=%d, want 1", len(entries))
		}
		m := entries[0].ContextMap()
		hdrLog, _ := m["header"].(string)
		for _, want := range []string{
			"authorization:" + "[" + redact.FilteredHeaderValue + "]",
			"Cookie:" + "[" + redact.FilteredHeaderValue + "]",
			"Set-Cookie:" + "[" + redact.FilteredHeaderValue + "]",
			"x-api-key:" + "[" + redact.FilteredHeaderValue + "]",
			"Proxy-Authorization:" + "[" + redact.FilteredHeaderValue + "]",
			"WWW-Authenticate:" + "[" + redact.FilteredHeaderValue + "]",
			"X-Trace-Id:[trace-keep]",
		} {
			if !strings.Contains(hdrLog, want) {
				t.Fatalf("header log missing %q: %s", want, hdrLog)
			}
		}

		dataLog, _ := m["data"].(string)
		if !strings.Contains(dataLog, "9007199254740993") || !strings.Contains(dataLog, "18446744073709551615") || !strings.Contains(dataLog, `"keep":"ok"`) {
			t.Fatalf("data log lost big ints or non-sensitive fields: %s", dataLog)
		}
		if m["data_truncated"] != false || m["data_size"] != int64(len(origData)) {
			t.Fatalf("unexpected metadata: truncated=%v size=%v", m["data_truncated"], m["data_size"])
		}
	})

	t.Run("access log placeholders non-JSON data by default", func(t *testing.T) {
		accessLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
		rawNonJSON := []byte("plain protobuf or text password=NONJSON-SECRET")
		origData := bytes.Clone(rawNonJSON)

		h := natsRpcAccessLogWithPolicy(
			func(ctx context.Context, req micro.Request) {
				if !bytes.Equal(req.Data(), origData) {
					t.Error("handler saw altered data")
				}
			},
			redact.DefaultPolicy(),
			false,
			func() *zap.Logger { return accessLog },
			func() *zap.Logger { return nil },
			func() *zap.Logger { return nil },
		)
		req := &fakeRequest{subject: "svc.raw", data: rawNonJSON}
		h(t.Context(), req)

		assertNonePresent(t, rawBuf.String(), "NONJSON-SECRET", "plain protobuf")
		m := observed.All()[0].ContextMap()
		if m["data"] != redact.Placeholder(len(origData)) || m["data_truncated"] != false || m["data_size"] != int64(len(origData)) {
			t.Fatalf("unexpected non-JSON placeholder log: %v", m)
		}
	})

	t.Run("panic recovery logs mask headers and JSON data and placeholder non-JSON data", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			data    []byte
			wantPh  bool
			secrets []string
		}{
			{
				name:    "json panic",
				data:    []byte(`{"id":9007199254740993,"password":"panic-json-secret"}`),
				wantPh:  false,
				secrets: []string{"panic-json-secret", "panic-auth-secret"},
			},
			{
				name:    "non-json panic",
				data:    []byte("raw-panic-payload-password=panic-raw-secret"),
				wantPh:  true,
				secrets: []string{"panic-raw-secret", "raw-panic-payload", "panic-auth-secret"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				recoveryLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
				hdrs := micro.Headers{
					"Authorization": {"Bearer panic-auth-secret"},
					"X-Trace-Id":    {"trace-panic-keep"},
				}
				origHdrs := cloneMicroHeaders(hdrs)
				origData := bytes.Clone(tc.data)

				h := natsRpcAccessLogWithPolicy(
					func(context.Context, micro.Request) { panic("rpc-boom") },
					nil,
					false,
					func() *zap.Logger { return nil },
					func() *zap.Logger { return recoveryLog },
					func() *zap.Logger { return nil },
				)
				req := &fakeRequest{subject: "svc.panic", data: tc.data, headers: hdrs}
				h(t.Context(), req)

				if !req.responded || req.errCode != "500" || req.errDesc != "internal error" {
					t.Fatalf("expected 500 error response, got code=%q desc=%q", req.errCode, req.errDesc)
				}
				if !bytes.Equal(req.data, origData) || !reflect.DeepEqual(req.headers, origHdrs) {
					t.Fatal("recovery mutated original request data or headers")
				}
				assertNonePresent(t, rawBuf.String(), tc.secrets...)

				m := observed.All()[0].ContextMap()
				hdrLog, _ := m["header"].(string)
				if !strings.Contains(hdrLog, "Authorization:["+redact.FilteredHeaderValue+"]") || !strings.Contains(hdrLog, "X-Trace-Id:[trace-panic-keep]") {
					t.Fatalf("unexpected recovery header log: %q", hdrLog)
				}
				dataLog, _ := m["data"].(string)
				if tc.wantPh {
					if dataLog != redact.Placeholder(len(origData)) {
						t.Fatalf("recovery non-JSON data=%q, want %q", dataLog, redact.Placeholder(len(origData)))
					}
				} else {
					if !strings.Contains(dataLog, "9007199254740993") || !strings.Contains(dataLog, `"password":"******"`) {
						t.Fatalf("recovery JSON data unexpected: %q", dataLog)
					}
				}
			})
		}
	})

	t.Run("fallback recovery when recoveryLog is nil emits no headers or data", func(t *testing.T) {
		fallbackLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
		h := natsRpcAccessLogWithPolicy(
			func(context.Context, micro.Request) { panic("fb-boom") },
			nil,
			true,
			func() *zap.Logger { return nil },
			func() *zap.Logger { return nil },
			func() *zap.Logger { return fallbackLog },
		)
		req := &fakeRequest{
			subject: "svc.fb",
			data:    []byte("password=FB-SECRET"),
			headers: micro.Headers{"Authorization": {"Bearer FB-AUTH"}},
		}
		h(t.Context(), req)
		assertNonePresent(t, rawBuf.String(), "FB-SECRET", "FB-AUTH")
		if len(observed.All()) != 1 || observed.All()[0].ContextMap()["path"] != "svc.fb" {
			t.Fatalf("unexpected fallback log: %v", observed.All())
		}
	})

	t.Run("exported wrappers delegate safely and preserve handler inputs", func(t *testing.T) {
		origData := []byte(`{"password":"sec"}`)
		origHdrs := micro.Headers{"Authorization": {"Bearer sec"}}

		for _, wrap := range []func(func(context.Context, micro.Request)) func(context.Context, micro.Request){
			NatsRpcAccessLog,
			func(fn func(context.Context, micro.Request)) func(context.Context, micro.Request) {
				return NatsRpcAccessLogWithConfig(AccessLogConfig{}, fn)
			},
		} {
			var called bool
			h := wrap(func(ctx context.Context, req micro.Request) {
				called = true
				if !bytes.Equal(req.Data(), origData) || !reflect.DeepEqual(req.Headers(), origHdrs) {
					t.Error("exported wrapper altered request data/headers")
				}
				_ = req.Respond([]byte("ok"))
			})
			req := &fakeRequest{subject: "svc.wrap", data: bytes.Clone(origData), headers: cloneMicroHeaders(origHdrs)}
			h(t.Context(), req)
			if !called || !req.responded {
				t.Fatal("handler did not run or respond")
			}

			hp := wrap(func(context.Context, micro.Request) { panic("wrap-boom") })
			preq := &fakeRequest{subject: "svc.wrap.panic", data: bytes.Clone(origData), headers: cloneMicroHeaders(origHdrs)}
			hp(t.Context(), preq)
			if preq.errCode != "500" {
				t.Fatalf("panic response code=%q, want 500", preq.errCode)
			}
		}
	})
}

func TestNatsRpcAccessLogWithConfig_ExtensionsAndRawUnparsed(t *testing.T) {
	t.Run("ExtraHeaders and ExtraFields extend default baseline", func(t *testing.T) {
		policy, err := redact.Compile(redact.Config{
			ExtraHeaders: []string{"X-Internal-Token"},
			ExtraFields:  []string{"phone", "secret_code"},
		})
		if err != nil {
			t.Fatal(err)
		}

		accessLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
		h := natsRpcAccessLogWithPolicy(
			func(context.Context, micro.Request) {},
			policy,
			false,
			func() *zap.Logger { return accessLog },
			func() *zap.Logger { return nil },
			func() *zap.Logger { return nil },
		)
		req := &fakeRequest{
			subject: "svc.custom",
			headers: micro.Headers{
				"x-internal-token": {"tok-custom-secret"},
				"Authorization":    {"Bearer auth-default-secret"},
				"X-Keep":           {"keep-hdr"},
			},
			data: []byte(`{"password":"pw-sec","phone":"13800138000","meta":{"secret_code":"code-sec"},"ok":"yes"}`),
		}
		h(t.Context(), req)

		assertNonePresent(t, rawBuf.String(), "tok-custom-secret", "auth-default-secret", "pw-sec", "13800138000", "code-sec")
		m := observed.All()[0].ContextMap()
		hdrLog, _ := m["header"].(string)
		if !strings.Contains(hdrLog, "x-internal-token:["+redact.FilteredHeaderValue+"]") ||
			!strings.Contains(hdrLog, "Authorization:["+redact.FilteredHeaderValue+"]") ||
			!strings.Contains(hdrLog, "X-Keep:[keep-hdr]") {
			t.Fatalf("unexpected custom header log: %q", hdrLog)
		}
		dataLog, _ := m["data"].(string)
		if !strings.Contains(dataLog, `"ok":"yes"`) || strings.Count(dataLog, `"******"`) != 3 {
			t.Fatalf("unexpected custom JSON data log: %q", dataLog)
		}
	})

	t.Run("AllowRawUnparsedData=true preserves safe raw text and placeholders unmasked secrets", func(t *testing.T) {
		policy, err := redact.Compile(redact.Config{
			ExtraFields: []string{"token"},
		})
		if err != nil {
			t.Fatal(err)
		}

		t.Run("safe non-JSON text preserved", func(t *testing.T) {
			accessLog, observed, _ := newRPCObservedLogger(zap.InfoLevel)
			raw := []byte("proto-event order=123 please reset password later")
			h := natsRpcAccessLogWithPolicy(
				func(context.Context, micro.Request) {},
				policy,
				true,
				func() *zap.Logger { return accessLog },
				func() *zap.Logger { return nil },
				func() *zap.Logger { return nil },
			)
			h(t.Context(), &fakeRequest{subject: "svc.raw.safe", data: raw})

			m := observed.All()[0].ContextMap()
			if m["data"] != string(raw) || m["data_truncated"] != false || m["data_size"] != int64(len(raw)) {
				t.Fatalf("safe raw payload altered: %v", m)
			}
		})

		t.Run("non-JSON text containing unmasked sensitive value is placeholdered", func(t *testing.T) {
			for _, payload := range [][]byte{
				[]byte("event token=RAW-TOK-SECRET"),
				[]byte("password: RAW-PW-SECRET"),
				[]byte(`{"password":"BAD-JSON-SECRET",`),
				[]byte(`{"a":1}{"token":"TRAILING-SECRET"}`),
			} {
				accessLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
				h := natsRpcAccessLogWithPolicy(
					func(context.Context, micro.Request) {},
					policy,
					true,
					func() *zap.Logger { return accessLog },
					func() *zap.Logger { return nil },
					func() *zap.Logger { return nil },
				)
				h(t.Context(), &fakeRequest{subject: "svc.raw.leak", data: payload})

				assertNonePresent(t, rawBuf.String(), "RAW-TOK-SECRET", "RAW-PW-SECRET", "BAD-JSON-SECRET", "TRAILING-SECRET")
				m := observed.All()[0].ContextMap()
				if m["data"] != redact.Placeholder(len(payload)) || m["data_size"] != int64(len(payload)) {
					t.Fatalf("unsafe raw payload %q not placeholdered: %v", payload, m)
				}
			}
		})
	})

	t.Run("noop + AllowRawUnparsedData=true vs false over 256KiB and small non-JSON", func(t *testing.T) {
		noopPolicy, err := redact.Compile(redact.Config{DisableDefault: true})
		if err != nil {
			t.Fatal(err)
		}

		smallNonJSON := []byte("raw-small-password=VISIBLE")
		bigNonJSON := []byte("prefix-password=RAW-BIG-" + strings.Repeat("x", logutil.MaxLogBytes+2048))
		bigJSON := []byte(`{"password":"BIG-JSON-SECRET","pad":"` + strings.Repeat("y", logutil.MaxLogBytes+2048) + `"}`)

		// 1) noop + AllowRawUnparsedData=true: 超 256KiB 非 JSON 走明文前缀截断
		{
			accessLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
			h := natsRpcAccessLogWithPolicy(
				func(context.Context, micro.Request) {},
				noopPolicy,
				true,
				func() *zap.Logger { return accessLog },
				func() *zap.Logger { return nil },
				func() *zap.Logger { return nil },
			)
			h(t.Context(), &fakeRequest{
				subject: "svc.noop.raw",
				data:    bigNonJSON,
				headers: micro.Headers{"Authorization": {"Bearer CLEAR-HDR"}},
			})
			m := observed.All()[0].ContextMap()
			loggedData, _ := m["data"].(string)
			if len(loggedData) != logutil.MaxLogBytes || loggedData != string(bigNonJSON[:logutil.MaxLogBytes]) {
				t.Fatalf("noop+AllowRawUnparsedData=true must keep 256KiB plaintext prefix: len=%d", len(loggedData))
			}
			if m["data_truncated"] != true || m["data_size"] != int64(len(bigNonJSON)) {
				t.Fatalf("unexpected truncation metadata: %v", m)
			}
			if !strings.Contains(rawBuf.String(), "CLEAR-HDR") || !strings.Contains(rawBuf.String(), "RAW-BIG-") {
				t.Fatalf("noop+AllowRawUnparsedData=true should log plaintext: %s", rawBuf.String())
			}
		}

		// 2) noop + AllowRawUnparsedData=false: 无论大小，非 JSON 载荷均输出占位符（fail-closed）
		for _, tc := range []struct {
			name      string
			payload   []byte
			wantTrunc bool
		}{
			{name: "small non-JSON", payload: smallNonJSON, wantTrunc: false},
			{name: "over-256KiB non-JSON", payload: bigNonJSON, wantTrunc: true},
		} {
			t.Run("noop+AllowRawUnparsedData=false/"+tc.name, func(t *testing.T) {
				accessLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
				h := natsRpcAccessLogWithPolicy(
					func(context.Context, micro.Request) {},
					noopPolicy,
					false,
					func() *zap.Logger { return accessLog },
					func() *zap.Logger { return nil },
					func() *zap.Logger { return nil },
				)
				h(t.Context(), &fakeRequest{subject: "svc.noop.noraw", data: tc.payload})
				assertNonePresent(t, rawBuf.String(), "VISIBLE", "RAW-BIG-")
				m := observed.All()[0].ContextMap()
				if m["data"] != redact.Placeholder(len(tc.payload)) ||
					m["data_truncated"] != tc.wantTrunc ||
					m["data_size"] != int64(len(tc.payload)) {
					t.Fatalf("noop+AllowRawUnparsedData=false must fail closed: %v", m)
				}
			})
		}

		// 3) 默认策略下超 256KiB 合法 JSON 在解析前短路为占位符
		{
			accessLog, observed, rawBuf := newRPCObservedLogger(zap.InfoLevel)
			h := natsRpcAccessLogWithPolicy(
				func(context.Context, micro.Request) {},
				redact.DefaultPolicy(),
				true,
				func() *zap.Logger { return accessLog },
				func() *zap.Logger { return nil },
				func() *zap.Logger { return nil },
			)
			h(t.Context(), &fakeRequest{subject: "svc.big.json", data: bigJSON})
			assertNonePresent(t, rawBuf.String(), "BIG-JSON-SECRET")
			m := observed.All()[0].ContextMap()
			if m["data"] != redact.Placeholder(len(bigJSON)) || m["data_truncated"] != true || m["data_size"] != int64(len(bigJSON)) {
				t.Fatalf("expected pre-parse placeholder for >256KiB JSON: %v", m)
			}
		}
	})
}

func TestNatsRpcAccessLogWithConfig_ConcurrentSharedPolicy(t *testing.T) {
	policy, err := redact.Compile(redact.Config{
		ExtraHeaders: []string{"X-RPC-Secret"},
		ExtraFields:  []string{"api_secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	accessLog, _, rawBuf := newRPCObservedLogger(zap.InfoLevel)
	h := natsRpcAccessLogWithPolicy(
		func(ctx context.Context, req micro.Request) {
			_ = req.Respond([]byte("ok"))
		},
		policy,
		false,
		func() *zap.Logger { return accessLog },
		func() *zap.Logger { return nil },
		func() *zap.Logger { return nil },
	)

	const workers = 8
	const iters = 25
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				req := &fakeRequest{
					subject: fmt.Sprintf("svc.w%d", id),
					headers: micro.Headers{
						"Authorization": {fmt.Sprintf("Bearer a-%d-%d", id, i)},
						"X-RPC-Secret":  {fmt.Sprintf("r-%d-%d", id, i)},
					},
					data: []byte(fmt.Sprintf(`{"password":"pw-%d-%d","api_secret":"as-%d-%d","id":%d}`, id, i, id, i, i)),
				}
				h(t.Context(), req)
			}
		}(w)
	}
	wg.Wait()
	assertNonePresent(t, rawBuf.String(), "Bearer a-", "r-", "pw-", "as-")
}
