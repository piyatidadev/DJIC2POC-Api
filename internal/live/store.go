package live

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

var ErrBusy = apperr.New(apperr.Conflict, "live_busy", "มีคนกำลังเปิดภาพของโดรนลำนี้อยู่")

type Store struct {
	pool        *pgxpool.Pool
	workspaceID string
}

func NewStore(pool *pgxpool.Pool, workspaceID string) *Store {
	return &Store{pool: pool, workspaceID: workspaceID}
}

// Active lists starting and live streams, oldest first. Like every read here
// it leaves out aircraft that are no longer approved.
func (s *Store) Active(ctx context.Context) ([]Stream, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT l.id::text, l.aircraft_sn, l.video_id, l.quality, l.status, u.username, l.started_at
		FROM live_stream l JOIN device d ON d.sn = l.aircraft_sn JOIN users u ON u.id = l.started_by
		WHERE l.status IN ('starting', 'live') AND d.workspace_id = $1 AND d.status = 'active'
		ORDER BY l.started_at, l.id`, s.workspaceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Stream])
}

func (s *Store) Create(ctx context.Context, st Stream, userID string, keyHash []byte) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO live_stream (id, aircraft_sn, video_id, url_type, quality, stream_key_hash, status, started_by, started_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		st.ID, st.AircraftSN, st.VideoID, urlTypeRTMP, st.Quality, keyHash, st.Status, userID, st.StartedAt)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.ConstraintName == "live_stream_active_key" {
		return ErrBusy
	}
	return err
}

// SetStatus ends a stream (stopped or failed).
func (s *Store) SetStatus(ctx context.Context, id, status string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE live_stream SET status = $2, ended_at = greatest(now(), started_at)
		WHERE id = $1 AND status IN ('starting', 'live')`, id, status)
	return err
}

// Publish marks a stream live when the key belongs to it and it is still open.
func (s *Store) Publish(ctx context.Context, id string, keyHash []byte) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE live_stream l SET status = 'live' FROM device d
		WHERE l.id = $1 AND l.stream_key_hash = $2 AND l.status IN ('starting', 'live')
		  AND d.sn = l.aircraft_sn AND d.workspace_id = $3 AND d.status = 'active'`, id, keyHash, s.workspaceID)
	return tag.RowsAffected() == 1, err
}

// Unpublish puts a stream nobody stopped back to starting: Pilot 2 pushes
// again with the same key after a link drop.
func (s *Store) Unpublish(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE live_stream SET status = 'starting' WHERE id = $1 AND status = 'live'`, id)
	return err
}

func (s *Store) Watchable(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM live_stream l JOIN device d ON d.sn = l.aircraft_sn
		WHERE l.id = $1 AND l.status = 'live' AND d.workspace_id = $2 AND d.status = 'active')`,
		id, s.workspaceID).Scan(&ok)
	return ok, err
}

const (
	capacityKey = "live:capacity" // hash: controller SN → live_capacity JSON
	lensKey     = "live:lens"     // hash: video_id → lens in use
)

type RedisCapacities struct{ rdb *redis.Client }

func NewRedisCapacities(rdb *redis.Client) *RedisCapacities { return &RedisCapacities{rdb: rdb} }

func (c *RedisCapacities) Set(ctx context.Context, gatewaySN string, raw []byte) error {
	return c.rdb.HSet(ctx, capacityKey, gatewaySN, raw).Err()
}

func (c *RedisCapacities) Get(ctx context.Context, gatewaySN string) ([]byte, error) {
	b, err := c.rdb.HGet(ctx, capacityKey, gatewaySN).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return b, err
}

func (c *RedisCapacities) All(ctx context.Context) ([][]byte, error) {
	vals, err := c.rdb.HVals(ctx, capacityKey).Result()
	out := make([][]byte, len(vals))
	for i, v := range vals {
		out[i] = []byte(v)
	}
	return out, err
}

func (c *RedisCapacities) SetLens(ctx context.Context, videoID, lens string) error {
	if lens == "" {
		return c.rdb.HDel(ctx, lensKey, videoID).Err()
	}
	return c.rdb.HSet(ctx, lensKey, videoID, lens).Err()
}

func (c *RedisCapacities) Lenses(ctx context.Context) (map[string]string, error) {
	return c.rdb.HGetAll(ctx, lensKey).Result()
}
