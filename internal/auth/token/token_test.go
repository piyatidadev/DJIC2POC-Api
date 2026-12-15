package token

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
)

var key = []byte("0123456789abcdef0123456789abcdef")

func TestIssueParse(t *testing.T) {
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	iss := NewIssuer(key, 15*time.Minute, func() time.Time { return now })
	u := domain.User{ID: "6a7bfe89-1c2d-4b5e-9f00-2b1a3c4d5e6f", Username: "operator.demo", Role: domain.RoleOperator}

	s, exp, err := iss.Issue(u)
	if err != nil || !exp.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("issue: %v %v", exp, err)
	}
	p, err := iss.Parse(s)
	if err != nil || p.UserID != u.ID || p.Role != u.Role || p.Username != u.Username {
		t.Fatalf("parse: %+v %v", p, err)
	}

	now = now.Add(15*time.Minute + time.Second)
	if _, err := iss.Parse(s); !errors.Is(err, domain.ErrTokenInvalid) {
		t.Fatalf("expired token accepted: %v", err)
	}
}

func TestParseRejectsForgedTokens(t *testing.T) {
	iss := NewIssuer(key, time.Minute, nil)
	exp := jwt.NewNumericDate(time.Now().Add(time.Minute))
	good := claims{Role: domain.RoleAdmin, RegisteredClaims: jwt.RegisteredClaims{Issuer: issuer, Subject: "x", ExpiresAt: exp}}

	other, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, good).SignedString([]byte("another-key-another-key-another-k"))
	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, good).SignedString(jwt.UnsafeAllowNoneSignatureType)
	hs512, _ := jwt.NewWithClaims(jwt.SigningMethodHS512, good).SignedString(key)
	badIss := good
	badIss.Issuer = "someone-else"
	wrongIss, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, badIss).SignedString(key)
	badRole := good
	badRole.Role = "root"
	wrongRole, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, badRole).SignedString(key)
	noExp := good
	noExp.ExpiresAt = nil
	missingExp, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, noExp).SignedString(key)

	for name, s := range map[string]string{
		"other key": other, "alg none": none, "hs512": hs512, "issuer": wrongIss,
		"role": wrongRole, "no exp": missingExp, "garbage": "a.b.c",
	} {
		if _, err := iss.Parse(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRefreshTokens(t *testing.T) {
	raw, hash, err := NewRefresh()
	if err != nil || len(raw) < 40 || len(hash) != 32 {
		t.Fatalf("%q %d %v", raw, len(hash), err)
	}
	if string(HashRefresh(raw)) != string(hash) {
		t.Fatal("hash mismatch")
	}
	raw2, _, _ := NewRefresh()
	if raw == raw2 {
		t.Fatal("not random")
	}
}
