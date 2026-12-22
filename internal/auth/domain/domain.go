// Package domain holds the auth module's types and errors.
package domain

import (
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

type Role string

const (
	RoleViewer   Role = "viewer"
	RoleOperator Role = "operator"
	RoleAdmin    Role = "admin"
)

var roleRank = map[Role]int{RoleViewer: 1, RoleOperator: 2, RoleAdmin: 3}

func (r Role) Valid() bool { return roleRank[r] > 0 }

// AtLeast reports whether r grants everything minRole grants
// (admin ⊃ operator ⊃ viewer).
func (r Role) AtLeast(minRole Role) bool { return r.Valid() && roleRank[r] >= roleRank[minRole] }

type User struct {
	ID           string     `json:"id"`
	Username     string     `json:"username"`
	DisplayName  string     `json:"display_name"`
	PasswordHash string     `json:"-"`
	Role         Role       `json:"role"`
	Disabled     bool       `json:"disabled"`
	LastLoginAt  *time.Time `json:"last_login_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

type RefreshToken struct {
	ID        string
	UserID    string
	TokenHash []byte
	ExpiresAt time.Time
	RevokedAt *time.Time
	UserAgent string
	IP        string
}

// Principal is the authenticated caller, taken from a verified access token.
type Principal struct {
	UserID   string
	Username string
	Role     Role
	IP       string
	IssuedAt time.Time // of the access token; compared with the user's session cutoff
}

var (
	ErrInvalidCredentials = apperr.New(apperr.Unauthorized, "invalid_credentials", "ชื่อผู้ใช้หรือรหัสผ่านไม่ถูกต้อง")
	ErrUnauthenticated    = apperr.New(apperr.Unauthorized, "unauthenticated", "กรุณาเข้าระบบ")
	ErrTokenInvalid       = apperr.New(apperr.Unauthorized, "token_invalid", "เซสชันหมดอายุ กรุณาเข้าระบบใหม่")
	ErrForbidden          = apperr.New(apperr.Forbidden, "forbidden", "บทบาทของคุณไม่มีสิทธิ์ทำรายการนี้")
	ErrUserNotFound       = apperr.New(apperr.NotFound, "user_not_found", "ไม่พบผู้ใช้")
	ErrUsernameTaken      = apperr.New(apperr.Conflict, "username_taken", "ชื่อผู้ใช้นี้มีอยู่แล้ว")
	ErrSelfLockout        = apperr.New(apperr.Invalid, "self_lockout", "ผู้ดูแลระงับหรือลดสิทธิ์ตัวเองไม่ได้")
	ErrLastAdmin          = apperr.New(apperr.Conflict, "last_admin", "ต้องมีผู้ดูแลที่ใช้งานได้อย่างน้อย 1 คน")
	// ErrBusy: too many password hashes already queued (argon2id needs
	// 64 MiB each, so they are bounded).
	ErrBusy = &apperr.Error{Kind: apperr.Unavailable, Code: "server_busy",
		Msg: "ระบบกำลังมีผู้เข้าระบบจำนวนมาก กรุณาลองใหม่อีกครั้ง", RetryAfter: 2 * time.Second}
)

// ErrLocked is returned while a username+IP is locked out.
func ErrLocked(retry time.Duration) error {
	e := apperr.New(apperr.TooMany, "login_locked", "เข้าระบบผิดหลายครั้ง กรุณารอแล้วลองใหม่")
	e.RetryAfter = retry
	return e
}

func ErrInvalid(msg string) error { return apperr.New(apperr.Invalid, "invalid_input", msg) }
