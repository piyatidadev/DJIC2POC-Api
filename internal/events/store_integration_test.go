//go:build integration

package events_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/events"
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
	ws, sn, name := uuid.NewString(), "EVT"+uuid.NewString()[:8], "evt"+uuid.NewString()[:8]
	var uid string
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash, role)
		VALUES ($1, 'x', 'x', 'operator') RETURNING id::text`, name).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `DELETE FROM hms_event WHERE sn = $1`, sn); err != nil {
			t.Error(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM device WHERE sn = $1`, sn); err != nil {
			t.Error(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = $1::uuid`, uid); err != nil {
			t.Error(err)
		}
	})
	if _, err := pool.Exec(ctx, `INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, status)
		VALUES ($1, $2, 'aircraft', 0, 99, 1, 'active')`, sn, ws); err != nil {
		t.Fatal(err)
	}

	store := events.NewStore(pool, ws)
	at := time.Now().UTC().Truncate(time.Microsecond)
	for _, level := range []int{0, 2, 1} { // all at the same time: the id decides
		if err := store.Insert(ctx, events.Event{SN: sn, Level: level, Code: "0x1", Message: "m", TS: at}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := store.List(ctx, events.Filter{Limit: 10})
	if err != nil || len(all) != 3 || all[0].Level != 1 || all[2].Level != 0 || all[0].AckBy != nil {
		t.Fatalf("%+v %v", all, err)
	}
	two := 2
	if got, err := store.List(ctx, events.Filter{Level: &two, Limit: 10}); err != nil || len(got) != 1 || got[0].ID != all[1].ID {
		t.Fatalf("level: %+v %v", got, err)
	}
	if got, err := store.List(ctx, events.Filter{After: all[0].ID, Limit: 1}); err != nil || len(got) != 1 || got[0].ID != all[1].ID {
		t.Fatalf("page: %+v %v", got, err)
	}

	for _, want := range []bool{true, false} {
		if got, first, err := store.Ack(ctx, all[0].ID, uid); err != nil || first != want || got != sn {
			t.Fatalf("ack: %q %v %v", got, first, err)
		}
	}
	if got, err := store.List(ctx, events.Filter{Limit: 1}); err != nil || got[0].AckBy == nil || *got[0].AckBy != name || got[0].AckAt == nil {
		t.Fatalf("acked: %+v %v", got, err)
	}
	if got, err := store.List(ctx, events.Filter{Unacked: true, Limit: 10}); err != nil || len(got) != 2 || got[0].ID != all[1].ID {
		t.Fatalf("unacked: %+v %v", got, err)
	}

	other := events.NewStore(pool, uuid.NewString())
	if got, err := other.List(ctx, events.Filter{Limit: 10}); err != nil || len(got) != 0 {
		t.Fatalf("other workspace: %+v %v", got, err)
	}
	if _, _, err := other.Ack(ctx, all[1].ID, uid); !errors.Is(err, events.ErrNotFound) {
		t.Fatalf("other workspace ack: %v", err)
	}

	// Waiting now: all[1] (level 2) and all[2] (level 0, the oldest id).
	ackAll := func(s *events.Store, upTo int64, level *int, want int64) {
		t.Helper()
		if n, err := s.AckAll(ctx, upTo, level, uid); err != nil || n != want {
			t.Fatalf("ack all: %d %v, want %d", n, err, want)
		}
	}
	ackAll(other, all[0].ID, nil, 0)
	ackAll(store, all[2].ID, &two, 0) // the level 2 one is newer
	ackAll(store, all[2].ID, nil, 1)
	ackAll(store, all[0].ID, &two, 1)
	if got, err := store.List(ctx, events.Filter{Unacked: true, Limit: 10}); err != nil || len(got) != 0 {
		t.Fatalf("after ack all: %+v %v", got, err)
	}
}
