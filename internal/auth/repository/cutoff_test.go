package repository

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestSessionCutoffs(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	c := NewSessionCutoffs(rdb, 15*time.Minute)
	ctx := context.Background()

	if _, ok, err := c.Get(ctx, "u1"); ok || err != nil {
		t.Fatalf("empty: ok=%v err=%v", ok, err)
	}
	at := time.Unix(1_800_000_000, 0)
	if err := c.Set(ctx, "u1", at); err != nil {
		t.Fatal(err)
	}
	got, ok, err := c.Get(ctx, "u1")
	if err != nil || !ok || !got.Equal(at) {
		t.Fatalf("got %v ok=%v err=%v", got, ok, err)
	}
	if ttl := mr.TTL("auth:cutoff:u1"); ttl != 16*time.Minute {
		t.Fatalf("ttl = %v", ttl)
	}
	mr.FastForward(17 * time.Minute)
	if _, ok, _ := c.Get(ctx, "u1"); ok {
		t.Fatal("cutoff should expire after the access TTL")
	}
}

func TestIPLoginLimiterKey(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	l := NewIPLoginLimiter(rdb, 2, time.Minute)
	ctx := context.Background()
	_ = l.Fail(ctx, "10.0.0.5")
	if !mr.Exists("rl:login-ip:10.0.0.5") {
		t.Fatal("unexpected key name")
	}
	_ = l.Fail(ctx, "10.0.0.5")
	if locked, _, _ := l.Locked(ctx, "10.0.0.5"); !locked {
		t.Fatal("want locked after 2 failures")
	}
}
