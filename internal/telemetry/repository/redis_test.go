package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

func TestLatest(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	r := NewLatest(rdb)
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	lat := 13.7
	if err := r.Set(ctx, domain.Live{SN: "OLD0000001", TS: now.Add(-2 * time.Minute)}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := r.Set(ctx, domain.Live{SN: "NEW0000001", TS: now, Lat: &lat, Online: true}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if ttl := mr.TTL("latest:NEW0000001"); ttl != time.Minute {
		t.Fatalf("ttl %v", ttl)
	}
	got, err := r.Snapshot(ctx, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SN != "NEW0000001" || *got[0].Lat != 13.7 {
		t.Fatalf("snapshot %+v", got)
	}
	if n, _ := rdb.ZCard(ctx, seenKey).Result(); n != 1 {
		t.Fatalf("old member not pruned: %d", n)
	}
	// Expired value but still in the set: skipped.
	mr.FastForward(2 * time.Minute)
	got, err = r.Snapshot(ctx, now.Add(-time.Minute))
	if err != nil || len(got) != 0 {
		t.Fatalf("after expiry %+v %v", got, err)
	}
}

func TestTicketsSingleUse(t *testing.T) {
	mr := miniredis.RunT(t)
	tk := NewTickets(redis.NewClient(&redis.Options{Addr: mr.Addr()}), 30*time.Second)
	ctx := context.Background()
	p := authdomain.Principal{UserID: "u1", Username: "op", Role: authdomain.RoleOperator, IssuedAt: time.Unix(1_800_000_000, 0)}
	if err := tk.Put(ctx, "abc", p); err != nil {
		t.Fatal(err)
	}
	if len(mr.Keys()) != 1 || mr.Keys()[0] == "ws:ticket:abc" {
		t.Fatalf("ticket stored in clear: %v", mr.Keys())
	}
	got, err := tk.Take(ctx, "abc")
	if err != nil || got.UserID != "u1" || got.Role != authdomain.RoleOperator || !got.IssuedAt.Equal(p.IssuedAt) {
		t.Fatalf("take %+v %v", got, err)
	}
	if _, err := tk.Take(ctx, "abc"); !errors.Is(err, domain.ErrTicket) {
		t.Fatalf("reuse: %v", err)
	}
	if _, err := tk.Take(ctx, ""); !errors.Is(err, domain.ErrTicket) {
		t.Fatalf("empty: %v", err)
	}
}
