package repository

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// SessionCutoffs stores, per user, the time before which access tokens are no
// longer accepted (auth:cutoff:{user_id} = unix seconds). Set on disable, role
// or password change. The key only needs to outlive the access tokens issued
// before it, so it expires after the access TTL.
type SessionCutoffs struct {
	rdb redis.Cmdable
	ttl time.Duration
}

func NewSessionCutoffs(rdb redis.Cmdable, accessTTL time.Duration) *SessionCutoffs {
	return &SessionCutoffs{rdb: rdb, ttl: accessTTL + time.Minute}
}

func cutoffKey(userID string) string { return "auth:cutoff:" + userID }

func (c *SessionCutoffs) Set(ctx context.Context, userID string, at time.Time) error {
	return c.rdb.Set(ctx, cutoffKey(userID), at.Unix(), c.ttl).Err()
}

func (c *SessionCutoffs) Get(ctx context.Context, userID string) (time.Time, bool, error) {
	v, err := c.rdb.Get(ctx, cutoffKey(userID)).Result()
	if errors.Is(err, redis.Nil) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	sec, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, false, err
	}
	return time.Unix(sec, 0), true, nil
}
