package repository

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

// History reads past flights and their tracks for the flights page.
type History struct {
	pool        *pgxpool.Pool
	workspaceID string
}

func NewHistory(pool *pgxpool.Pool, workspaceID string) *History {
	return &History{pool: pool, workspaceID: workspaceID}
}

// flightEnd is a flight's end. A flight left open by a server restart stays
// open in the table until the aircraft is heard again, so one silent for 2
// minutes (usecase lostAfter) counts as ended at its last point.
const flightEnd = `
	LEFT JOIN LATERAL (
		SELECT coalesce(max(p.ts), f.started_at) AS ts FROM telemetry_point p
		WHERE f.ended_at IS NULL AND p.aircraft_sn = f.aircraft_sn AND p.ts >= f.started_at AND p.flight_id = f.id
	) last ON true
	CROSS JOIN LATERAL (
		SELECT coalesce(f.ended_at, CASE WHEN last.ts < now() - interval '2 minutes' THEN last.ts END) AS at
	) ended`

// Flights lists flights newest first. Photos are matched by aircraft and time:
// the flight id Pilot 2 sends with a photo is DJI's own, not ours.
func (h *History) Flights(ctx context.Context, f domain.FlightFilter) ([]domain.FlightSummary, error) {
	rows, err := h.pool.Query(ctx, `
		SELECT f.id::text, f.aircraft_sn, f.started_at, ended.at, f.distance_m, f.max_elevation,
			(SELECT count(*) FROM media_file m
			 WHERE m.workspace_id = f.workspace_id AND m.aircraft_sn = f.aircraft_sn AND m.kind = 'photo'
			   AND m.created_time >= f.started_at AND m.created_time <= coalesce(ended.at, now()))
		FROM flight f`+flightEnd+`
		WHERE f.workspace_id = $1::uuid
		  AND ($2 = '' OR f.aircraft_sn = $2)
		  AND ($3 = '' OR (f.started_at, f.id) < (SELECT c.started_at, c.id FROM flight c WHERE c.id = nullif($3, '')::uuid))
		ORDER BY f.started_at DESC, f.id DESC LIMIT $4`,
		h.workspaceID, f.AircraftSN, f.After, f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.FlightSummary, error) {
		var s domain.FlightSummary
		err := r.Scan(&s.ID, &s.AircraftSN, &s.StartedAt, &s.EndedAt, &s.DistanceM, &s.MaxElevation, &s.PhotoCount)
		return s, err
	})
}

// Track returns a flight's points in time order, takeoff to landing. It is
// empty once the points are past TELEMETRY_KEEP_DAYS.
func (h *History) Track(ctx context.Context, flightID string) ([]domain.Point, error) {
	var found bool
	err := h.pool.QueryRow(ctx, `SELECT true FROM flight WHERE id = $1::uuid AND workspace_id = $2::uuid`,
		flightID, h.workspaceID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrFlightNotFound
	}
	if err != nil {
		return nil, err
	}
	// The ts bounds let Postgres skip other days' partitions. Point times are
	// cut to the millisecond, so the first may lie just before started_at.
	rows, err := h.pool.Query(ctx, `
		SELECT p.ts, ST_Y(p.geom), ST_X(p.geom), p.elevation, round(p.h_speed::numeric, 1)::float8,
			round(p.heading::numeric, 1)::float8, p.battery, p.mode_code
		FROM flight f JOIN telemetry_point p ON p.flight_id = f.id AND p.aircraft_sn = f.aircraft_sn
			AND p.ts >= f.started_at - interval '1 second' AND p.ts <= coalesce(f.ended_at, now())
		WHERE f.id = $1::uuid ORDER BY p.ts`, flightID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Point, error) {
		var p domain.Point
		err := r.Scan(&p.TS, &p.Lat, &p.Lng, &p.Elevation, &p.HSpeed, &p.Heading, &p.Battery, &p.ModeCode)
		return p, err
	})
}
