package distlock

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestAcceptanceIndependentClientsContendReleaseExpireAndPreserveOwner(t *testing.T) {
	mr := miniredis.RunT(t)
	firstClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	secondClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = firstClient.Close() })
	t.Cleanup(func() { _ = secondClient.Close() })
	first := New(firstClient)
	second := New(secondClient)
	const key = "qa:lock:contend"

	ok, err := first.Lock(t.Context(), key, "owner-a", 3*time.Second)
	if err != nil || !ok {
		t.Fatalf("first Lock() = %t, %v", ok, err)
	}
	ok, err = second.Lock(t.Context(), key, "owner-b", 30*time.Second)
	if err != nil || ok {
		t.Fatalf("contended Lock() = %t, %v; want false, nil", ok, err)
	}
	if ttl := mr.TTL(key); ttl != 3*time.Second {
		t.Fatalf("contended Lock refreshed TTL to %s", ttl)
	}

	if err := second.UnLock(t.Context(), key, "owner-b"); !errors.Is(err, ErrLockNotHold) {
		t.Fatalf("foreign UnLock() = %v", err)
	}
	if got := firstClient.Get(t.Context(), key).Val(); got != "owner-a" {
		t.Fatalf("foreign UnLock changed value to %q", got)
	}
	if err := first.UnLock(t.Context(), key, "owner-a"); err != nil {
		t.Fatalf("owner UnLock() = %v", err)
	}

	ok, err = second.Lock(t.Context(), key, "owner-b", time.Second)
	if err != nil || !ok {
		t.Fatalf("Lock after release = %t, %v", ok, err)
	}
	mr.FastForward(time.Second)
	ok, err = first.Lock(t.Context(), key, "owner-c", time.Minute)
	if err != nil || !ok {
		t.Fatalf("Lock after TTL = %t, %v", ok, err)
	}
	if err := second.UnLock(t.Context(), key, "owner-b"); !errors.Is(err, ErrLockNotHold) {
		t.Fatalf("expired owner UnLock() = %v", err)
	}
	if got := firstClient.Get(t.Context(), key).Val(); got != "owner-c" {
		t.Fatalf("expired owner deleted new lock, value = %q", got)
	}
}

func TestAcceptanceLockPreservesDeadlineError(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	ok, err := New(client).Lock(ctx, "qa:lock:deadline", "owner", time.Minute)
	if ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Lock() = %t, %v; deadline must remain an error", ok, err)
	}
}

func TestAcceptanceConnectedButUnresponsiveRedisHonorsDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			accepted <- conn
		}
	}()
	client := redis.NewClient(&redis.Options{
		Addr:                  listener.Addr().String(),
		ContextTimeoutEnabled: true,
		DialTimeout:           time.Second,
		ReadTimeout:           3 * time.Second,
		WriteTimeout:          3 * time.Second,
		MaxRetries:            -1,
	})
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	ok, err := New(client).Lock(ctx, "qa:lock:unresponsive", "owner", time.Minute)
	if ok || err == nil {
		t.Fatalf("Lock() = %t, %v; want timeout error", ok, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("unresponsive Lock took %s", elapsed)
	}
	select {
	case conn := <-accepted:
		_ = conn.Close()
	case <-time.After(time.Second):
		t.Fatal("fake Redis never accepted the connection")
	}
}

func TestLockMillisecondTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	lock := New(client)

	for _, ttl := range []time.Duration{-time.Millisecond, 0, time.Microsecond} {
		if got, err := lock.Lock(t.Context(), "invalid", "owner", ttl); got || err == nil || mr.Exists("invalid") {
			t.Fatalf("Lock with TTL %s = %t, %v; key exists: %t", ttl, got, err, mr.Exists("invalid"))
		}
	}
	for _, ttl := range []time.Duration{time.Millisecond, 500 * time.Millisecond, 1500 * time.Millisecond} {
		key := "valid:" + ttl.String()
		if got, err := lock.Lock(t.Context(), key, "owner", ttl); err != nil || !got {
			t.Fatalf("Lock with TTL %s = %t, %v", ttl, got, err)
		}
		if got := mr.TTL(key); got != ttl {
			t.Fatalf("stored TTL for %s = %s", ttl, got)
		}
		mr.FastForward(ttl)
		if got, err := lock.Lock(t.Context(), key, "next-owner", ttl); err != nil || !got {
			t.Fatalf("Lock after %s expired = %t, %v", ttl, got, err)
		}
	}
}
