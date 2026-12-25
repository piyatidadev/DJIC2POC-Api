package control

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	pool        *pgxpool.Pool
	workspaceID string
}

func NewStore(pool *pgxpool.Pool, workspaceID string) *Store {
	return &Store{pool: pool, workspaceID: workspaceID}
}

func (s *Store) Create(ctx context.Context, x Session) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO control_session (id, aircraft_sn, rc_sn, user_id, state, started_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, x.ID, x.AircraftSN, x.RCSN, x.UserID, x.State, x.StartedAt)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.ConstraintName == "control_session_open_key" {
		return ErrHeld
	}
	return err
}

func (s *Store) Authorize(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE control_session SET state = 'authorized', authorized_at = now()
		WHERE id = $1 AND state = 'requested'`, id)
	return err
}

func (s *Store) End(ctx context.Context, id, reason string) error {
	_, err := s.pool.Exec(ctx, `UPDATE control_session SET state = 'ended', ended_at = now(), end_reason = $2
		WHERE id = $1 AND state <> 'ended'`, id, reason)
	return err
}

// Open lists the sessions that have not ended.
func (s *Store) Open(ctx context.Context) ([]Session, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id::text, c.aircraft_sn, c.rc_sn, c.user_id::text, u.username, c.state, c.started_at
		FROM control_session c JOIN users u ON u.id = c.user_id JOIN device d ON d.sn = c.aircraft_sn
		WHERE c.state <> 'ended' AND d.workspace_id = $1`, s.workspaceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Session])
}

func (s *Store) Allowed(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM control_session c JOIN users u ON u.id = c.user_id
		JOIN device a ON a.sn = c.aircraft_sn JOIN device g ON g.sn = c.rc_sn
		WHERE c.id = $1 AND NOT u.disabled AND u.role IN ('operator', 'admin')
		  AND a.status = 'active' AND a.capability = 'fly' AND g.status = 'active')`, id).Scan(&ok)
	return ok, err
}

func (s *Store) LogSent(ctx context.Context, c Sent) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO command_log (session_id, gateway_sn, tid, bid, method, payload, user_id)
		VALUES (NULLIF($1, '')::uuid, $2, $3, $4, $5, $6, NULLIF($7, '')::uuid)`,
		c.SessionID, c.GatewaySN, c.TID, c.BID, c.Method, c.Payload, c.UserID)
	return err
}

// LogReply also corrects a row that already counts as timed out. Replies to
// other modules' commands match no row.
func (s *Store) LogReply(ctx context.Context, tid, gatewaySN string, result int, reply json.RawMessage) error {
	_, err := s.pool.Exec(ctx, `UPDATE command_log
		SET status = CASE WHEN $3::int = 0 THEN 'ok' ELSE 'failed' END, result = $3, reply = $4, replied_at = now()
		WHERE tid = $1 AND gateway_sn = $2 AND status IN ('sent', 'timeout')`, tid, gatewaySN, result, reply)
	return err
}

func (s *Store) LogTimeout(ctx context.Context, tid string) error {
	_, err := s.pool.Exec(ctx, `UPDATE command_log SET status = 'timeout' WHERE tid = $1 AND status = 'sent'`, tid)
	return err
}

// ExpireSent marks commands whose answer was lost in a restart. Run it at start.
func (s *Store) ExpireSent(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `UPDATE command_log SET status = 'timeout' WHERE status = 'sent'`)
	return err
}
