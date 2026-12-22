// Package token issues and verifies access tokens (HS256 JWT) and creates
// opaque refresh tokens.
package token

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
)

const issuer = "c2-server"

type claims struct {
	Username string      `json:"usr"`
	Role     domain.Role `json:"role"`
	jwt.RegisteredClaims
}

// RevocationCheck rejects a verified token whose session was ended on the
// server (user disabled, role or password changed).
type RevocationCheck func(ctx context.Context, p domain.Principal) error

type Issuer struct {
	key   []byte
	ttl   time.Duration
	now   func() time.Time
	check RevocationCheck
}

func NewIssuer(key []byte, ttl time.Duration, now func() time.Time) *Issuer {
	if now == nil {
		now = time.Now
	}
	return &Issuer{key: key, ttl: ttl, now: now}
}

func (i *Issuer) TTL() time.Duration { return i.ttl }

// SetRevocationCheck installs the server-side session check that Verify runs
// after the signature check. Call it once at start-up, before serving.
func (i *Issuer) SetRevocationCheck(f RevocationCheck) { i.check = f }

// Verify parses the token and then runs the revocation check, if any. This is
// what RequireAuth uses for every request.
func (i *Issuer) Verify(ctx context.Context, s string) (domain.Principal, error) {
	p, err := i.Parse(s)
	if err != nil {
		return domain.Principal{}, err
	}
	if i.check != nil {
		if err := i.check(ctx, p); err != nil {
			return domain.Principal{}, err
		}
	}
	return p, nil
}

func (i *Issuer) Issue(u domain.User) (string, time.Time, error) {
	now := i.now()
	exp := now.Add(i.ttl)
	c := claims{
		Username: u.Username,
		Role:     u.Role,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    issuer,
			Subject:   u.ID,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(exp),
			ID:        uuid.NewString(),
		},
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(i.key)
	return s, exp, err
}

// Parse verifies signature, algorithm, issuer and expiry.
func (i *Issuer) Parse(s string) (domain.Principal, error) {
	var c claims
	_, err := jwt.ParseWithClaims(s, &c, func(*jwt.Token) (any, error) { return i.key, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(issuer),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(i.now),
	)
	if err != nil {
		return domain.Principal{}, domain.ErrTokenInvalid
	}
	if c.Subject == "" || !c.Role.Valid() {
		return domain.Principal{}, domain.ErrTokenInvalid
	}
	if c.IssuedAt == nil {
		return domain.Principal{}, domain.ErrTokenInvalid
	}
	return domain.Principal{UserID: c.Subject, Username: c.Username, Role: c.Role, IssuedAt: c.IssuedAt.Time}, nil
}

// NewRefresh returns a random opaque token and the hash to store.
func NewRefresh() (raw string, hash []byte, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return "", nil, err
	}
	raw = base64.RawURLEncoding.EncodeToString(b)
	return raw, HashRefresh(raw), nil
}

func HashRefresh(raw string) []byte {
	h := sha256.Sum256([]byte(raw))
	return h[:]
}
