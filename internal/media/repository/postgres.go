// Package repository implements the media module's storage: media_file on
// PostgreSQL/PostGIS and the files on MinIO.
package repository

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitlab.com/djic2poc/djic2poc-api/internal/media/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
)

// Store implements usecase.Store.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ usecase.Store = (*Store)(nil)

const fileCols = `m.id::text, m.workspace_id::text, m.fingerprint, m.tiny_fingerprint, m.name, m.object_key,
	m.thumb_key, m.aircraft_sn, m.rc_sn, m.flight_id::text, m.drone_model_key, m.payload_model_key,
	m.sub_file_type, m.is_original, ST_Y(m.geom), ST_X(m.geom), m.absolute_alt, m.relative_alt,
	m.gimbal_yaw, m.created_time, m.size_bytes, m.uploaded_at, COALESCE(m.lens, ''), m.kind,
	m.thumb_tries, m.taken_at, d.callsign, d.model_name`

const fileFrom = ` FROM media_file m LEFT JOIN device d ON d.sn = m.aircraft_sn`

func scanFile(row pgx.Row) (domain.File, error) {
	var f domain.File
	var sub *int16
	var lens, kind string
	var tries int16
	err := row.Scan(&f.ID, &f.WorkspaceID, &f.Fingerprint, &f.TinyFingerprint, &f.Name, &f.ObjectKey,
		&f.ThumbKey, &f.AircraftSN, &f.RCSN, &f.FlightID, &f.DroneModelKey, &f.PayloadModelKey,
		&sub, &f.IsOriginal, &f.Lat, &f.Lng, &f.AbsoluteAlt, &f.RelativeAlt,
		&f.GimbalYaw, &f.CreatedTime, &f.SizeBytes, &f.UploadedAt, &lens, &kind,
		&tries, &f.TakenAt, &f.AircraftCallsign, &f.AircraftModel)
	if sub != nil {
		v := int(*sub)
		f.SubFileType = &v
	}
	f.Lens, f.Kind, f.ThumbTries = domain.Lens(lens), domain.Kind(kind), int(tries)
	return f, err
}

func collect(rows pgx.Rows, err error) ([]domain.File, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.File
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) Insert(ctx context.Context, f domain.File) (domain.File, bool, error) {
	var lens *string
	if f.Lens != "" {
		l := string(f.Lens)
		lens = &l
	}
	var sub *int16
	if f.SubFileType != nil {
		v := int16(*f.SubFileType) //nolint:gosec // FlexInt keeps it below 32768
		sub = &v
	}
	var id string
	err := s.pool.QueryRow(ctx,
		`INSERT INTO media_file (workspace_id, fingerprint, tiny_fingerprint, name, object_key,
			aircraft_sn, rc_sn, flight_id, drone_model_key, payload_model_key, sub_file_type,
			is_original, geom, absolute_alt, relative_alt, gimbal_yaw, created_time, size_bytes,
			uploaded_at, lens, kind)
		 VALUES ($1, $2, $3, $4, $5, $6, $7,
			(SELECT id FROM flight WHERE id = $8::uuid),
			$9, $10, $11, $12,
			CASE WHEN $13::float8 IS NULL OR $14::float8 IS NULL THEN NULL
			     ELSE ST_SetSRID(ST_MakePoint($14, $13), 4326) END,
			$15, $16, $17, $18, $19, $20, $21, $22)
		 ON CONFLICT (workspace_id, fingerprint) DO NOTHING
		 RETURNING id::text`,
		f.WorkspaceID, f.Fingerprint, f.TinyFingerprint, f.Name, f.ObjectKey,
		f.AircraftSN, f.RCSN, f.FlightID, f.DroneModelKey, f.PayloadModelKey, sub,
		f.IsOriginal, f.Lat, f.Lng, f.AbsoluteAlt, f.RelativeAlt, f.GimbalYaw, f.CreatedTime, f.SizeBytes,
		f.UploadedAt, lens, string(f.Kind)).Scan(&id)
	inserted := true
	if errors.Is(err, pgx.ErrNoRows) {
		// Already stored: answer with the existing row.
		inserted = false
		err = s.pool.QueryRow(ctx, `SELECT id::text FROM media_file WHERE workspace_id = $1 AND fingerprint = $2`,
			f.WorkspaceID, f.Fingerprint).Scan(&id)
	}
	if err != nil {
		return domain.File{}, false, err
	}
	out, err := s.Get(ctx, f.WorkspaceID, id)
	return out, inserted, err
}

func (s *Store) FingerprintExists(ctx context.Context, workspaceID, fingerprint string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM media_file WHERE workspace_id = $1 AND fingerprint = $2)`,
		workspaceID, fingerprint).Scan(&ok)
	return ok, err
}

func (s *Store) ExistingTinyFingerprints(ctx context.Context, workspaceID string, fps []string) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT tiny_fingerprint FROM media_file
		 WHERE workspace_id = $1 AND tiny_fingerprint = ANY($2)`, workspaceID, fps)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if out == nil {
		out = []string{}
	}
	return out, err
}

func (s *Store) Get(ctx context.Context, workspaceID, id string) (domain.File, error) {
	f, err := scanFile(s.pool.QueryRow(ctx,
		`SELECT `+fileCols+fileFrom+` WHERE m.workspace_id = $1 AND m.id = $2::uuid`, workspaceID, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.File{}, domain.ErrNotFound
	}
	return f, err
}

// where builds the WHERE clause of a filter; args are appended.
func where(f domain.Filter, args *[]any) string {
	arg := func(v any) string {
		*args = append(*args, v)
		return "$" + strconv.Itoa(len(*args))
	}
	conds := []string{"m.workspace_id = " + arg(f.WorkspaceID)}
	if len(f.Lenses) > 0 {
		ls := make([]string, len(f.Lenses))
		for i, l := range f.Lenses {
			ls[i] = string(l)
		}
		conds = append(conds, "m.lens = ANY("+arg(ls)+")")
	}
	if len(f.AircraftSNs) > 0 {
		conds = append(conds, "m.aircraft_sn = ANY("+arg(f.AircraftSNs)+")")
	}
	if f.Kind != "" {
		conds = append(conds, "m.kind = "+arg(string(f.Kind)))
	}
	if f.From != nil {
		conds = append(conds, "m.taken_at >= "+arg(*f.From))
	}
	if f.To != nil {
		conds = append(conds, "m.taken_at < "+arg(*f.To))
	}
	if f.BBox != nil {
		b := f.BBox
		conds = append(conds, "m.geom && ST_MakeEnvelope("+arg(b.MinLng)+", "+arg(b.MinLat)+", "+
			arg(b.MaxLng)+", "+arg(b.MaxLat)+", 4326)")
	}
	if f.HasLocation {
		conds = append(conds, "m.geom IS NOT NULL")
	}
	if f.FlightID != "" {
		conds = append(conds, "m.flight_id = "+arg(f.FlightID)+"::uuid")
	}
	if f.After != nil {
		conds = append(conds, "(m.taken_at, m.id) < ("+arg(f.After.TakenAt)+", "+arg(f.After.ID)+"::uuid)")
	}
	return " WHERE " + strings.Join(conds, " AND ")
}

func (s *Store) List(ctx context.Context, f domain.Filter) ([]domain.File, error) {
	var args []any
	q := `SELECT ` + fileCols + fileFrom + where(f, &args) +
		` ORDER BY m.taken_at DESC, m.id DESC LIMIT ` + strconv.Itoa(f.Limit)
	return collect(s.pool.Query(ctx, q, args...))
}

func (s *Store) Points(ctx context.Context, f domain.Filter) ([]domain.Point, error) {
	f.HasLocation = true
	var args []any
	q := `SELECT m.id::text, ST_Y(m.geom), ST_X(m.geom), m.lens, m.kind, m.aircraft_sn, m.taken_at
		FROM media_file m` + where(f, &args) +
		` ORDER BY m.taken_at DESC, m.id DESC LIMIT ` + strconv.Itoa(f.Limit)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Point
	for rows.Next() {
		var p domain.Point
		var lens *string
		var kind string
		if err := rows.Scan(&p.ID, &p.Lat, &p.Lng, &lens, &kind, &p.AircraftSN, &p.TakenAt); err != nil {
			return nil, err
		}
		if lens != nil {
			l := domain.Lens(*lens)
			p.Lens = &l
		}
		p.Kind = domain.Kind(kind)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) Facets(ctx context.Context, workspaceID string) (domain.Facets, error) {
	out := domain.Facets{Aircraft: []domain.AircraftFacet{}, Lenses: []domain.LensFacet{}}
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*), min(taken_at), max(taken_at) FROM media_file WHERE workspace_id = $1`,
		workspaceID).Scan(&out.Total, &out.Oldest, &out.Newest); err != nil {
		return out, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT m.aircraft_sn, d.callsign, d.model_name, count(*)
		 FROM media_file m LEFT JOIN device d ON d.sn = m.aircraft_sn
		 WHERE m.workspace_id = $1 AND m.aircraft_sn IS NOT NULL
		 GROUP BY m.aircraft_sn, d.callsign, d.model_name ORDER BY count(*) DESC, m.aircraft_sn`, workspaceID)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var a domain.AircraftFacet
		if err := rows.Scan(&a.SN, &a.Callsign, &a.Model, &a.Count); err != nil {
			rows.Close()
			return out, err
		}
		out.Aircraft = append(out.Aircraft, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows, err = s.pool.Query(ctx,
		`SELECT lens, count(*) FROM media_file WHERE workspace_id = $1 GROUP BY lens ORDER BY lens NULLS LAST`,
		workspaceID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var l domain.LensFacet
		var lens *string
		if err := rows.Scan(&lens, &l.Count); err != nil {
			return out, err
		}
		if lens != nil {
			v := domain.Lens(*lens)
			l.Lens = &v
		}
		out.Lenses = append(out.Lenses, l)
	}
	return out, rows.Err()
}

func (s *Store) ThumbTodo(ctx context.Context, limit int) ([]domain.File, error) {
	return collect(s.pool.Query(ctx,
		`SELECT `+fileCols+fileFrom+`
		 WHERE m.thumb_key IS NULL AND m.kind = 'photo' AND m.thumb_tries < 3
		 ORDER BY m.uploaded_at LIMIT `+strconv.Itoa(limit)))
}

func (s *Store) SetThumb(ctx context.Context, id, key string) error {
	_, err := s.pool.Exec(ctx, `UPDATE media_file SET thumb_key = $2 WHERE id = $1::uuid`, id, key)
	return err
}

func (s *Store) ThumbFailed(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE media_file SET thumb_tries = thumb_tries + 1 WHERE id = $1::uuid`, id)
	return err
}

func (s *Store) DeleteBefore(ctx context.Context, t time.Time, limit int) ([]domain.File, error) {
	rows, err := s.pool.Query(ctx,
		`DELETE FROM media_file WHERE id IN (
			SELECT id FROM media_file WHERE uploaded_at < $1 ORDER BY uploaded_at LIMIT $2)
		 RETURNING object_key, thumb_key`, t, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.File
	for rows.Next() {
		var f domain.File
		if err := rows.Scan(&f.ObjectKey, &f.ThumbKey); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
