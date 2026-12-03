// Package distlock provides time-limited Redis locks.
package distlock

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrLockNotHold indicates that the lock has expired or belongs to another token.
var ErrLockNotHold = errors.New("lock not hold")

const unlockScript = `
if redis.call('get', KEYS[1]) == ARGV[1] then
  return redis.call('del', KEYS[1])
end
return 0`

// RedisLock stores time-limited locks in Redis.
type RedisLock struct {
	client *redis.Client
}

// New uses a caller-owned Redis client.
func New(client *redis.Client) *RedisLock {
	return &RedisLock{client: client}
}

// Lock attempts to acquire key using a token unique to this attempt.
// TTL must be at least one millisecond. Redis may have acquired the lock even
// if the response was lost and Lock returns a transport error.
func (l *RedisLock) Lock(ctx context.Context, key, token string, ttl time.Duration) (bool, error) {
	if ttl < time.Millisecond {
		return false, errors.New("distlock: TTL must be at least 1ms")
	}
	return l.client.SetNX(ctx, key, token, ttl).Result()
}

// UnLock releases key only if its current token matches token.
func (l *RedisLock) UnLock(ctx context.Context, key, token string) error {
	result, err := l.client.Eval(ctx, unlockScript, []string{key}, token).Int64()
	if err != nil {
		return err
	}
	if result == 0 {
		return ErrLockNotHold
	}
	return nil
}
