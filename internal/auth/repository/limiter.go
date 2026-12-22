package repository

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// LoginLimiter counts failed logins in Redis under {prefix}{key}: by default
// rl:login:{ip}:{username}. After Max failures the key is held for Lockout;
// Reset clears it.
type LoginLimiter struct {
	rdb     redis.Cmdable
	prefix  string
	Max     int
	Lockout time.Duration
}

func NewLoginLimiter(rdb redis.Cmdable, maxFail int, lockout time.Duration) *LoginLimiter {
	return &LoginLimiter{rdb: rdb, prefix: "rl:login:", Max: maxFail, Lockout: lockout}
}

// NewIPLoginLimiter counts failures per client IP over every username
// (rl:login-ip:{ip}), so one address cannot spray guesses across accounts.
func NewIPLoginLimiter(rdb redis.Cmdable, maxFail int, window time.Duration) *LoginLimiter {
	return &LoginLimiter{rdb: rdb, prefix: "rl:login-ip:", Max: maxFail, Lockout: window}
}

func (l *LoginLimiter) rlKey(k string) string { return l.prefix + k }

func (l *LoginLimiter) Locked(ctx context.Context, key string) (bool, time.Duration, error) {
	n, err := l.rdb.Get(ctx, l.rlKey(key)).Int()
	if errors.Is(err, redis.Nil) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	if n < l.Max {
		return false, 0, nil
	}
	ttl, err := l.rdb.TTL(ctx, l.rlKey(key)).Result()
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
	return failScript.Run(ctx, l.rdb, []string{l.rlKey(key)}, l.Max, l.Lockout.Milliseconds()).Err()
}

func (l *LoginLimiter) Reset(ctx context.Context, key string) error {
	return l.rdb.Del(ctx, l.rlKey(key)).Err()
}
