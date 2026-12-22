// Package repository implements the auth module's storage on PostgreSQL
// (users, refresh_token) and Redis (login lockout).
package repository

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
)

const userCols = `id::text, username, display_name, password_hash, role, disabled, last_login_at, created_at, updated_at`

type Users struct{ pool *pgxpool.Pool }

func NewUsers(pool *pgxpool.Pool) *Users { return &Users{pool: pool} }

func scanUser(row pgx.Row) (domain.User, error) {
	var u domain.User
	err := row.Scan(&u.ID, &u.Username, &u.DisplayName, &u.PasswordHash, &u.Role, &u.Disabled,
		&u.LastLoginAt, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.User{}, domain.ErrUserNotFound
	}
	return u, err
}

func (r *Users) GetByUsername(ctx context.Context, username string) (domain.User, error) {
	return scanUser(r.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE username = $1`, username))
}

func (r *Users) GetByID(ctx context.Context, id string) (domain.User, error) {
	if !validUUID(id) {
		return domain.User{}, domain.ErrUserNotFound
	}
	return scanUser(r.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1`, id))
}

func (r *Users) List(ctx context.Context) ([]domain.User, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+userCols+` FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (r *Users) Create(ctx context.Context, u domain.User) (domain.User, error) {
	out, err := scanUser(r.pool.QueryRow(ctx,
		`INSERT INTO users (username, display_name, password_hash, role, disabled)
		 VALUES ($1, $2, $3, $4, $5) RETURNING `+userCols,
		u.Username, u.DisplayName, u.PasswordHash, u.Role, u.Disabled))
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return domain.User{}, domain.ErrUsernameTaken
	}
	return out, err
}

func (r *Users) Update(ctx context.Context, u domain.User) (domain.User, error) {
	return scanUser(r.pool.QueryRow(ctx,
		`UPDATE users SET display_name = $2, password_hash = $3, role = $4, disabled = $5, updated_at = now()
		 WHERE id = $1 RETURNING `+userCols,
		u.ID, u.DisplayName, u.PasswordHash, u.Role, u.Disabled))
}

// adminSetLock serialises changes that can remove an active admin, so two
// admins demoting each other at once cannot leave the system without one.
const adminSetLock = 0x6332_7573_6572 // "c2user"

// Modify loads the user under lock inside a transaction, passes it with the
// number of active admins to fn, and saves fn's result. An error from fn rolls
// back and is returned as is.
func (r *Users) Modify(ctx context.Context, id string,
	fn func(cur domain.User, activeAdmins int) (domain.User, error)) (domain.User, error) {
	if !validUUID(id) {
		return domain.User{}, domain.ErrUserNotFound
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return domain.User{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(adminSetLock)); err != nil {
		return domain.User{}, err
	}
	cur, err := scanUser(tx.QueryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = $1 FOR UPDATE`, id))
	if err != nil {
		return domain.User{}, err
	}
	var admins int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM users WHERE role = 'admin' AND NOT disabled`).Scan(&admins); err != nil {
		return domain.User{}, err
	}
	next, err := fn(cur, admins)
	if err != nil {
		return domain.User{}, err
	}
	out, err := scanUser(tx.QueryRow(ctx,
		`UPDATE users SET display_name = $2, password_hash = $3, role = $4, disabled = $5, updated_at = now()
		 WHERE id = $1 RETURNING `+userCols,
		cur.ID, next.DisplayName, next.PasswordHash, next.Role, next.Disabled))
	if err != nil {
		return domain.User{}, err
	}
	return out, tx.Commit(ctx)
}

func (r *Users) TouchLogin(ctx context.Context, id string, at time.Time) error {
	_, err := r.pool.Exec(ctx, `UPDATE users SET last_login_at = $2 WHERE id = $1`, id, at)
	return err
}

func (r *Users) Count(ctx context.Context) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return n, err
}

type Tokens struct{ pool *pgxpool.Pool }

func NewTokens(pool *pgxpool.Pool) *Tokens { return &Tokens{pool: pool} }

func (r *Tokens) Create(ctx context.Context, t domain.RefreshToken) error {
	var ip *string
	if a, err := netip.ParseAddr(t.IP); err == nil {
		s := a.String()
		ip = &s
	}
	_, err := r.pool.Exec(ctx,
		`INSERT INTO refresh_token (user_id, token_hash, expires_at, user_agent, ip)
		 VALUES ($1, $2, $3, NULLIF($4, ''), $5::inet)`,
		t.UserID, t.TokenHash, t.ExpiresAt, t.UserAgent, ip)
	return err
}

func (r *Tokens) GetByHash(ctx context.Context, hash []byte) (domain.RefreshToken, error) {
	var t domain.RefreshToken
	err := r.pool.QueryRow(ctx,
		`SELECT id::text, user_id::text, token_hash, expires_at, revoked_at
		 FROM refresh_token WHERE token_hash = $1`, hash).
		Scan(&t.ID, &t.UserID, &t.TokenHash, &t.ExpiresAt, &t.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.RefreshToken{}, domain.ErrTokenInvalid
	}
	return t, err
}

func (r *Tokens) Revoke(ctx context.Context, id string, at time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE refresh_token SET revoked_at = $2 WHERE id = $1 AND revoked_at IS NULL`, id, at)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (r *Tokens) RevokeAllForUser(ctx context.Context, userID string, at time.Time) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE refresh_token SET revoked_at = $2 WHERE user_id = $1 AND revoked_at IS NULL`, userID, at)
	return err
}

// DeleteExpired removes tokens past the retention window (doc: 7 days).
func (r *Tokens) DeleteExpired(ctx context.Context, before time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM refresh_token WHERE expires_at < $1`, before)
	return tag.RowsAffected(), err
}

func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
	}
	return true
}
