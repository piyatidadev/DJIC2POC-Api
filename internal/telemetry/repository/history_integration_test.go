//go:build integration

package repository_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/repository"
)

// Needs TEST_PG_DSN (see README). Uses its own workspace and SNs.
func TestHistory(t *testing.T) {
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
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	ws, sn, sn2 := uuid.NewString(), "HIST"+uuid.NewString()[:8], "HIST"+uuid.NewString()[:8]
	for _, s := range []string{sn, sn2} {
		exec(`INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, status) VALUES ($1, $2, 'aircraft', 0, 99, 1, 'active')`, s, ws)
	}
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM telemetry_point WHERE aircraft_sn = ANY($1)`, `DELETE FROM media_file WHERE aircraft_sn = ANY($1)`,
			`DELETE FROM flight WHERE aircraft_sn = ANY($1)`, `DELETE FROM device WHERE sn = ANY($1)`,
		} {
			if _, err := pool.Exec(ctx, q, []string{sn, sn2}); err != nil {
				t.Error(err)
			}
		}
	})

	now := time.Now().UTC().Truncate(time.Microsecond)
	flight := func(sn string, start time.Time, end *time.Time) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO flight (workspace_id, aircraft_sn, started_at, ended_at)
			VALUES ($1, $2, $3, $4) RETURNING id::text`, ws, sn, start, end).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	tracks := repository.NewTracks(pool)
	point := func(sn, flight string, ts time.Time) {
		t.Helper()
		sp := 10.2
		if err := tracks.InsertPoint(ctx, domain.Point{AircraftSN: sn, TS: ts, Lat: 13.7, Lng: 100.5, HSpeed: &sp, FlightID: &flight}); err != nil {
			t.Fatal(err)
		}
	}

	oldStart := now.Add(-time.Hour).Truncate(time.Millisecond).Add(500 * time.Microsecond)
	oldEnd := oldStart.Add(10 * time.Second)
	old := flight(sn, oldStart, &oldEnd)
	point(sn, old, oldStart.Truncate(time.Millisecond)) // just before started_at, still the first point
	point(sn, old, oldStart.Add(5*time.Second))
	point(sn, old, oldEnd.Add(5*time.Second)) // on the ground after landing
	// One photo in the air, one after landing.
	for i, at := range []time.Time{oldStart.Add(time.Second), oldEnd.Add(time.Minute)} {
		key := uuid.NewString()
		exec(`INSERT INTO media_file (workspace_id, fingerprint, object_key, name, kind, aircraft_sn, created_time)
			VALUES ($1, $2, $2, $3, 'photo', $4, $5)`, ws, key, "p"+string(rune('0'+i)), sn, at)
	}
	lost := flight(sn2, now.Add(-30*time.Minute), nil) // left open by a restart
	lostAt := now.Add(-20 * time.Minute).Truncate(time.Millisecond)
	point(sn2, lost, lostAt)
	flying := flight(sn, now.Add(-time.Minute), nil)
	point(sn, flying, now.Add(-time.Second))

	h := repository.NewHistory(pool, ws)
	got, err := h.Flights(ctx, domain.FlightFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ID != flying || got[1].ID != lost || got[2].ID != old {
		t.Fatalf("order: %+v", got)
	}
	if got[0].EndedAt != nil || got[1].EndedAt == nil || !got[1].EndedAt.Equal(lostAt) || !got[2].EndedAt.Equal(oldEnd) {
		t.Fatalf("ends: %+v", got)
	}
	if got[2].PhotoCount != 1 || got[0].PhotoCount != 0 {
		t.Fatalf("photos: %+v", got)
	}
	if got, err = h.Flights(ctx, domain.FlightFilter{Limit: 1, After: flying, AircraftSN: sn}); err != nil || len(got) != 1 || got[0].ID != old {
		t.Fatalf("page 2 of one aircraft: %+v %v", got, err)
	}

	pts, err := h.Track(ctx, old)
	if err != nil || len(pts) != 2 || *pts[0].HSpeed != 10.2 || pts[0].Lat != 13.7 {
		t.Fatalf("track: %+v %v", pts, err)
	}
	if _, err = repository.NewHistory(pool, uuid.NewString()).Track(ctx, old); !errors.Is(err, domain.ErrFlightNotFound) {
		t.Fatalf("other workspace: %v", err)
	}
}
