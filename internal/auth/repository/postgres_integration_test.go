//go:build integration

// Run with a disposable database:
//
//	TEST_PG_DSN=postgres://postgres:develop@localhost:3434/c2_test?sslmode=disable go test -tags integration ./...
package repository_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/repository"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
)

func openDB(t *testing.T) *pgxpool.Pool {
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
	// The tests count all users, but other packages share this database and
	// their rows reference users. So each test gets empty copies of the auth
	// tables in its own schema; audit_log is still the real one in public.
	// LIKE does not copy foreign keys.
	schema := "authtest_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
			t.Errorf("drop %s: %v", schema, err)
		}
	})
	if _, err := pool.Exec(ctx, `CREATE SCHEMA `+schema+`;
		CREATE TABLE `+schema+`.users (LIKE public.users INCLUDING ALL);
		CREATE TABLE `+schema+`.refresh_token (LIKE public.refresh_token INCLUDING ALL);`); err != nil {
		t.Fatal(err)
	}
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	own, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(own.Close)
	return own
}

func TestUsersAndTokens(t *testing.T) {
	pool := openDB(t)
	ctx := context.Background()
	users := repository.NewUsers(pool)
	tokens := repository.NewTokens(pool)

	u, err := users.Create(ctx, domain.User{Username: "operator.demo", DisplayName: "ผู้ควบคุม", PasswordHash: "$argon2id$x", Role: domain.RoleOperator})
	if err != nil || u.ID == "" {
		t.Fatalf("create: %+v %v", u, err)
	}
	if _, err := users.Create(ctx, domain.User{Username: "operator.demo", DisplayName: "x", PasswordHash: "x", Role: domain.RoleViewer}); !errors.Is(err, domain.ErrUsernameTaken) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := users.GetByID(ctx, "not-a-uuid"); !errors.Is(err, domain.ErrUserNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	got, err := users.GetByUsername(ctx, "operator.demo")
	if err != nil || got.DisplayName != "ผู้ควบคุม" {
		t.Fatalf("get: %+v %v", got, err)
	}
	got.Role = domain.RoleAdmin
	if got, err = users.Update(ctx, got); err != nil || got.Role != domain.RoleAdmin {
		t.Fatalf("update: %+v %v", got, err)
	}
	if err := users.TouchLogin(ctx, u.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, _ := users.Count(ctx); n != 1 {
		t.Fatalf("count = %d", n)
	}

	_, hash, _ := token.NewRefresh()
	if err := tokens.Create(ctx, domain.RefreshToken{UserID: u.ID, TokenHash: hash, ExpiresAt: time.Now().Add(time.Hour), IP: "10.0.0.5"}); err != nil {
		t.Fatal(err)
	}
	rt, err := tokens.GetByHash(ctx, hash)
	if err != nil || rt.RevokedAt != nil {
		t.Fatalf("get token: %+v %v", rt, err)
	}
	if ok, err := tokens.Revoke(ctx, rt.ID, time.Now()); !ok || err != nil {
		t.Fatalf("first revoke: %v %v", ok, err)
	}
	if ok, _ := tokens.Revoke(ctx, rt.ID, time.Now()); ok {
		t.Fatal("second revoke must report inactive")
	}
	if _, err := tokens.GetByHash(ctx, []byte("nope")); !errors.Is(err, domain.ErrTokenInvalid) {
		t.Fatalf("missing token: %v", err)
	}
}

func TestAuditLogIsAppendOnly(t *testing.T) {
	pool := openDB(t)
	ctx := context.Background()
	rec := audit.NewPGRecorder(pool)
	if err := rec.Record(ctx, audit.Entry{Action: "test.append", IP: "10.0.0.1", Detail: map[string]any{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE audit_log SET action = 'x' WHERE action = 'test.append'`); err == nil {
		t.Fatal("UPDATE on audit_log must fail")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM audit_log WHERE action = 'test.append'`); err == nil {
		t.Fatal("DELETE on audit_log must fail")
	}
	if _, err := pool.Exec(ctx, `TRUNCATE audit_log`); err == nil {
		t.Fatal("TRUNCATE on audit_log must fail")
	}
}

// Two admins demoting each other at the same time: Modify serialises them,
// so the second one sees a single active admin and is refused.
func TestModifyKeepsLastAdminUnderConcurrency(t *testing.T) {
	pool := openDB(t)
	ctx := context.Background()
	users := repository.NewUsers(pool)
	a, _ := users.Create(ctx, domain.User{Username: "admin.a", DisplayName: "a", PasswordHash: "x", Role: domain.RoleAdmin})
	b, _ := users.Create(ctx, domain.User{Username: "admin.b", DisplayName: "b", PasswordHash: "x", Role: domain.RoleAdmin})

	errLast := errors.New("last admin")
	demote := func(id string) error {
		_, err := users.Modify(ctx, id, func(cur domain.User, admins int) (domain.User, error) {
			time.Sleep(50 * time.Millisecond) // widen the race window
			if admins <= 1 {
				return cur, errLast
			}
			cur.Role = domain.RoleViewer
			return cur, nil
		})
		return err
	}
	errs := make(chan error, 2)
	go func() { errs <- demote(a.ID) }()
	go func() { errs <- demote(b.ID) }()
	e1, e2 := <-errs, <-errs
	if (e1 == nil) == (e2 == nil) {
		t.Fatalf("want exactly one success, got %v and %v", e1, e2)
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE role = 'admin' AND NOT disabled`).Scan(&n)
	if n != 1 {
		t.Fatalf("active admins = %d, want 1", n)
	}

	// An error from fn rolls back; a missing id is not found.
	if _, err := users.Modify(ctx, "00000000-0000-0000-0000-000000000000",
		func(cur domain.User, _ int) (domain.User, error) { return cur, nil }); !errors.Is(err, domain.ErrUserNotFound) {
		t.Fatalf("missing: %v", err)
	}
}
