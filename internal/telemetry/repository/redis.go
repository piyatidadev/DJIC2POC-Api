// Package repository stores telemetry: the latest status per device and the
// WebSocket tickets in Redis, flights and track points in PostgreSQL.
package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/usecase"
)

// Latest keeps latest:{sn} (JSON, expires) and the sorted set
// telemetry:seen (sn → last write in unix ms) used to list them.
type Latest struct{ rdb redis.Cmdable }

func NewLatest(rdb redis.Cmdable) *Latest { return &Latest{rdb: rdb} }

var _ usecase.Latest = (*Latest)(nil)

const seenKey = "telemetry:seen"

func latestKey(sn string) string { return "latest:" + sn }

func (r *Latest) Set(ctx context.Context, l domain.Live, ttl time.Duration) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	_, err = r.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, latestKey(l.SN), b, ttl)
		p.ZAdd(ctx, seenKey, redis.Z{Score: float64(l.TS.UnixMilli()), Member: l.SN})
		return nil
	})
	return err
}

func (r *Latest) Snapshot(ctx context.Context, since time.Time) ([]domain.Live, error) {
	// Members not written since `since` have expired latest keys anyway.
	if err := r.rdb.ZRemRangeByScore(ctx, seenKey, "-inf", "("+strconv.FormatInt(since.UnixMilli(), 10)).Err(); err != nil {
		return nil, err
	}
	sns, err := r.rdb.ZRange(ctx, seenKey, 0, -1).Result()
	if err != nil || len(sns) == 0 {
		return nil, err
	}
	keys := make([]string, len(sns))
	for i, sn := range sns {
		keys[i] = latestKey(sn)
	}
	vals, err := r.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	out := make([]domain.Live, 0, len(vals))
	for _, v := range vals {
		s, ok := v.(string)
		if !ok {
			continue
		}
		var l domain.Live
		if json.Unmarshal([]byte(s), &l) == nil {
			out = append(out, l)
		}
	}
	return out, nil
}

// Tickets are one-time WebSocket tickets: ws:ticket:{sha256(ticket)} holds
// the user behind it for a few seconds. A browser cannot send an
// Authorization header when opening a WebSocket, and the access token must
// not travel in a URL, so the page first trades its token for a ticket.
type Tickets struct {
	rdb redis.Cmdable
	ttl time.Duration
}

func NewTickets(rdb redis.Cmdable, ttl time.Duration) *Tickets { return &Tickets{rdb: rdb, ttl: ttl} }

func ticketKey(ticket string) string {
	h := sha256.Sum256([]byte(ticket))
	return "ws:ticket:" + hex.EncodeToString(h[:])
}

type ticketValue struct {
	UserID   string          `json:"u"`
	Username string          `json:"n"`
	Role     authdomain.Role `json:"r"`
	IssuedAt int64           `json:"i"`
}

func (t *Tickets) TTL() time.Duration { return t.ttl }

func (t *Tickets) Put(ctx context.Context, ticket string, p authdomain.Principal) error {
	b, _ := json.Marshal(ticketValue{UserID: p.UserID, Username: p.Username, Role: p.Role, IssuedAt: p.IssuedAt.Unix()})
	return t.rdb.Set(ctx, ticketKey(ticket), b, t.ttl).Err()
}

// Take returns the ticket's user and deletes the ticket.
func (t *Tickets) Take(ctx context.Context, ticket string) (authdomain.Principal, error) {
	if ticket == "" || len(ticket) > 128 {
		return authdomain.Principal{}, domain.ErrTicket
	}
	v, err := t.rdb.GetDel(ctx, ticketKey(ticket)).Result()
	if errors.Is(err, redis.Nil) {
		return authdomain.Principal{}, domain.ErrTicket
	}
	if err != nil {
		return authdomain.Principal{}, err
	}
	var tv ticketValue
	if err := json.Unmarshal([]byte(v), &tv); err != nil {
		return authdomain.Principal{}, domain.ErrTicket
	}
	return authdomain.Principal{UserID: tv.UserID, Username: tv.Username, Role: tv.Role, IssuedAt: time.Unix(tv.IssuedAt, 0)}, nil
}
