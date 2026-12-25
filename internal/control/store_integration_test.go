//go:build integration

package control_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/control"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
)

// Needs TEST_PG_DSN (see README). command_log cannot be deleted from, so the
// rows of a run stay, with their own user and devices.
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
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ws, tag := uuid.NewString(), uuid.NewString()[:8]
	ac, rc, name := "CTA"+tag, "CTR"+tag, "ctl"+tag
	var uid string
	must(pool.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash, role)
		VALUES ($1, 'x', 'x', 'operator') RETURNING id::text`, name).Scan(&uid))
	_, err = pool.Exec(ctx, `INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, status, capability)
		VALUES ($1, $3, 'aircraft', 0, 99, 1, 'active', 'fly'), ($2, $3, 'rc', 2, 174, 0, 'active', 'view')`, ac, rc, ws)
	must(err)

	s := control.NewStore(pool, ws)
	x := control.Session{ID: uuid.NewString(), AircraftSN: ac, RCSN: rc, UserID: uid, State: control.StateRequested, StartedAt: time.Now()}
	must(s.Create(ctx, x))
	second := x
	second.ID = uuid.NewString()
	if err := s.Create(ctx, second); !errors.Is(err, control.ErrHeld) {
		t.Fatalf("second session: %v", err)
	}
	must(s.Authorize(ctx, x.ID))
	if got, err := s.Open(ctx); err != nil || len(got) != 1 || got[0].State != control.StateAuthorized || got[0].Holder != name || got[0].UserID != uid {
		t.Fatalf("%+v %v", got, err)
	}
	allowed := func(want bool) {
		t.Helper()
		if ok, err := s.Allowed(ctx, x.ID); err != nil || ok != want {
			t.Fatalf("allowed: %v %v", ok, err)
		}
	}
	allowed(true)
	_, err = pool.Exec(ctx, `UPDATE users SET role = 'viewer' WHERE id = $1::uuid`, uid)
	must(err)
	allowed(false)

	tid := uuid.NewString()
	must(s.LogSent(ctx, control.Sent{SessionID: x.ID, GatewaySN: rc, TID: tid, BID: x.ID, Method: "fly_to_point", UserID: uid, Payload: map[string]any{"max_speed": 5}}))
	must(s.LogSent(ctx, control.Sent{GatewaySN: rc, TID: uuid.NewString(), BID: uuid.NewString(), Method: "cloud_control_release", Payload: map[string]any{}}))
	status := func(want string) {
		t.Helper()
		var got string
		must(pool.QueryRow(ctx, `SELECT status FROM command_log WHERE tid = $1`, tid).Scan(&got))
		if got != want {
			t.Fatalf("status %s, want %s", got, want)
		}
	}
	must(s.LogTimeout(ctx, tid))
	status("timeout")
	must(s.LogReply(ctx, tid, "OTHER", 0, json.RawMessage(`{"result":0}`)))
	status("timeout")
	must(s.LogReply(ctx, tid, rc, 0, json.RawMessage(`{"result":0}`)))
	status("ok")
	must(s.LogTimeout(ctx, tid))
	status("ok")

	must(s.End(ctx, x.ID, control.ReasonReleased))
	must(s.Create(ctx, second)) // free again
	must(s.End(ctx, second.ID, control.ReasonReleased))
	if got, err := s.Open(ctx); err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}
