package db

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PartitionsAhead is how many future days of telemetry partitions to keep ready.
const PartitionsAhead = 7

// MaintainTelemetryPartitions creates the coming days' telemetry_point
// partitions and drops those older than keepDays (doc: 180 days).
// Both SQL functions come from migration 0003 and are idempotent.
func MaintainTelemetryPartitions(ctx context.Context, pool *pgxpool.Pool, keepDays int) (created, dropped int, err error) {
	if err = pool.QueryRow(ctx, `SELECT telemetry_ensure_partitions($1)`, PartitionsAhead).Scan(&created); err != nil {
		return 0, 0, err
	}
	if err = pool.QueryRow(ctx, `SELECT telemetry_drop_partitions($1)`, keepDays).Scan(&dropped); err != nil {
		return created, 0, err
	}
	return created, dropped, nil
}
