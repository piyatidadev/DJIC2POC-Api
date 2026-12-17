// Package usecase implements login, token refresh and user management.
package usecase

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
)

// Repositories and helpers the service depends on. Implementations live in
// the repository package; tests use in-memory fakes.

type UserRepo interface {
	GetByUsername(ctx context.Context, username string) (domain.User, error) // ErrUserNotFound
	GetByID(ctx context.Context, id string) (domain.User, error)             // ErrUserNotFound
	List(ctx context.Context) ([]domain.User, error)
	Create(ctx context.Context, u domain.User) (domain.User, error) // ErrUsernameTaken
	Update(ctx context.Context, u domain.User) (domain.User, error)
	TouchLogin(ctx context.Context, id string, at time.Time) error
	Count(ctx context.Context) (int, error)
}

type TokenRepo interface {
	Create(ctx context.Context, t domain.RefreshToken) error
	GetByHash(ctx context.Context, hash []byte) (domain.RefreshToken, error) // ErrTokenInvalid
	// Revoke marks the token revoked and reports whether it was still active.
	// It must be atomic so two concurrent refreshes cannot both succeed.
	Revoke(ctx context.Context, id string, at time.Time) (bool, error)
	RevokeAllForUser(ctx context.Context, userID string, at time.Time) error
}

type LoginLimiter interface {
	// Locked reports whether key is locked and for how long.
	Locked(ctx context.Context, key string) (bool, time.Duration, error)
	Fail(ctx context.Context, key string) error
	Reset(ctx context.Context, key string) error
}

type PasswordHasher interface {
	Hash(pw string) (string, error)
	Verify(pw, encoded string) (bool, error)
}

type Deps struct {
	Users      UserRepo
	Tokens     TokenRepo
	Limiter    LoginLimiter
	Audit      audit.Recorder
	Hasher     PasswordHasher
	Issuer     *token.Issuer
	RefreshTTL time.Duration
	Log        zerolog.Logger
	Now        func() time.Time
}

type Service struct {
	Deps
	dummyHash string
}

func New(d Deps) (*Service, error) {
	if d.Now == nil {
		d.Now = time.Now
	}
	// Used to spend the same time on unknown usernames as on wrong passwords.
	h, err := d.Hasher.Hash("dummy-password-for-timing")
	if err != nil {
		return nil, err
	}
	return &Service{Deps: d, dummyHash: h}, nil
}

// Session is what a successful login or refresh returns.
type Session struct {
	AccessToken      string
	AccessExpiresAt  time.Time
	RefreshToken     string
	RefreshExpiresAt time.Time
	User             domain.User
}

type ClientInfo struct {
	IP        string
	UserAgent string
}

const (
	minPasswordLen = 10
	maxPasswordLen = 128 // bounds argon2 input
)

var usernameRe = regexp.MustCompile(`^[a-z0-9._-]{3,32}$`)

func normUsername(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func limiterKey(ip, username string) string { return ip + ":" + username }

// ---------- login / refresh / logout ----------

func (s *Service) Login(ctx context.Context, username, pw string, ci ClientInfo) (Session, error) {
	username = normUsername(username)
	if username == "" || pw == "" || len(pw) > maxPasswordLen {
		return Session{}, domain.ErrInvalidCredentials
	}
	key := limiterKey(ci.IP, username)

	locked, retry, err := s.Limiter.Locked(ctx, key)
	if err != nil {
		return Session{}, err
	}
	if locked {
		s.record(ctx, audit.Entry{Username: username, Action: audit.ActionLoginLocked, IP: ci.IP})
		return Session{}, domain.ErrLocked(retry)
	}

	u, err := s.Users.GetByUsername(ctx, username)
	switch {
	case errors.Is(err, domain.ErrUserNotFound):
		_, _ = s.Hasher.Verify(pw, s.dummyHash)
		return Session{}, s.loginFailed(ctx, key, username, "", "unknown_user", ci)
	case err != nil:
		return Session{}, err
	}

	ok, err := s.Hasher.Verify(pw, u.PasswordHash)
	if err != nil {
		return Session{}, err
	}
	if !ok {
		return Session{}, s.loginFailed(ctx, key, username, u.ID, "bad_password", ci)
	}
	if u.Disabled {
		// Same answer as a wrong password: do not reveal account state.
		return Session{}, s.loginFailed(ctx, key, username, u.ID, "disabled", ci)
	}

	if err := s.Limiter.Reset(ctx, key); err != nil {
		s.Log.Warn().Err(err).Msg("reset login limiter")
	}
	now := s.Now()
	if err := s.Users.TouchLogin(ctx, u.ID, now); err != nil {
		return Session{}, err
	}
	u.LastLoginAt = &now
	sess, err := s.newSession(ctx, u, ci)
	if err != nil {
		return Session{}, err
	}
	s.record(ctx, audit.Entry{UserID: u.ID, Username: u.Username, Action: audit.ActionLogin, IP: ci.IP})
	return sess, nil
}

func (s *Service) loginFailed(ctx context.Context, key, username, userID, reason string, ci ClientInfo) error {
	if err := s.Limiter.Fail(ctx, key); err != nil {
		return err
	}
	s.record(ctx, audit.Entry{UserID: userID, Username: username, Action: audit.ActionLoginFailed,
		Detail: map[string]any{"reason": reason}, IP: ci.IP})
	return domain.ErrInvalidCredentials
}

// Refresh rotates a refresh token: the presented one is revoked and a new
// pair is issued. Presenting an already-revoked token means it was copied,
// so every session of that user is revoked.
func (s *Service) Refresh(ctx context.Context, raw string, ci ClientInfo) (Session, error) {
	if raw == "" {
		return Session{}, domain.ErrUnauthenticated
	}
	now := s.Now()
	t, err := s.Tokens.GetByHash(ctx, token.HashRefresh(raw))
	if err != nil {
		return Session{}, err
	}
	if t.RevokedAt != nil {
		return Session{}, s.reuseDetected(ctx, t, ci, now)
	}
	if !now.Before(t.ExpiresAt) {
		return Session{}, domain.ErrTokenInvalid
	}
	active, err := s.Tokens.Revoke(ctx, t.ID, now)
	if err != nil {
		return Session{}, err
	}
	if !active { // lost a race with another refresh of the same token
		return Session{}, s.reuseDetected(ctx, t, ci, now)
	}
	u, err := s.Users.GetByID(ctx, t.UserID)
	if errors.Is(err, domain.ErrUserNotFound) || (err == nil && u.Disabled) {
		return Session{}, domain.ErrTokenInvalid
	}
	if err != nil {
		return Session{}, err
	}
	return s.newSession(ctx, u, ci)
}

func (s *Service) reuseDetected(ctx context.Context, t domain.RefreshToken, ci ClientInfo, now time.Time) error {
	if err := s.Tokens.RevokeAllForUser(ctx, t.UserID, now); err != nil {
		return err
	}
	s.record(ctx, audit.Entry{UserID: t.UserID, Action: audit.ActionRefreshReuse, IP: ci.IP,
		Detail: map[string]any{"token_id": t.ID}})
	return domain.ErrTokenInvalid
}

func (s *Service) Logout(ctx context.Context, raw string, ci ClientInfo) error {
	if raw == "" {
		return nil
	}
	t, err := s.Tokens.GetByHash(ctx, token.HashRefresh(raw))
	if errors.Is(err, domain.ErrTokenInvalid) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.Tokens.Revoke(ctx, t.ID, s.Now()); err != nil {
		return err
	}
	s.record(ctx, audit.Entry{UserID: t.UserID, Action: audit.ActionLogout, IP: ci.IP})
	return nil
}

func (s *Service) newSession(ctx context.Context, u domain.User, ci ClientInfo) (Session, error) {
	access, accessExp, err := s.Issuer.Issue(u)
	if err != nil {
		return Session{}, err
	}
	raw, hash, err := token.NewRefresh()
	if err != nil {
		return Session{}, err
	}
	refreshExp := s.Now().Add(s.RefreshTTL)
	if err := s.Tokens.Create(ctx, domain.RefreshToken{
		UserID: u.ID, TokenHash: hash, ExpiresAt: refreshExp, UserAgent: truncate(ci.UserAgent, 256), IP: ci.IP,
	}); err != nil {
		return Session{}, err
	}
	return Session{AccessToken: access, AccessExpiresAt: accessExp, RefreshToken: raw, RefreshExpiresAt: refreshExp, User: u}, nil
}

// ---------- current user ----------

// Me returns the caller's current record. A disabled or deleted user gets
// ErrTokenInvalid so the web app drops its session right away.
func (s *Service) Me(ctx context.Context, p domain.Principal) (domain.User, error) {
	u, err := s.Users.GetByID(ctx, p.UserID)
	if errors.Is(err, domain.ErrUserNotFound) || (err == nil && u.Disabled) {
		return domain.User{}, domain.ErrTokenInvalid
	}
	return u, err
}

// ---------- user management (admin) ----------

type CreateUserInput struct {
	Username    string      `json:"username"`
	DisplayName string      `json:"display_name"`
	Role        domain.Role `json:"role"`
	Password    string      `json:"password"`
}

type UpdateUserInput struct {
	DisplayName *string      `json:"display_name"`
	Role        *domain.Role `json:"role"`
	Disabled    *bool        `json:"disabled"`
	Password    *string      `json:"password"`
}

func (s *Service) ListUsers(ctx context.Context, p domain.Principal) ([]domain.User, error) {
	if err := requireRole(p, domain.RoleAdmin); err != nil {
		return nil, err
	}
	return s.Users.List(ctx)
}

func (s *Service) CreateUser(ctx context.Context, p domain.Principal, in CreateUserInput) (domain.User, error) {
	if err := requireRole(p, domain.RoleAdmin); err != nil {
		return domain.User{}, err
	}
	u, err := s.buildUser(in)
	if err != nil {
		return domain.User{}, err
	}
	u, err = s.Users.Create(ctx, u)
	if err != nil {
		return domain.User{}, err
	}
	s.record(ctx, audit.Entry{UserID: p.UserID, Username: p.Username, Action: audit.ActionUserCreate,
		Target: u.Username, Detail: map[string]any{"role": u.Role}, IP: p.IP})
	return u, nil
}

func (s *Service) UpdateUser(ctx context.Context, p domain.Principal, id string, in UpdateUserInput) (domain.User, error) {
	if err := requireRole(p, domain.RoleAdmin); err != nil {
		return domain.User{}, err
	}
	u, err := s.Users.GetByID(ctx, id)
	if err != nil {
		return domain.User{}, err
	}
	changed := map[string]any{}
	revoke := false

	if in.DisplayName != nil {
		dn := strings.TrimSpace(*in.DisplayName)
		if err := validDisplayName(dn); err != nil {
			return domain.User{}, err
		}
		u.DisplayName, changed["display_name"] = dn, dn
	}
	if in.Role != nil && *in.Role != u.Role {
		if !in.Role.Valid() {
			return domain.User{}, domain.ErrInvalid("role ต้องเป็น viewer, operator หรือ admin")
		}
		if u.ID == p.UserID {
			return domain.User{}, domain.ErrSelfLockout
		}
		changed["role"] = map[string]any{"from": u.Role, "to": *in.Role}
		u.Role, revoke = *in.Role, true
	}
	if in.Disabled != nil && *in.Disabled != u.Disabled {
		if u.ID == p.UserID && *in.Disabled {
			return domain.User{}, domain.ErrSelfLockout
		}
		u.Disabled, changed["disabled"] = *in.Disabled, *in.Disabled
		revoke = revoke || *in.Disabled
	}
	if in.Password != nil {
		if err := validPassword(*in.Password); err != nil {
			return domain.User{}, err
		}
		h, err := s.Hasher.Hash(*in.Password)
		if err != nil {
			return domain.User{}, err
		}
		u.PasswordHash, changed["password"], revoke = h, "changed", true
	}
	if len(changed) == 0 {
		return u, nil
	}

	u, err = s.Users.Update(ctx, u)
	if err != nil {
		return domain.User{}, err
	}
	// Role, password or disable changes end the user's refresh sessions; the
	// current access token still lives until it expires (≤ ACCESS_TTL).
	if revoke {
		if err := s.Tokens.RevokeAllForUser(ctx, u.ID, s.Now()); err != nil {
			return domain.User{}, err
		}
	}
	s.record(ctx, audit.Entry{UserID: p.UserID, Username: p.Username, Action: audit.ActionUserUpdate,
		Target: u.Username, Detail: changed, IP: p.IP})
	return u, nil
}

// EnsureBootstrapAdmin creates the first admin when the users table is empty.
// It returns true if a user was created.
func (s *Service) EnsureBootstrapAdmin(ctx context.Context, username, pw string) (bool, error) {
	n, err := s.Users.Count(ctx)
	if err != nil || n > 0 {
		return false, err
	}
	if pw == "" {
		return false, errors.New("users table is empty: set BOOTSTRAP_ADMIN_PASSWORD_FILE to create the first admin")
	}
	u, err := s.buildUser(CreateUserInput{Username: username, DisplayName: "ผู้ดูแลระบบ", Role: domain.RoleAdmin, Password: pw})
	if err != nil {
		return false, err
	}
	u, err = s.Users.Create(ctx, u)
	if err != nil {
		return false, err
	}
	s.record(ctx, audit.Entry{Action: audit.ActionBootstrap, Target: u.Username})
	return true, nil
}

func (s *Service) buildUser(in CreateUserInput) (domain.User, error) {
	un := normUsername(in.Username)
	if !usernameRe.MatchString(un) {
		return domain.User{}, domain.ErrInvalid("username ต้องยาว 3–32 ตัว ใช้ a-z 0-9 . _ - เท่านั้น")
	}
	dn := strings.TrimSpace(in.DisplayName)
	if err := validDisplayName(dn); err != nil {
		return domain.User{}, err
	}
	if !in.Role.Valid() {
		return domain.User{}, domain.ErrInvalid("role ต้องเป็น viewer, operator หรือ admin")
	}
	if err := validPassword(in.Password); err != nil {
		return domain.User{}, err
	}
	h, err := s.Hasher.Hash(in.Password)
	if err != nil {
		return domain.User{}, err
	}
	return domain.User{Username: un, DisplayName: dn, Role: in.Role, PasswordHash: h}, nil
}

func validDisplayName(dn string) error {
	if n := utf8.RuneCountInString(dn); n < 1 || n > 64 {
		return domain.ErrInvalid("ชื่อที่แสดงต้องยาว 1–64 ตัวอักษร")
	}
	return nil
}

func validPassword(pw string) error {
	if len(pw) < minPasswordLen || len(pw) > maxPasswordLen {
		return domain.ErrInvalid("รหัสผ่านต้องยาว 10–128 ตัวอักษร")
	}
	return nil
}

func requireRole(p domain.Principal, minRole domain.Role) error {
	if !p.Role.AtLeast(minRole) {
		return domain.ErrForbidden
	}
	return nil
}

// record writes an audit entry; a failure is logged but does not fail the
// user's request.
func (s *Service) record(ctx context.Context, e audit.Entry) {
	if s.Audit == nil {
		return
	}
	e.TS = s.Now()
	if err := s.Audit.Record(ctx, e); err != nil {
		s.Log.Error().Err(err).Str("action", e.Action).Msg("audit write failed")
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
