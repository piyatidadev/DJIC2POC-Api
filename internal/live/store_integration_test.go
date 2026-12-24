//go:build integration

package live_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/live"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
)

// Needs TEST_PG_DSN (see README). Uses its own workspace, device and user.
func TestStore(t *testing.T) {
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
			t.Error(err)
		}
	}
	ws, sn, name := uuid.NewString(), "LIV"+uuid.NewString()[:8], "liv"+uuid.NewString()[:8]
	var uid string
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash, role)
		VALUES ($1, 'x', 'x', 'operator') RETURNING id::text`, name).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		exec(`DELETE FROM live_stream WHERE aircraft_sn = $1`, sn)
		exec(`DELETE FROM device WHERE sn = $1`, sn)
		exec(`DELETE FROM users WHERE id = $1::uuid`, uid)
	})
	exec(`INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, status)
		VALUES ($1, $2, 'aircraft', 0, 99, 1, 'active')`, sn, ws)

	s := live.NewStore(pool, ws)
	key := []byte(uuid.NewString())
	st := live.Stream{ID: uuid.NewString(), AircraftSN: sn, VideoID: sn + "/99-0-0/normal-0", Quality: 3, Status: live.StatusStarting, StartedAt: time.Now()}
	if err := s.Create(ctx, st, uid, key); err != nil {
		t.Fatal(err)
	}
	second := st
	second.ID = uuid.NewString()
	if err := s.Create(ctx, second, uid, []byte(uuid.NewString())); !errors.Is(err, live.ErrBusy) {
		t.Fatalf("second stream of one camera: %v", err)
	}
	check := func(what string, got bool, err error, want bool) {
		t.Helper()
		if err != nil || got != want {
			t.Fatalf("%s: %v %v", what, got, err)
		}
	}
	ok, err := s.Watchable(ctx, st.ID)
	check("watch before live", ok, err, false)
	ok, err = s.Publish(ctx, st.ID, []byte("wrong"))
	check("wrong key", ok, err, false)
	ok, err = s.Publish(ctx, st.ID, key)
	check("key", ok, err, true)
	ok, err = s.Watchable(ctx, st.ID)
	check("watch", ok, err, true)
	if got, err := s.Active(ctx); err != nil || len(got) != 1 || got[0].Status != live.StatusLive || got[0].StartedBy != name {
		t.Fatalf("%+v %v", got, err)
	}
	ok, err = live.NewStore(pool, uuid.NewString()).Watchable(ctx, st.ID)
	check("other workspace", ok, err, false)

	exec(`UPDATE device SET status = 'disabled' WHERE sn = $1`, sn)
	ok, err = s.Watchable(ctx, st.ID)
	check("suspended aircraft", ok, err, false)
	exec(`UPDATE device SET status = 'active' WHERE sn = $1`, sn)

	if err := s.Unpublish(ctx, st.ID); err != nil {
		t.Fatal(err)
	}
	ok, err = s.Publish(ctx, st.ID, key)
	check("push again", ok, err, true)
	if err := s.SetStatus(ctx, st.ID, live.StatusStopped); err != nil {
		t.Fatal(err)
	}
	ok, err = s.Publish(ctx, st.ID, key)
	check("key after stop", ok, err, false)
	if got, err := s.Active(ctx); err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}
