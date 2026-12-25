package geo

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const columns = `id::text, name, kind, ST_AsGeoJSON(geom)::jsonb, active`

type Store struct {
	pool        *pgxpool.Pool
	workspaceID string
}

func NewStore(pool *pgxpool.Pool, workspaceID string) *Store {
	return &Store{pool: pool, workspaceID: workspaceID}
}

// List returns every zone of the workspace, active or not, allowed areas first.
func (s *Store) List(ctx context.Context) ([]Zone, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+columns+` FROM zone
		WHERE workspace_id = $1 ORDER BY kind, name, id`, s.workspaceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Zone])
}

// Create stores a new, active zone.
func (s *Store) Create(ctx context.Context, name, kind string, geom Polygon, userID string) (Zone, error) {
	return s.one(ctx, `INSERT INTO zone (workspace_id, name, kind, geom, created_by)
		VALUES ($1, $2, $3, ST_GeomFromGeoJSON($4::jsonb), $5::uuid) RETURNING `+columns,
		s.workspaceID, name, kind, geom, userID)
}

func (s *Store) Update(ctx context.Context, id string, e Edit) (Zone, error) {
	return s.one(ctx, `UPDATE zone SET name = coalesce($3, name), kind = coalesce($4, kind),
		geom = coalesce(ST_GeomFromGeoJSON($5::jsonb), geom), active = coalesce($6, active), updated_at = now()
		WHERE id = $1::uuid AND workspace_id = $2 RETURNING `+columns,
		id, s.workspaceID, e.Name, e.Kind, e.Geom, e.Active)
}

// Delete returns the zone it removed.
func (s *Store) Delete(ctx context.Context, id string) (Zone, error) {
	return s.one(ctx, `DELETE FROM zone WHERE id = $1::uuid AND workspace_id = $2 RETURNING `+columns, id, s.workspaceID)
}

// Breach tells whether flying at a point breaks the active zones: the no-fly
// zone it is in ("" = none), and whether it is outside every allowed one.
// With no allowed zone drawn, nothing is outside.
func (s *Store) Breach(ctx context.Context, lat, lng float64) (noFly string, outside bool, err error) {
	err = s.pool.QueryRow(ctx, `
		WITH z AS (SELECT id, name, kind, ST_Covers(geom, ST_SetSRID(ST_MakePoint($3, $2), 4326)) AS inside
			FROM zone WHERE workspace_id = $1 AND active)
		SELECT coalesce((SELECT name FROM z WHERE kind = 'nofly' AND inside ORDER BY name, id LIMIT 1), ''),
			coalesce((SELECT NOT bool_or(inside) FROM z WHERE kind = 'allow'), false)`,
		s.workspaceID, lat, lng).Scan(&noFly, &outside)
	return noFly, outside, err
}

// PathBreach checks a straight flight for the control module: the no-fly zone
// it touches ("" = none), and whether any part leaves the allowed zones. Unlike
// Breach, no allowed zone means nowhere is allowed.
func (s *Store) PathBreach(ctx context.Context, fromLat, fromLng, toLat, toLng float64) (noFly string, outside bool, err error) {
	err = s.pool.QueryRow(ctx, `
		WITH ends AS (SELECT ST_SetSRID(ST_MakePoint($3, $2), 4326) AS a, ST_SetSRID(ST_MakePoint($5, $4), 4326) AS b),
		path AS (SELECT CASE WHEN ST_Equals(a, b) THEN a ELSE ST_MakeLine(a, b) END AS g FROM ends),
		z AS (SELECT id, name, kind, geom FROM zone WHERE workspace_id = $1 AND active)
		SELECT coalesce((SELECT name FROM z, path WHERE kind = 'nofly' AND ST_Intersects(geom, g) ORDER BY name, id LIMIT 1), ''),
			NOT coalesce((SELECT ST_Covers(ST_Union(geom), (SELECT g FROM path)) FROM z WHERE kind = 'allow'), false)`,
		s.workspaceID, fromLat, fromLng, toLat, toLng).Scan(&noFly, &outside)
	return noFly, outside, err
}

func (s *Store) one(ctx context.Context, sql string, args ...any) (Zone, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return Zone{}, err
	}
	z, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Zone])
	if errors.Is(err, pgx.ErrNoRows) {
		return Zone{}, ErrNotFound
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.ConstraintName == "zone_geom_valid" {
		return Zone{}, ErrShape
	}
	return z, err
}
