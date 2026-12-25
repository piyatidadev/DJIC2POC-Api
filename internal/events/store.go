package events

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

var ErrNotFound = apperr.New(apperr.NotFound, "alert_not_found", "ไม่พบแจ้งเตือนนี้")

// Filter selects rows for the alerts screen.
type Filter struct {
	Level   *int  // nil = any
	Unacked bool  // only rows nobody acknowledged yet
	After   int64 // keyset: rows older than this id; 0 = from the newest
	Limit   int
}

// Alert is one hms_event row as the console shows it.
type Alert struct {
	ID      int64      `json:"id"`
	TS      time.Time  `json:"ts"`
	SN      string     `json:"sn"`
	Level   int        `json:"level"`
	Code    string     `json:"code"`
	Message string     `json:"message"`
	AckBy   *string    `json:"ack_by"` // username
	AckAt   *time.Time `json:"ack_at"`
}

type Store struct {
	pool        *pgxpool.Pool
	workspaceID string
}

func NewStore(pool *pgxpool.Pool, workspaceID string) *Store {
	return &Store{pool: pool, workspaceID: workspaceID}
}

func (s *Store) Insert(ctx context.Context, e Event) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO hms_event (sn, level, code, module, message, ts) VALUES ($1, $2, $3, $4, $5, $6)`,
		e.SN, e.Level, e.Code, e.Module, e.Message, e.TS)
	return err
}

// List returns alerts newest first.
func (s *Store) List(ctx context.Context, f Filter) ([]Alert, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT h.id, h.ts, h.sn, h.level, h.code, h.message, u.username, h.ack_at
		FROM hms_event h JOIN device d ON d.sn = h.sn LEFT JOIN users u ON u.id = h.ack_by
		WHERE d.workspace_id = $1
		  AND ($2::int IS NULL OR h.level = $2)
		  AND ($3::bigint = 0 OR (h.ts, h.id) < (SELECT c.ts, c.id FROM hms_event c WHERE c.id = $3))
		  AND (NOT $5::bool OR h.ack_at IS NULL)
		ORDER BY h.ts DESC, h.id DESC LIMIT $4`,
		s.workspaceID, f.Level, f.After, f.Limit, f.Unacked)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Alert])
}

// Ack marks an alert as seen by userID. The first one counts: for a row
// already acknowledged it changes nothing and first is false.
func (s *Store) Ack(ctx context.Context, id int64, userID string) (sn string, first bool, err error) {
	err = s.pool.QueryRow(ctx, `
		UPDATE hms_event h SET ack_by = $2::uuid, ack_at = now() FROM device d
		WHERE h.id = $1 AND h.ack_at IS NULL AND d.sn = h.sn AND d.workspace_id = $3 RETURNING h.sn`,
		id, userID, s.workspaceID).Scan(&sn)
	if err == nil {
		return sn, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	err = s.pool.QueryRow(ctx, `SELECT h.sn FROM hms_event h JOIN device d ON d.sn = h.sn
		WHERE h.id = $1 AND d.workspace_id = $2`, id, s.workspaceID).Scan(&sn)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, ErrNotFound
	}
	return sn, false, err
}

// AckAll marks every waiting alert up to id upTo as seen by userID, of one
// level or (nil) any, and returns how many. Newer ones, which the user has not
// seen yet, keep waiting.
func (s *Store) AckAll(ctx context.Context, upTo int64, level *int, userID string) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE hms_event h SET ack_by = $2::uuid, ack_at = now() FROM device d
		WHERE h.id <= $1 AND h.ack_at IS NULL AND d.sn = h.sn AND d.workspace_id = $3
		  AND ($4::int IS NULL OR h.level = $4)`,
		upTo, userID, s.workspaceID, level)
	return tag.RowsAffected(), err
}
