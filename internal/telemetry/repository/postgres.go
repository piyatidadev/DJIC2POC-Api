package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/usecase"
)

// Tracks implements usecase.Tracks on flight and telemetry_point
// (migration 0003).
type Tracks struct{ pool *pgxpool.Pool }

func NewTracks(pool *pgxpool.Pool) *Tracks { return &Tracks{pool: pool} }

var _ usecase.Tracks = (*Tracks)(nil)

func (t *Tracks) InsertPoint(ctx context.Context, p domain.Point) error {
	_, err := t.pool.Exec(ctx, `
		INSERT INTO telemetry_point (aircraft_sn, ts, geom, height_ell, elevation, h_speed, v_speed,
			heading, battery, mode_code, flight_id)
		VALUES ($1, $2, ST_SetSRID(ST_MakePoint($3, $4), 4326), $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (aircraft_sn, ts) DO NOTHING`,
		p.AircraftSN, p.TS, p.Lng, p.Lat, p.Height, p.Elevation, p.HSpeed, p.VSpeed,
		p.Heading, p.Battery, p.ModeCode, p.FlightID)
	return err
}

const flightCols = `f.id::text, f.workspace_id::text, f.aircraft_sn, coalesce(f.rc_sn, ''), f.started_at, f.ended_at,
	ST_Y(f.takeoff_geom), ST_X(f.takeoff_geom), f.takeoff_ell, f.distance_m, f.max_elevation`

func scanFlight(row pgx.Row, extra ...any) (domain.Flight, error) {
	var f domain.Flight
	dst := append([]any{&f.ID, &f.WorkspaceID, &f.AircraftSN, &f.RCSN, &f.StartedAt, &f.EndedAt,
		&f.TakeoffLat, &f.TakeoffLng, &f.TakeoffEll, &f.DistanceM, &f.MaxElevation}, extra...)
	err := row.Scan(dst...)
	return f, err
}

func (t *Tracks) OpenFlight(ctx context.Context, aircraftSN string) (*domain.Flight, error) {
	// LastActivity: the flight's newest track point; the ts bound lets
	// Postgres skip partitions older than the flight.
	var last time.Time
	f, err := scanFlight(t.pool.QueryRow(ctx, `
		SELECT `+flightCols+`,
			coalesce((SELECT max(p.ts) FROM telemetry_point p
			          WHERE p.aircraft_sn = f.aircraft_sn AND p.ts >= f.started_at AND p.flight_id = f.id),
			         f.started_at)
		FROM flight f WHERE f.aircraft_sn = $1 AND f.ended_at IS NULL`, aircraftSN), &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.LastActivity = last
	return &f, nil
}

func (t *Tracks) CreateFlight(ctx context.Context, f domain.Flight) (domain.Flight, error) {
	var rc *string
	if f.RCSN != "" {
		rc = &f.RCSN
	}
	var geomLng, geomLat *float64
	if f.TakeoffLat != nil && f.TakeoffLng != nil {
		geomLat, geomLng = f.TakeoffLat, f.TakeoffLng
	}
	out, err := scanFlight(t.pool.QueryRow(ctx, `
		INSERT INTO flight AS f (workspace_id, aircraft_sn, rc_sn, started_at, takeoff_geom, takeoff_ell)
		VALUES ($1::uuid, $2, $3, $4,
			CASE WHEN $5::float8 IS NULL THEN NULL ELSE ST_SetSRID(ST_MakePoint($5, $6), 4326) END, $7)
		RETURNING `+flightCols,
		f.WorkspaceID, f.AircraftSN, rc, f.StartedAt, geomLng, geomLat, f.TakeoffEll))
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" && pe.ConstraintName == "flight_open_key" {
		open, err := t.OpenFlight(ctx, f.AircraftSN)
		if err != nil {
			return domain.Flight{}, err
		}
		if open == nil {
			return domain.Flight{}, errors.New("flight: open flight vanished")
		}
		return *open, nil
	}
	return out, err
}

func (t *Tracks) UpdateFlight(ctx context.Context, f domain.Flight) error {
	_, err := t.pool.Exec(ctx, `
		UPDATE flight SET distance_m = $2, max_elevation = $3, ended_at = $4 WHERE id = $1::uuid`,
		f.ID, f.DistanceM, f.MaxElevation, f.EndedAt)
	return err
}
