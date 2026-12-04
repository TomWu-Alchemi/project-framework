package cacheproxy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/TomWu-Alchemi/project-framework/logger"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// hookCache 封装 memCache，用于按测试需求注入 Get 错误、Set 错误或 Set panic。
type hookCache struct {
	*memCache
	getErr   error
	setErr   error
	setPanic any
}

func (h *hookCache) Get(ctx context.Context, key string) (StringView, bool, error) {
	if h.getErr != nil {
		h.mu.Lock()
		h.gets++
		h.mu.Unlock()
		return StringView{}, false, h.getErr
	}
	return h.memCache.Get(ctx, key)
}

func (h *hookCache) Set(ctx context.Context, key string, value StringView, expired, emptyExpired time.Duration) error {
	if h.setPanic != nil {
		panic(h.setPanic)
	}
	if h.setErr != nil {
		return h.setErr
	}
	return h.memCache.Set(ctx, key, value, expired, emptyExpired)
}

func newObservedProxy(cache Cache, level zapcore.Level) (*CacheProxy, *observer.ObservedLogs) {
	core, observed := observer.New(level)
	p := newCacheProxy(&redis.Client{}, WithLogger(zap.New(core)), WithFetchTimeout(time.Minute))
	p.cache = cache
	return p, observed
}

func waitForObservedMessage(t *testing.T, observed *observer.ObservedLogs, msg string, want int) []observer.LoggedEntry {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries := observed.FilterMessage(msg).All()
		if len(entries) >= want {
			return entries
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d %q log(s), got %d (all=%v)",
				want, msg, len(entries), observed.All())
		}
		time.Sleep(time.Millisecond)
	}
}

func assertEntryFields(t *testing.T, entry observer.LoggedEntry, wantLevel zapcore.Level, wantKey, wantReqID string) map[string]any {
	t.Helper()
	if entry.Level != wantLevel {
		t.Fatalf("message %q level = %v, want %v", entry.Message, entry.Level, wantLevel)
	}
	fields := entry.ContextMap()
	if gotKey, _ := fields["key"].(string); gotKey != wantKey {
		t.Fatalf("message %q key = %#v, want %q (fields=%v)", entry.Message, fields["key"], wantKey, fields)
	}
	if gotReqID, _ := fields["request_id"].(string); gotReqID != wantReqID {
		t.Fatalf("message %q request_id = %#v, want %q (fields=%v)", entry.Message, fields["request_id"], wantReqID, fields)
	}
	return fields
}

func TestCacheProxy_AsyncMissSetLogsEmitRequestID(t *testing.T) {
	t.Run("async setData failed", func(t *testing.T) {
		const (
			key   = "k-async-set-err"
			reqID = "req-async-set-err"
		)
		hc := &hookCache{memCache: newMemCache(), setErr: errors.New("redis async write failed")}
		p, observed := newObservedProxy(hc, zap.WarnLevel)

		parent, cancel := context.WithCancel(logger.WithRequestID(t.Context(), reqID))
		got, hit, err := p.GetHit(parent, CacheContext{}, key, SingleGetterFunc(
			func(context.Context, string) (string, bool, error) {
				return "fresh", false, nil
			}))
		cancel() // 请求结束后立即取消：WithoutCancel 必须仍保留 request_id
		if err != nil || hit || got != "fresh" {
			t.Fatalf("GetHit got=%q hit=%v err=%v", got, hit, err)
		}

		entries := waitForObservedMessage(t, observed, "cacheproxy async setData failed", 1)
		fields := assertEntryFields(t, entries[0], zap.ErrorLevel, key, reqID)
		if !strings.Contains(fmt.Sprint(fields["error"]), "redis async write failed") {
			t.Fatalf("unexpected error field: %v", fields["error"])
		}
	})

	t.Run("async setData panic", func(t *testing.T) {
		const (
			key   = "k-async-set-panic"
			reqID = "req-async-set-panic"
		)
		hc := &hookCache{memCache: newMemCache(), setPanic: "boom-async-set"}
		p, observed := newObservedProxy(hc, zap.WarnLevel)

		parent, cancel := context.WithCancel(logger.WithRequestID(t.Context(), reqID))
		got, hit, err := p.GetHit(parent, CacheContext{}, key, SingleGetterFunc(
			func(context.Context, string) (string, bool, error) {
				return "fresh", false, nil
			}))
		cancel()
		if err != nil || hit || got != "fresh" {
			t.Fatalf("GetHit got=%q hit=%v err=%v", got, hit, err)
		}

		entries := waitForObservedMessage(t, observed, "cacheproxy setData panic", 1)
		fields := assertEntryFields(t, entries[0], zap.ErrorLevel, key, reqID)
		if fields["panic"] != "boom-async-set" {
			t.Fatalf("panic field = %#v, want boom-async-set", fields["panic"])
		}
		if stack, _ := fields["stack"].(string); strings.TrimSpace(stack) == "" {
			t.Fatalf("expected non-empty stack field, got %v", fields)
		}
	})
}

func TestCacheProxy_AsyncRefreshLogsEmitRequestID(t *testing.T) {
	setupExpired := func(hc *hookCache, key string) (*CacheProxy, *observer.ObservedLogs) {
		hc.store[key] = StringView{
			Ctime: time.Now().Add(-time.Hour),
			Data:  "stale",
		}
		return newObservedProxy(hc, zap.WarnLevel)
	}

	t.Run("refresh getResource failed", func(t *testing.T) {
		const (
			key   = "k-refresh-get-err"
			reqID = "req-refresh-get-err"
		)
		hc := &hookCache{memCache: newMemCache()}
		p, observed := setupExpired(hc, key)

		parent, cancel := context.WithCancel(logger.WithRequestID(t.Context(), reqID))
		got, hit, err := p.GetHit(parent, CacheContext{NeedCacheRefresh: true, RefreshOffset: time.Minute}, key,
			SingleGetterFunc(func(context.Context, string) (string, bool, error) {
				return "", false, errors.New("upstream refresh failed")
			}))
		cancel()
		if err != nil || !hit || got != "stale" {
			t.Fatalf("GetHit got=%q hit=%v err=%v", got, hit, err)
		}

		entries := waitForObservedMessage(t, observed, "cacheproxy refresh getResource failed", 1)
		fields := assertEntryFields(t, entries[0], zap.ErrorLevel, key, reqID)
		if !strings.Contains(fmt.Sprint(fields["error"]), "upstream refresh failed") {
			t.Fatalf("unexpected error field: %v", fields["error"])
		}
	})

	t.Run("refresh setData failed", func(t *testing.T) {
		const (
			key   = "k-refresh-set-err"
			reqID = "req-refresh-set-err"
		)
		hc := &hookCache{memCache: newMemCache(), setErr: errors.New("redis refresh write failed")}
		p, observed := setupExpired(hc, key)

		parent, cancel := context.WithCancel(logger.WithRequestID(t.Context(), reqID))
		got, hit, err := p.GetHit(parent, CacheContext{NeedCacheRefresh: true, RefreshOffset: time.Minute}, key,
			SingleGetterFunc(func(context.Context, string) (string, bool, error) {
				return "fresh", false, nil
			}))
		cancel()
		if err != nil || !hit || got != "stale" {
			t.Fatalf("GetHit got=%q hit=%v err=%v", got, hit, err)
		}

		entries := waitForObservedMessage(t, observed, "cacheproxy refresh setData failed", 1)
		fields := assertEntryFields(t, entries[0], zap.ErrorLevel, key, reqID)
		if !strings.Contains(fmt.Sprint(fields["error"]), "redis refresh write failed") {
			t.Fatalf("unexpected error field: %v", fields["error"])
		}
	})

	t.Run("refresh panic", func(t *testing.T) {
		const (
			key   = "k-refresh-panic"
			reqID = "req-refresh-panic"
		)
		hc := &hookCache{memCache: newMemCache(), setPanic: "boom-refresh-panic"}
		p, observed := setupExpired(hc, key)

		parent, cancel := context.WithCancel(logger.WithRequestID(t.Context(), reqID))
		got, hit, err := p.GetHit(parent, CacheContext{NeedCacheRefresh: true, RefreshOffset: time.Minute}, key,
			SingleGetterFunc(func(context.Context, string) (string, bool, error) {
				return "fresh", false, nil
			}))
		cancel()
		if err != nil || !hit || got != "stale" {
			t.Fatalf("GetHit got=%q hit=%v err=%v", got, hit, err)
		}

		entries := waitForObservedMessage(t, observed, "cacheproxy refresh panic", 1)
		fields := assertEntryFields(t, entries[0], zap.ErrorLevel, key, reqID)
		if fields["panic"] != "boom-refresh-panic" {
			t.Fatalf("panic field = %#v, want boom-refresh-panic", fields["panic"])
		}
		if stack, _ := fields["stack"].(string); strings.TrimSpace(stack) == "" {
			t.Fatalf("expected non-empty stack field, got %v", fields)
		}

		// panic 后 endRefresh 仍应释放刷新锁。
		deadline := time.Now().Add(2 * time.Second)
		for !p.tryStartRefresh(key) {
			if time.Now().After(deadline) {
				t.Fatal("endRefresh did not release refreshing lock after panic")
			}
			time.Sleep(time.Millisecond)
		}
		p.endRefresh(key)
	})
}

func TestCacheProxy_GetterPanicEmitsRequestID(t *testing.T) {
	const (
		key   = "k-getter-panic"
		reqID = "req-getter-panic"
	)
	p, observed := newObservedProxy(newMemCache(), zap.WarnLevel)

	ctx := logger.WithRequestID(t.Context(), reqID)
	_, _, err := p.GetHit(ctx, CacheContext{}, key, SingleGetterFunc(
		func(context.Context, string) (string, bool, error) {
			panic("boom-getter")
		}))
	if err == nil || !strings.Contains(err.Error(), "getter panic") || !strings.Contains(err.Error(), "boom-getter") {
		t.Fatalf("unexpected err: %v", err)
	}

	entries := waitForObservedMessage(t, observed, "cacheproxy getter panic recovered", 1)
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	fields := assertEntryFields(t, entries[0], zap.ErrorLevel, key, reqID)
	if fields["panic"] != "boom-getter" {
		t.Fatalf("panic field = %#v, want boom-getter", fields["panic"])
	}
	if stack, _ := fields["stack"].(string); strings.TrimSpace(stack) == "" {
		t.Fatalf("expected non-empty stack field, got %v", fields)
	}
}

func TestCacheProxy_SingleflightLeaderRequestIDAndWaiterError(t *testing.T) {
	const (
		leaderReqID = "req-sf-leader"
		waiterReqID = "req-sf-waiter"
	)

	runConcurrentFlight := func(t *testing.T, key string, action func(flightCtx context.Context, p *CacheProxy) (string, bool, error)) (leaderErr, waiterErr error, observed *observer.ObservedLogs, getterCalls int32) {
		t.Helper()
		mc := newMemCache()
		p, observed := newObservedProxy(mc, zap.WarnLevel)
		var calls atomic.Int32

		synctest.Test(t, func(t *testing.T) {
			leaderCtx := logger.WithRequestID(t.Context(), leaderReqID)
			waiterCtx := logger.WithRequestID(t.Context(), waiterReqID)
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseGetter := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(releaseGetter)

			getter := SingleGetterFunc(func(flightCtx context.Context, _ string) (string, bool, error) {
				calls.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
				return action(flightCtx, p)
			})

			leaderErrCh := make(chan error, 1)
			go func() {
				_, _, err := p.GetHit(leaderCtx, CacheContext{}, key, getter)
				leaderErrCh <- err
			}()

			<-entered

			waiterErrCh := make(chan error, 1)
			go func() {
				_, _, err := p.GetHit(waiterCtx, CacheContext{}, key, getter)
				waiterErrCh <- err
			}()

			// 等 waiter 在 singleflight 上阻塞后再释放 leader。
			synctest.Wait()
			releaseGetter()

			leaderErr = <-leaderErrCh
			waiterErr = <-waiterErrCh
		})
		return leaderErr, waiterErr, observed, calls.Load()
	}

	t.Run("shared fetch error log carries leader request_id and waiter gets same error", func(t *testing.T) {
		const key = "k-sf-fetch-err"
		wantErr := errors.New("shared upstream failure")

		var seenFlightReqID atomic.Value
		leaderErr, waiterErr, observed, calls := runConcurrentFlight(t, key, func(flightCtx context.Context, p *CacheProxy) (string, bool, error) {
			seenFlightReqID.Store(logger.RequestID(flightCtx))
			p.logError(flightCtx, "shared fetch failed", zap.String("key", key), zap.Error(wantErr))
			return "", false, wantErr
		})

		if calls != 1 {
			t.Fatalf("getter calls = %d, want 1 (singleflight must deduplicate)", calls)
		}
		if got, _ := seenFlightReqID.Load().(string); got != leaderReqID {
			t.Fatalf("flightCtx request_id = %q, want leader %q", got, leaderReqID)
		}
		if !errors.Is(leaderErr, wantErr) || !errors.Is(waiterErr, wantErr) || leaderErr.Error() != waiterErr.Error() {
			t.Fatalf("leaderErr=%v waiterErr=%v, want same %v", leaderErr, waiterErr, wantErr)
		}

		entries := observed.FilterMessage("shared fetch failed").All()
		if len(entries) != 1 {
			t.Fatalf("shared fetch log entries = %d, want 1", len(entries))
		}
		assertEntryFields(t, entries[0], zap.ErrorLevel, key, leaderReqID)
	})

	t.Run("shared getter panic log carries leader request_id and waiter gets same error", func(t *testing.T) {
		const key = "k-sf-panic"

		leaderErr, waiterErr, observed, calls := runConcurrentFlight(t, key, func(context.Context, *CacheProxy) (string, bool, error) {
			panic("shared-getter-boom")
		})

		if calls != 1 {
			t.Fatalf("getter calls = %d, want 1 (singleflight must deduplicate)", calls)
		}
		if leaderErr == nil || waiterErr == nil {
			t.Fatalf("expected non-nil errors, leaderErr=%v waiterErr=%v", leaderErr, waiterErr)
		}
		if !strings.Contains(leaderErr.Error(), "getter panic") || !strings.Contains(leaderErr.Error(), "shared-getter-boom") {
			t.Fatalf("unexpected leaderErr: %v", leaderErr)
		}
		if leaderErr.Error() != waiterErr.Error() {
			t.Fatalf("waiter received different error: leader=%v waiter=%v", leaderErr, waiterErr)
		}

		entries := observed.FilterMessage("cacheproxy getter panic recovered").All()
		if len(entries) != 1 {
			t.Fatalf("panic recovery log entries = %d, want 1", len(entries))
		}
		fields := assertEntryFields(t, entries[0], zap.ErrorLevel, key, leaderReqID)
		if fields["panic"] != "shared-getter-boom" {
			t.Fatalf("panic field = %#v, want shared-getter-boom", fields["panic"])
		}
		if stack, _ := fields["stack"].(string); strings.TrimSpace(stack) == "" {
			t.Fatalf("expected non-empty stack field, got %v", fields)
		}
	})
}
