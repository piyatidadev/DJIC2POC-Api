//go:build integration

// Checks the schema the migrations build. Needs PostgreSQL with PostGIS:
//
//	TEST_PG_DSN=postgres://postgres:develop@localhost:5434/c2_test?sslmode=disable go test -tags integration ./migrations/
//
// Everything runs in one transaction that is rolled back, so the database is
// left as the migrations made it.
package migrations_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
)

func begin(t *testing.T) (context.Context, pgx.Tx) {
	t.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	return ctx, tx
}

// mustFail runs sql in a savepoint and checks it fails with the SQLSTATE code.
func mustFail(t *testing.T, ctx context.Context, tx pgx.Tx, code, why, sql string, args ...any) {
	t.Helper()
	sp, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Rollback(ctx)
	_, err = sp.Exec(ctx, sql, args...)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != code {
		t.Errorf("%s: want SQLSTATE %s, got %v", why, code, err)
	}
}

func exec(t *testing.T, ctx context.Context, tx pgx.Tx, sql string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

const (
	checkViolation  = "23514"
	uniqueViolation = "23505"
	noPrivilege     = "42501"
)

func TestAllTablesExist(t *testing.T) {
	ctx, tx := begin(t)
	want := []string{
		"users", "refresh_token", "audit_log",
		"enrollment", "device", "gateway_link", "pilot_session",
		"flight", "telemetry_point",
		"media_file", "live_stream", "recording",
		"zone", "control_session", "command_log", "hms_event",
	}
	for _, name := range want {
		var reg *string
		if err := tx.QueryRow(ctx, `SELECT to_regclass($1)::text`, "public."+name).Scan(&reg); err != nil || reg == nil {
			t.Errorf("table %s missing (%v)", name, err)
		}
	}
	if len(want) != 16 {
		t.Fatalf("design doc lists 16 tables, test lists %d", len(want))
	}
}

func TestTelemetryPartitions(t *testing.T) {
	ctx, tx := begin(t)

	// Idempotent: the second call in a row creates nothing.
	var created int
	if err := tx.QueryRow(ctx, `SELECT telemetry_ensure_partitions(7)`).Scan(&created); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := tx.QueryRow(ctx, `SELECT telemetry_ensure_partitions(7)`).Scan(&created); err != nil || created != 0 {
		t.Fatalf("ensure again: created=%d err=%v", created, err)
	}

	sn := "TEST" + uuid.NewString()[:8]
	exec(t, ctx, tx, `INSERT INTO telemetry_point (aircraft_sn, ts, geom, height_ell, elevation)
		VALUES ($1, now(), ST_SetSRID(ST_MakePoint(100.617, 14.021), 4326), 86.4, 60)`, sn)
	var part string
	if err := tx.QueryRow(ctx, `SELECT tableoid::regclass::text FROM telemetry_point WHERE aircraft_sn = $1`, sn).Scan(&part); err != nil {
		t.Fatal(err)
	}
	wantPart := "telemetry_point_" + time.Now().UTC().Format("20060102")
	if part != wantPart {
		t.Errorf("row landed in %s, want %s", part, wantPart)
	}

	// A wrong device clock must not lose data: it goes to the default partition.
	exec(t, ctx, tx, `INSERT INTO telemetry_point (aircraft_sn, ts, geom)
		VALUES ($1, '2001-01-01T00:00:00Z', ST_SetSRID(ST_MakePoint(100.6, 14.0), 4326))`, sn)
	if err := tx.QueryRow(ctx, `SELECT tableoid::regclass::text FROM telemetry_point WHERE aircraft_sn = $1 AND ts < '2002-01-01'`, sn).Scan(&part); err != nil || part != "telemetry_point_default" {
		t.Errorf("old row landed in %q (%v), want telemetry_point_default", part, err)
	}

	// Old daily partitions are dropped; current ones are kept.
	exec(t, ctx, tx, `CREATE TABLE telemetry_point_20200101 PARTITION OF telemetry_point
		FOR VALUES FROM ('2020-01-01T00:00:00Z') TO ('2020-01-02T00:00:00Z')`)
	var dropped int
	if err := tx.QueryRow(ctx, `SELECT telemetry_drop_partitions(180)`).Scan(&dropped); err != nil || dropped < 1 {
		t.Fatalf("drop: dropped=%d err=%v", dropped, err)
	}
	var reg *string
	_ = tx.QueryRow(ctx, `SELECT to_regclass('telemetry_point_20200101')::text`).Scan(&reg)
	if reg != nil {
		t.Error("old partition still exists")
	}
	_ = tx.QueryRow(ctx, `SELECT to_regclass($1)::text`, wantPart).Scan(&reg)
	if reg == nil {
		t.Error("today's partition was dropped")
	}
	mustFail(t, ctx, tx, "P0001", "keep_days 0", `SELECT telemetry_drop_partitions(0)`)
}

func TestFleetConstraints(t *testing.T) {
	ctx, tx := begin(t)
	ws := uuid.NewString()
	rc, ac, ac2 := "RC"+uuid.NewString()[:8], "AC"+uuid.NewString()[:8], "AD"+uuid.NewString()[:8]

	exec(t, ctx, tx, `INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type) VALUES ($1, $2, 'rc', 2, 174, 0)`, rc, ws)
	exec(t, ctx, tx, `INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, callsign, capability)
		VALUES ($1, $2, 'aircraft', 0, 99, 1, 'Alpha-1', 'fly')`, ac, ws)

	mustFail(t, ctx, tx, checkViolation, "controller cannot have fly capability",
		`INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, capability) VALUES ('RCBAD0001', $1, 'rc', 2, 174, 0, 'fly')`, ws)
	mustFail(t, ctx, tx, uniqueViolation, "callsign is unique ignoring case",
		`INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, callsign) VALUES ($1, $2, 'aircraft', 0, 99, 1, 'alpha-1')`, ac2, ws)
	mustFail(t, ctx, tx, checkViolation, "bad SN",
		`INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type) VALUES ('bad sn!', $1, 'rc', 2, 174, 0)`, ws)

	exec(t, ctx, tx, `INSERT INTO gateway_link (rc_sn, aircraft_sn) VALUES ($1, $2)`, rc, ac)
	mustFail(t, ctx, tx, uniqueViolation, "aircraft linked to two controllers at once",
		`INSERT INTO gateway_link (rc_sn, aircraft_sn) VALUES ($1, $2)`, rc, ac)
	exec(t, ctx, tx, `UPDATE gateway_link SET unlinked_at = now() WHERE aircraft_sn = $1`, ac)
	exec(t, ctx, tx, `INSERT INTO gateway_link (rc_sn, aircraft_sn) VALUES ($1, $2)`, rc, ac)
}

func TestControlAndCommandLog(t *testing.T) {
	ctx, tx := begin(t)
	ws := uuid.NewString()
	rc, ac := "RC"+uuid.NewString()[:8], "AC"+uuid.NewString()[:8]
	exec(t, ctx, tx, `INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type) VALUES ($1, $2, 'rc', 2, 174, 0)`, rc, ws)
	exec(t, ctx, tx, `INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, capability) VALUES ($1, $2, 'aircraft', 0, 99, 1, 'fly')`, ac, ws)

	var userID string
	if err := tx.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash, role)
		VALUES ($1, 'op', 'x', 'operator') RETURNING id::text`, "op-"+uuid.NewString()[:8]).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	var sessionID string
	if err := tx.QueryRow(ctx, `INSERT INTO control_session (aircraft_sn, rc_sn, user_id) VALUES ($1, $2, $3) RETURNING id::text`,
		ac, rc, userID).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	mustFail(t, ctx, tx, uniqueViolation, "two open control sessions on one aircraft",
		`INSERT INTO control_session (aircraft_sn, rc_sn, user_id) VALUES ($1, $2, $3)`, ac, rc, userID)
	mustFail(t, ctx, tx, checkViolation, "ended without reason",
		`UPDATE control_session SET state = 'ended', ended_at = now() WHERE id = $1`, sessionID)
	exec(t, ctx, tx, `UPDATE control_session SET state = 'ended', ended_at = now(), end_reason = 'released' WHERE id = $1`, sessionID)

	tid := uuid.NewString()
	exec(t, ctx, tx, `INSERT INTO command_log (session_id, gateway_sn, tid, bid, method, payload, user_id)
		VALUES ($1, $2, $3, $4, 'fly_to_point', '{"max_speed":10}', $5)`, sessionID, rc, tid, uuid.NewString(), userID)
	mustFail(t, ctx, tx, checkViolation, "ok without replied_at",
		`UPDATE command_log SET status = 'ok' WHERE tid = $1`, tid)
	exec(t, ctx, tx, `UPDATE command_log SET status = 'ok', result = 0, replied_at = now() WHERE tid = $1`, tid)
	mustFail(t, ctx, tx, noPrivilege, "command_log delete", `DELETE FROM command_log WHERE tid = $1`, tid)
}

func TestZonesAndMediaSearch(t *testing.T) {
	ctx, tx := begin(t)
	ws := uuid.NewString()
	var userID string
	if err := tx.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash, role)
		VALUES ($1, 'ad', 'x', 'admin') RETURNING id::text`, "ad-"+uuid.NewString()[:8]).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	// A self-crossing "bow tie" is not a valid area.
	mustFail(t, ctx, tx, checkViolation, "invalid polygon",
		`INSERT INTO zone (workspace_id, name, kind, geom, created_by)
		 VALUES ($1, 'bad', 'nofly', ST_GeomFromText('POLYGON((100 14, 101 15, 101 14, 100 15, 100 14))', 4326), $2)`, ws, userID)

	exec(t, ctx, tx, `INSERT INTO zone (workspace_id, name, kind, geom, created_by)
		VALUES ($1, 'สนามทดสอบ A', 'allow', ST_GeomFromText('POLYGON((100.60 14.00, 100.63 14.00, 100.63 14.03, 100.60 14.03, 100.60 14.00))', 4326), $2)`, ws, userID)

	// The fly-to check: is the target inside an active allowed zone?
	var inside bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM zone WHERE workspace_id = $1 AND active AND kind = 'allow'
		AND ST_Contains(geom, ST_SetSRID(ST_MakePoint(100.617, 14.021), 4326)))`, ws).Scan(&inside); err != nil || !inside {
		t.Errorf("point should be inside the allowed zone (%v)", err)
	}

	exec(t, ctx, tx, `INSERT INTO media_file (workspace_id, fingerprint, name, object_key, geom, created_time)
		VALUES ($1, 'fp-1', 'DJI_0001.JPG', 'ws/x/rc/DJI_0001.JPG', ST_SetSRID(ST_MakePoint(100.6168, 14.0211), 4326), now())`, ws)
	mustFail(t, ctx, tx, uniqueViolation, "same fingerprint twice",
		`INSERT INTO media_file (workspace_id, fingerprint, name, object_key) VALUES ($1, 'fp-1', 'a', 'b')`, ws)

	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM media_file WHERE workspace_id = $1
		AND geom && ST_MakeEnvelope(100.61, 14.01, 100.62, 14.03, 4326)`, ws).Scan(&n); err != nil || n != 1 {
		t.Errorf("bbox search found %d (%v), want 1", n, err)
	}
}

// Append-only triggers must also fire with session_replication_role = replica (0006).
func TestAppendOnlyTriggersAlwaysFire(t *testing.T) {
	ctx, tx := begin(t)
	rows, err := tx.Query(ctx, `
		SELECT tgname, tgenabled FROM pg_trigger
		WHERE tgrelid IN ('audit_log'::regclass, 'command_log'::regclass) AND NOT tgisinternal`)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		var name, enabled string
		if err := rows.Scan(&name, &enabled); err != nil {
			t.Fatal(err)
		}
		n++
		if enabled != "A" {
			t.Errorf("trigger %s: tgenabled = %q, want A (ENABLE ALWAYS)", name, enabled)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("want 4 append-only triggers, found %d", n)
	}
}
