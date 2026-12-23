//go:build integration

package audit_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
)

// Needs TEST_PG_DSN (see README). audit_log rows cannot be deleted, so each
// run uses its own username.
func TestSearch(t *testing.T) {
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
	name := "aud" + uuid.NewString()[:8]
	var uid string
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash, role)
		VALUES ($1, 'x', 'x', 'viewer') RETURNING id::text`, name).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = $1::uuid`, uid); err != nil {
			t.Error(err)
		}
	})

	rec := audit.NewPGRecorder(pool)
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	for _, e := range []audit.Entry{
		{Username: name, Action: audit.ActionLoginFailed, TS: at, IP: "10.0.0.1", Detail: map[string]any{"reason": "bad"}},
		{Username: name, UserID: uid, Action: audit.ActionLogin, TS: at.Add(time.Minute)},
		{Username: name, UserID: uid, Action: audit.ActionDeviceApprove, Target: "SN1", TS: at.Add(2 * time.Minute)},
		{UserID: uid, Action: audit.ActionLogout, TS: at.Add(2 * time.Minute)}, // no name stored, same time
	} {
		if err := rec.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	from, to := at.Add(time.Minute), at.Add(2*time.Minute)
	all := []string{audit.ActionLogout, audit.ActionDeviceApprove, audit.ActionLogin, audit.ActionLoginFailed}
	for label, c := range map[string]struct {
		f    audit.Filter
		want []string
	}{
		"all, newest first":        {audit.Filter{}, all},
		"from in, to out":          {audit.Filter{From: &from, To: &to}, all[2:3]},
		"auth":                     {audit.Filter{Type: "auth"}, []string{all[0], all[2], all[3]}},
		"fleet":                    {audit.Filter{Type: "fleet"}, all[1:2]},
		"user is not a login type": {audit.Filter{Type: "user"}, nil},
		"denied":                   {audit.Filter{Type: audit.TypeDenied}, all[3:]},
	} {
		c.f.Username, c.f.Limit = name, 10
		got, err := rec.Search(ctx, c.f)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if len(got) != len(c.want) {
			t.Fatalf("%s: %+v", label, got)
		}
		for i := range got {
			if got[i].Action != c.want[i] || got[i].Username == nil || *got[i].Username != name {
				t.Fatalf("%s row %d: %+v", label, i, got[i])
			}
		}
	}

	// One row at a time, across the two rows with the same time.
	f := audit.Filter{Username: name, Limit: 1}
	for i, want := range all {
		got, err := rec.Search(ctx, f)
		if err != nil || len(got) != 1 || got[0].Action != want {
			t.Fatalf("page %d: %+v %v", i, got, err)
		}
		f.After = got[0].ID
		if i == 3 && (got[0].IP == nil || *got[0].IP != "10.0.0.1" || string(got[0].Detail) != `{"reason": "bad"}`) {
			t.Fatalf("columns: %+v", got[0])
		}
	}
	if got, err := rec.Search(ctx, f); err != nil || len(got) != 0 {
		t.Fatalf("past the end: %+v %v", got, err)
	}
}
