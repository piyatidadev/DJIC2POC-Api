// Package repository implements the fleet module's storage on PostgreSQL
// (enrollment, device, gateway_link, pilot_session) and the MQTT user
// management on Mosquitto dynamic security.
package repository

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
)

// querier is what both *pgxpool.Pool and pgx.Tx offer.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Store implements usecase.Store.
type Store struct {
	pool *pgxpool.Pool
	q    querier
	inTx bool
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool, q: pool} }

var _ usecase.Store = (*Store)(nil)

func (s *Store) InTx(ctx context.Context, fn func(usecase.Store) error) error {
	if s.inTx {
		return fn(s)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(&Store{pool: s.pool, q: tx, inTx: true})
	})
}

func isUnique(err error, constraint string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505" && (constraint == "" || pe.ConstraintName == constraint)
}

// ---------- enrollment ----------

const enrollmentCols = `id::text, workspace_id::text, code_hash, auto_approve, created_by::text,
	created_at, expires_at, used_at, used_by_rc_sn`

func scanEnrollment(row pgx.Row) (domain.Enrollment, error) {
	var e domain.Enrollment
	err := row.Scan(&e.ID, &e.WorkspaceID, &e.CodeHash, &e.AutoApprove, &e.CreatedBy,
		&e.CreatedAt, &e.ExpiresAt, &e.UsedAt, &e.UsedByRCSN)
	return e, err
}

func (s *Store) CreateEnrollment(ctx context.Context, e domain.Enrollment) (domain.Enrollment, error) {
	out, err := scanEnrollment(s.q.QueryRow(ctx,
		`INSERT INTO enrollment (workspace_id, code_hash, auto_approve, created_by, created_at, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING `+enrollmentCols,
		e.WorkspaceID, e.CodeHash, e.AutoApprove, e.CreatedBy, e.CreatedAt, e.ExpiresAt))
	if isUnique(err, "enrollment_code_unused_key") {
		return domain.Enrollment{}, usecase.ErrCodeClash
	}
	return out, err
}

func (s *Store) ListEnrollments(ctx context.Context, workspaceID string, since time.Time) ([]domain.Enrollment, error) {
	rows, err := s.q.Query(ctx,
		`SELECT `+enrollmentCols+` FROM enrollment
		 WHERE workspace_id = $1 AND created_at >= $2 ORDER BY created_at DESC LIMIT 200`,
		workspaceID, since)
	if err != nil {
		return nil, err
	}
	return collect(rows, scanEnrollment)
}

func (s *Store) ExpireEnrollment(ctx context.Context, workspaceID, id string, at time.Time) (bool, error) {
	if !validUUID(id) {
		return false, nil
	}
	tag, err := s.q.Exec(ctx,
		`UPDATE enrollment SET expires_at = $3
		 WHERE id = $1 AND workspace_id = $2 AND used_at IS NULL AND expires_at > $3`,
		id, workspaceID, at)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (s *Store) ConsumeEnrollment(ctx context.Context, workspaceID string, codeHash []byte, rcSN string, at time.Time) (domain.Enrollment, error) {
	e, err := scanEnrollment(s.q.QueryRow(ctx,
		`UPDATE enrollment SET used_at = $4, used_by_rc_sn = $3
		 WHERE workspace_id = $1 AND code_hash = $2 AND used_at IS NULL AND expires_at > $4
		 RETURNING `+enrollmentCols,
		workspaceID, codeHash, rcSN, at))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Enrollment{}, domain.ErrCodeInvalid
	}
	return e, err
}

func (s *Store) LastEnrollmentForRC(ctx context.Context, rcSN string) (domain.Enrollment, error) {
	e, err := scanEnrollment(s.q.QueryRow(ctx,
		`SELECT `+enrollmentCols+` FROM enrollment
		 WHERE used_by_rc_sn = $1 ORDER BY used_at DESC LIMIT 1`, rcSN))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Enrollment{}, domain.ErrEnrollmentNotFound
	}
	return e, err
}

// ---------- device ----------

// deviceCols reads a device row d plus the SN at the other end of its open
// gateway_link.
const deviceCols = `d.sn, d.workspace_id::text, d.kind, d.domain, d.type, d.sub_type, d.model_name,
	d.callsign, d.status, d.capability, d.firmware, d.thing_version, d.last_seen_at,
	d.approved_by::text, d.approved_at, d.created_at, d.updated_at,
	(SELECT CASE WHEN g.rc_sn = d.sn THEN g.aircraft_sn ELSE g.rc_sn END
	   FROM gateway_link g
	  WHERE (g.rc_sn = d.sn OR g.aircraft_sn = d.sn) AND g.unlinked_at IS NULL
	  LIMIT 1)`

func scanDevice(row pgx.Row) (domain.Device, error) {
	var d domain.Device
	err := row.Scan(&d.SN, &d.WorkspaceID, &d.Kind, &d.Domain, &d.Type, &d.SubType, &d.ModelName,
		&d.Callsign, &d.Status, &d.Capability, &d.Firmware, &d.ThingVersion, &d.LastSeenAt,
		&d.ApprovedBy, &d.ApprovedAt, &d.CreatedAt, &d.UpdatedAt, &d.LinkedSN)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Device{}, domain.ErrDeviceNotFound
	}
	return d, err
}

func (s *Store) GetDevice(ctx context.Context, sn string, forUpdate bool) (domain.Device, error) {
	q := `SELECT ` + deviceCols + ` FROM device d WHERE d.sn = $1`
	if forUpdate && s.inTx {
		q += ` FOR UPDATE OF d`
	}
	return scanDevice(s.q.QueryRow(ctx, q, sn))
}

func (s *Store) ListDevices(ctx context.Context, f domain.DeviceFilter) ([]domain.Device, error) {
	var where []string
	var args []any
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.Replace(cond, "?", "$"+strconv.Itoa(len(args)), 1))
	}
	if f.WorkspaceID != "" {
		add("d.workspace_id = ?", f.WorkspaceID)
	}
	if f.Kind != "" {
		add("d.kind = ?", string(f.Kind))
	}
	if f.Status != "" {
		add("d.status = ?", string(f.Status))
	}
	q := `SELECT ` + deviceCols + ` FROM device d`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	// Pending first so the approval queue is on top, then by name.
	q += ` ORDER BY (d.status = 'pending') DESC, d.kind, coalesce(d.callsign, d.sn)`
	rows, err := s.q.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return collect(rows, scanDevice)
}

func (s *Store) InsertDevice(ctx context.Context, d domain.Device) (domain.Device, error) {
	_, err := s.q.Exec(ctx,
		`INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, model_name, callsign,
		                     status, capability, firmware, thing_version, last_seen_at, approved_by, approved_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		d.SN, d.WorkspaceID, d.Kind, d.Domain, d.Type, d.SubType, d.ModelName, d.Callsign,
		d.Status, d.Capability, d.Firmware, d.ThingVersion, d.LastSeenAt, d.ApprovedBy, d.ApprovedAt)
	if isUnique(err, "device_callsign_key") {
		return domain.Device{}, domain.ErrCallsignTaken
	}
	if err != nil {
		return domain.Device{}, err
	}
	return s.GetDevice(ctx, d.SN, false)
}

func (s *Store) UpdateDevice(ctx context.Context, d domain.Device) (domain.Device, error) {
	tag, err := s.q.Exec(ctx,
		`UPDATE device SET domain = $2, type = $3, sub_type = $4, model_name = $5, callsign = $6,
		        status = $7, capability = $8, firmware = $9, thing_version = $10, last_seen_at = $11,
		        approved_by = $12, approved_at = $13, updated_at = now()
		 WHERE sn = $1`,
		d.SN, d.Domain, d.Type, d.SubType, d.ModelName, d.Callsign,
		d.Status, d.Capability, d.Firmware, d.ThingVersion, d.LastSeenAt, d.ApprovedBy, d.ApprovedAt)
	if isUnique(err, "device_callsign_key") {
		return domain.Device{}, domain.ErrCallsignTaken
	}
	if err != nil {
		return domain.Device{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.Device{}, domain.ErrDeviceNotFound
	}
	return s.GetDevice(ctx, d.SN, false)
}

func (s *Store) MarkSeen(ctx context.Context, sn string, at time.Time) error {
	// GREATEST ignores NULL, and a newer update_topo wins.
	_, err := s.q.Exec(ctx,
		`UPDATE device SET last_seen_at = GREATEST(last_seen_at, $2) WHERE sn = $1`, sn, at)
	return err
}

// ---------- gateway_link ----------

const linkCols = `id, rc_sn, aircraft_sn, linked_at, unlinked_at`

func scanLink(row pgx.Row) (domain.GatewayLink, error) {
	var l domain.GatewayLink
	err := row.Scan(&l.ID, &l.RCSN, &l.AircraftSN, &l.LinkedAt, &l.UnlinkedAt)
	return l, err
}

func (s *Store) activeLink(ctx context.Context, col, sn string) (*domain.GatewayLink, error) {
	q := `SELECT ` + linkCols + ` FROM gateway_link WHERE ` + col + ` = $1 AND unlinked_at IS NULL`
	if s.inTx {
		q += ` FOR UPDATE`
	}
	l, err := scanLink(s.q.QueryRow(ctx, q, sn))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

func (s *Store) ActiveLinkByRC(ctx context.Context, rcSN string) (*domain.GatewayLink, error) {
	return s.activeLink(ctx, "rc_sn", rcSN)
}

func (s *Store) ActiveLinkByAircraft(ctx context.Context, aircraftSN string) (*domain.GatewayLink, error) {
	return s.activeLink(ctx, "aircraft_sn", aircraftSN)
}

func (s *Store) OpenLink(ctx context.Context, rcSN, aircraftSN string, at time.Time) error {
	_, err := s.q.Exec(ctx,
		`INSERT INTO gateway_link (rc_sn, aircraft_sn, linked_at) VALUES ($1, $2, $3)`, rcSN, aircraftSN, at)
	return err
}

func (s *Store) CloseLink(ctx context.Context, id int64, at time.Time) error {
	// GREATEST keeps the gateway_link_period check when clocks disagree.
	_, err := s.q.Exec(ctx,
		`UPDATE gateway_link SET unlinked_at = GREATEST($2, linked_at) WHERE id = $1 AND unlinked_at IS NULL`, id, at)
	return err
}

func (s *Store) ListLinks(ctx context.Context, sn string, limit int) ([]domain.GatewayLink, error) {
	rows, err := s.q.Query(ctx,
		`SELECT `+linkCols+` FROM gateway_link WHERE rc_sn = $1 OR aircraft_sn = $1
		 ORDER BY linked_at DESC LIMIT $2`, sn, limit)
	if err != nil {
		return nil, err
	}
	return collect(rows, scanLink)
}

// ---------- pilot_session ----------

func (s *Store) CreatePilotSession(ctx context.Context, p domain.PilotSession) (domain.PilotSession, error) {
	err := s.q.QueryRow(ctx,
		`INSERT INTO pilot_session (rc_sn, token_hash, mqtt_username, created_at, expires_at)
		 VALUES ($1, $2, $3, $4, $5) RETURNING id::text`,
		p.RCSN, p.TokenHash, p.MQTTUsername, p.CreatedAt, p.ExpiresAt).Scan(&p.ID)
	return p, err
}

func (s *Store) GetPilotSession(ctx context.Context, tokenHash []byte) (domain.PilotSession, error) {
	var p domain.PilotSession
	err := s.q.QueryRow(ctx,
		`SELECT id::text, rc_sn, token_hash, mqtt_username, created_at, expires_at, revoked_at
		 FROM pilot_session WHERE token_hash = $1`, tokenHash).
		Scan(&p.ID, &p.RCSN, &p.TokenHash, &p.MQTTUsername, &p.CreatedAt, &p.ExpiresAt, &p.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.PilotSession{}, domain.ErrPilotToken
	}
	return p, err
}

func (s *Store) RevokePilotSessions(ctx context.Context, rcSN string, at time.Time) error {
	_, err := s.q.Exec(ctx,
		`UPDATE pilot_session SET revoked_at = $2 WHERE rc_sn = $1 AND revoked_at IS NULL`, rcSN, at)
	return err
}

func (s *Store) DeleteOld(ctx context.Context, before time.Time) (int64, error) {
	var n int64
	err := s.InTx(ctx, func(st usecase.Store) error {
		q := st.(*Store).q
		t1, err := q.Exec(ctx, `DELETE FROM pilot_session WHERE created_at < $1`, before)
		if err != nil {
			return err
		}
		t2, err := q.Exec(ctx, `DELETE FROM enrollment WHERE created_at < $1`, before)
		if err != nil {
			return err
		}
		n = t1.RowsAffected() + t2.RowsAffected()
		return nil
	})
	return n, err
}

// ---------- helpers ----------

func collect[T any](rows pgx.Rows, scan func(pgx.Row) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
	}
	return true
}
