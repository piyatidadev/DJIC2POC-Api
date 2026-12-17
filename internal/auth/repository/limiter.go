package repository

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// LoginLimiter counts failed logins in Redis under rl:login:{ip}:{username}.
// After Max failures the key is held for Lockout; any success clears it.
type LoginLimiter struct {
	rdb     redis.Cmdable
	Max     int
	Lockout time.Duration
}

func NewLoginLimiter(rdb redis.Cmdable, maxFail int, lockout time.Duration) *LoginLimiter {
	return &LoginLimiter{rdb: rdb, Max: maxFail, Lockout: lockout}
}

func rlKey(k string) string { return "rl:login:" + k }

func (l *LoginLimiter) Locked(ctx context.Context, key string) (bool, time.Duration, error) {
	n, err := l.rdb.Get(ctx, rlKey(key)).Int()
	if errors.Is(err, redis.Nil) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	if n < l.Max {
		return false, 0, nil
	}
	ttl, err := l.rdb.TTL(ctx, rlKey(key)).Result()
	if err != nil {
		return false, 0, err
	}
	if ttl < 0 {
		ttl = l.Lockout
	}
	return true, ttl, nil
}

// failScript increments the counter; the first failure opens a window of
// Lockout, and reaching Max restarts the expiry so the lock lasts a full
// Lockout from the last attempt.
var failScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 or n >= tonumber(ARGV[1]) then
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return n`)

func (l *LoginLimiter) Fail(ctx context.Context, key string) error {
	return failScript.Run(ctx, l.rdb, []string{rlKey(key)}, l.Max, l.Lockout.Milliseconds()).Err()
}

func (l *LoginLimiter) Reset(ctx context.Context, key string) error {
	return l.rdb.Del(ctx, rlKey(key)).Err()
}
