package repository

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestLoginLimiter(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	l := NewLoginLimiter(rdb, 3, 15*time.Minute)
	ctx := context.Background()
	key := "10.0.0.5:viewer.demo"

	for i := 0; i < 2; i++ {
		if err := l.Fail(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	if locked, _, _ := l.Locked(ctx, key); locked {
		t.Fatal("locked too early")
	}
	_ = l.Fail(ctx, key)
	locked, ttl, err := l.Locked(ctx, key)
	if err != nil || !locked || ttl <= 14*time.Minute {
		t.Fatalf("locked=%v ttl=%v err=%v", locked, ttl, err)
	}
	if !mr.Exists("rl:login:" + key) {
		t.Fatal("unexpected key name")
	}

	mr.FastForward(15*time.Minute + time.Second)
	if locked, _, _ := l.Locked(ctx, key); locked {
		t.Fatal("lock should expire")
	}

	_ = l.Fail(ctx, key)
	_ = l.Reset(ctx, key)
	if mr.Exists("rl:login:" + key) {
		t.Fatal("reset should delete the key")
	}
}
