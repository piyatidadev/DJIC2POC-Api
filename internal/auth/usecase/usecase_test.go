package usecase_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/authtest"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

var (
	ctx = context.Background()
	ci  = usecase.ClientInfo{IP: "10.0.0.5", UserAgent: "test"}
)

const pw = "correct-horse-battery"

func adminOf(u domain.User) domain.Principal {
	return domain.Principal{UserID: u.ID, Username: u.Username, Role: u.Role, IP: "10.0.0.1"}
}

func TestLoginSuccess(t *testing.T) {
	e := authtest.NewEnv()
	u := e.AddUser("operator.demo", domain.RoleOperator, pw)

	s, err := e.Svc.Login(ctx, "  Operator.Demo ", pw, ci)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if s.User.ID != u.ID || s.AccessToken == "" || s.RefreshToken == "" {
		t.Fatalf("bad session: %+v", s)
	}
	p, err := e.Issuer.Parse(s.AccessToken)
	if err != nil || p.UserID != u.ID || p.Role != domain.RoleOperator {
		t.Fatalf("access token: %+v %v", p, err)
	}
	if got := s.AccessExpiresAt.Sub(e.Now); got != 15*time.Minute {
		t.Fatalf("access ttl = %v", got)
	}
	if got := s.RefreshExpiresAt.Sub(e.Now); got != 7*24*time.Hour {
		t.Fatalf("refresh ttl = %v", got)
	}
	if s.User.LastLoginAt == nil {
		t.Fatal("last_login_at not set")
	}
	if !slices.Contains(e.Audit.Actions(), audit.ActionLogin) {
		t.Fatalf("audit = %v", e.Audit.Actions())
	}
}

func TestLoginFailuresAreIndistinguishable(t *testing.T) {
	e := authtest.NewEnv()
	e.AddUser("viewer.demo", domain.RoleViewer, pw)
	d := e.AddUser("gone", domain.RoleViewer, pw)
	d.Disabled = true
	_, _ = e.Users.Update(ctx, d)

	cases := map[string][2]string{
		"wrong password": {"viewer.demo", "wrong-password-x"},
		"unknown user":   {"nobody", pw},
		"disabled user":  {"gone", pw},
		"empty":          {"", ""},
	}
	for name, c := range cases {
		_, err := e.Svc.Login(ctx, c[0], c[1], ci)
		if !errors.Is(err, domain.ErrInvalidCredentials) {
			t.Errorf("%s: err = %v, want invalid_credentials", name, err)
		}
	}
}

func TestLoginLocksAfterMaxFailures(t *testing.T) {
	e := authtest.NewEnv()
	e.AddUser("viewer.demo", domain.RoleViewer, pw)

	for i := 0; i < 5; i++ {
		if _, err := e.Svc.Login(ctx, "viewer.demo", "nope-nope-nope", ci); !errors.Is(err, domain.ErrInvalidCredentials) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	// Even the right password is refused while locked.
	_, err := e.Svc.Login(ctx, "viewer.demo", pw, ci)
	ae, ok := apperr.As(err)
	if !ok || ae.Code != "login_locked" || ae.RetryAfter <= 0 {
		t.Fatalf("err = %v, want login_locked with retry", err)
	}
	// Another IP is not affected.
	if _, err := e.Svc.Login(ctx, "viewer.demo", pw, usecase.ClientInfo{IP: "10.0.0.9"}); err != nil {
		t.Fatalf("other ip: %v", err)
	}
}

func TestSuccessResetsFailureCount(t *testing.T) {
	e := authtest.NewEnv()
	e.AddUser("viewer.demo", domain.RoleViewer, pw)
	for i := 0; i < 4; i++ {
		_, _ = e.Svc.Login(ctx, "viewer.demo", "nope-nope-nope", ci)
	}
	if _, err := e.Svc.Login(ctx, "viewer.demo", pw, ci); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		_, _ = e.Svc.Login(ctx, "viewer.demo", "nope-nope-nope", ci)
	}
	if _, err := e.Svc.Login(ctx, "viewer.demo", pw, ci); err != nil {
		t.Fatalf("should not be locked after reset: %v", err)
	}
}

func TestRefreshRotates(t *testing.T) {
	e := authtest.NewEnv()
	u := e.AddUser("operator.demo", domain.RoleOperator, pw)
	s1, _ := e.Svc.Login(ctx, "operator.demo", pw, ci)

	e.Advance(10 * time.Minute)
	s2, err := e.Svc.Refresh(ctx, s1.RefreshToken, ci)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if s2.RefreshToken == s1.RefreshToken {
		t.Fatal("refresh token not rotated")
	}
	if e.Tokens.Active(u.ID) != 1 {
		t.Fatalf("active tokens = %d, want 1", e.Tokens.Active(u.ID))
	}
}

func TestRefreshReuseRevokesEverything(t *testing.T) {
	e := authtest.NewEnv()
	u := e.AddUser("operator.demo", domain.RoleOperator, pw)
	s1, _ := e.Svc.Login(ctx, "operator.demo", pw, ci)
	s2, _ := e.Svc.Refresh(ctx, s1.RefreshToken, ci)

	// The old token shows up again: someone copied it.
	if _, err := e.Svc.Refresh(ctx, s1.RefreshToken, ci); !errors.Is(err, domain.ErrTokenInvalid) {
		t.Fatalf("reuse err = %v", err)
	}
	if e.Tokens.Active(u.ID) != 0 {
		t.Fatal("reuse did not revoke all sessions")
	}
	if _, err := e.Svc.Refresh(ctx, s2.RefreshToken, ci); !errors.Is(err, domain.ErrTokenInvalid) {
		t.Fatalf("legit token should be dead too, err = %v", err)
	}
	if !slices.Contains(e.Audit.Actions(), audit.ActionRefreshReuse) {
		t.Fatalf("audit = %v", e.Audit.Actions())
	}
}

func TestRefreshExpiredAndDisabled(t *testing.T) {
	e := authtest.NewEnv()
	u := e.AddUser("operator.demo", domain.RoleOperator, pw)
	s, _ := e.Svc.Login(ctx, "operator.demo", pw, ci)

	e.Advance(7*24*time.Hour + time.Second)
	if _, err := e.Svc.Refresh(ctx, s.RefreshToken, ci); !errors.Is(err, domain.ErrTokenInvalid) {
		t.Fatalf("expired: %v", err)
	}

	e.Now = e.Now.Add(-7 * 24 * time.Hour)
	s, _ = e.Svc.Login(ctx, "operator.demo", pw, ci)
	u.Disabled = true
	_, _ = e.Users.Update(ctx, u)
	if _, err := e.Svc.Refresh(ctx, s.RefreshToken, ci); !errors.Is(err, domain.ErrTokenInvalid) {
		t.Fatalf("disabled: %v", err)
	}
	if _, err := e.Svc.Refresh(ctx, "", ci); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("empty: %v", err)
	}
}

func TestLogoutRevokes(t *testing.T) {
	e := authtest.NewEnv()
	u := e.AddUser("viewer.demo", domain.RoleViewer, pw)
	s, _ := e.Svc.Login(ctx, "viewer.demo", pw, ci)
	if err := e.Svc.Logout(ctx, s.RefreshToken, ci); err != nil {
		t.Fatal(err)
	}
	if e.Tokens.Active(u.ID) != 0 {
		t.Fatal("token still active")
	}
	if err := e.Svc.Logout(ctx, "garbage", ci); err != nil {
		t.Fatalf("unknown token should be a no-op: %v", err)
	}
}

func TestUserManagementRequiresAdmin(t *testing.T) {
	e := authtest.NewEnv()
	op := e.AddUser("operator.demo", domain.RoleOperator, pw)
	p := adminOf(op)

	if _, err := e.Svc.ListUsers(ctx, p); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("list: %v", err)
	}
	if _, err := e.Svc.CreateUser(ctx, p, usecase.CreateUserInput{Username: "x.y", DisplayName: "x", Role: domain.RoleAdmin, Password: pw}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("create: %v", err)
	}
	r := domain.RoleAdmin
	if _, err := e.Svc.UpdateUser(ctx, p, op.ID, usecase.UpdateUserInput{Role: &r}); !errors.Is(err, domain.ErrForbidden) {
		t.Errorf("self-promote: %v", err)
	}
}

func TestCreateUserValidation(t *testing.T) {
	e := authtest.NewEnv()
	p := adminOf(e.AddUser("admin.demo", domain.RoleAdmin, pw))
	ok := usecase.CreateUserInput{Username: "Pilot.One", DisplayName: "นักบิน 1", Role: domain.RoleViewer, Password: pw}

	u, err := e.Svc.CreateUser(ctx, p, ok)
	if err != nil {
		t.Fatal(err)
	}
	if u.Username != "pilot.one" || u.PasswordHash == "" || u.PasswordHash == pw {
		t.Fatalf("bad user %+v", u)
	}
	if _, err := e.Svc.CreateUser(ctx, p, ok); !errors.Is(err, domain.ErrUsernameTaken) {
		t.Errorf("duplicate: %v", err)
	}

	bad := []usecase.CreateUserInput{
		{Username: "ab", DisplayName: "x", Role: domain.RoleViewer, Password: pw},
		{Username: "has space", DisplayName: "x", Role: domain.RoleViewer, Password: pw},
		{Username: "ok.name", DisplayName: "", Role: domain.RoleViewer, Password: pw},
		{Username: "ok.name", DisplayName: "x", Role: "root", Password: pw},
		{Username: "ok.name", DisplayName: "x", Role: domain.RoleViewer, Password: "short"},
	}
	for i, in := range bad {
		_, err := e.Svc.CreateUser(ctx, p, in)
		if ae, ok := apperr.As(err); !ok || ae.Kind != apperr.Invalid {
			t.Errorf("case %d: err = %v, want invalid", i, err)
		}
	}
}

func TestUpdateUserRevokesSessionsAndBlocksSelfLockout(t *testing.T) {
	e := authtest.NewEnv()
	admin := e.AddUser("admin.demo", domain.RoleAdmin, pw)
	p := adminOf(admin)
	op := e.AddUser("operator.demo", domain.RoleOperator, pw)
	_, _ = e.Svc.Login(ctx, "operator.demo", pw, ci)

	viewer := domain.RoleViewer
	u, err := e.Svc.UpdateUser(ctx, p, op.ID, usecase.UpdateUserInput{Role: &viewer})
	if err != nil || u.Role != domain.RoleViewer {
		t.Fatalf("demote: %+v %v", u, err)
	}
	if e.Tokens.Active(op.ID) != 0 {
		t.Fatal("role change should revoke refresh tokens")
	}

	yes := true
	if _, err := e.Svc.UpdateUser(ctx, p, admin.ID, usecase.UpdateUserInput{Disabled: &yes}); !errors.Is(err, domain.ErrSelfLockout) {
		t.Errorf("self disable: %v", err)
	}
	if _, err := e.Svc.UpdateUser(ctx, p, admin.ID, usecase.UpdateUserInput{Role: &viewer}); !errors.Is(err, domain.ErrSelfLockout) {
		t.Errorf("self demote: %v", err)
	}
	if _, err := e.Svc.UpdateUser(ctx, p, "no-such-id", usecase.UpdateUserInput{Disabled: &yes}); !errors.Is(err, domain.ErrUserNotFound) {
		t.Errorf("missing: %v", err)
	}

	newPw := "another-long-password"
	if _, err := e.Svc.UpdateUser(ctx, p, op.ID, usecase.UpdateUserInput{Password: &newPw}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Svc.Login(ctx, "operator.demo", newPw, ci); err != nil {
		t.Fatalf("login with new password: %v", err)
	}
}

func TestMeRejectsDisabledUser(t *testing.T) {
	e := authtest.NewEnv()
	u := e.AddUser("viewer.demo", domain.RoleViewer, pw)
	if _, err := e.Svc.Me(ctx, domain.Principal{UserID: u.ID}); err != nil {
		t.Fatal(err)
	}
	u.Disabled = true
	_, _ = e.Users.Update(ctx, u)
	if _, err := e.Svc.Me(ctx, domain.Principal{UserID: u.ID}); !errors.Is(err, domain.ErrTokenInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func TestBootstrapAdmin(t *testing.T) {
	e := authtest.NewEnv()
	if _, err := e.Svc.EnsureBootstrapAdmin(ctx, "admin", ""); err == nil {
		t.Fatal("empty password on empty table should fail")
	}
	created, err := e.Svc.EnsureBootstrapAdmin(ctx, "admin", pw)
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	created, err = e.Svc.EnsureBootstrapAdmin(ctx, "admin", pw)
	if err != nil || created {
		t.Fatalf("second call: created=%v err=%v", created, err)
	}
	if _, err := e.Svc.Login(ctx, "admin", pw, ci); err != nil {
		t.Fatal(err)
	}
}

func TestIPLimiterStopsSprayAcrossUsernames(t *testing.T) {
	e := authtest.NewEnv() // IPLimiter.Max = 20
	e.AddUser("viewer.demo", domain.RoleViewer, pw)
	e.AddUser("operator.demo", domain.RoleOperator, pw)

	// A correct login in the middle must not reset the per-IP counter.
	for i := 0; i < 10; i++ {
		_, _ = e.Svc.Login(ctx, "user"+string(rune('a'+i)), "guess-guess-guess", ci)
	}
	if _, err := e.Svc.Login(ctx, "operator.demo", pw, ci); err != nil {
		t.Fatalf("login mid-spray: %v", err)
	}
	for i := 0; i < 10; i++ {
		_, _ = e.Svc.Login(ctx, "other"+string(rune('a'+i)), "guess-guess-guess", ci)
	}
	_, err := e.Svc.Login(ctx, "viewer.demo", pw, ci)
	if ae, ok := apperr.As(err); !ok || ae.Code != "login_locked" {
		t.Fatalf("err = %v, want login_locked for the IP", err)
	}
	if _, err := e.Svc.Login(ctx, "viewer.demo", pw, usecase.ClientInfo{IP: "10.0.0.9"}); err != nil {
		t.Fatalf("other ip: %v", err)
	}
}

func TestLastActiveAdminIsKept(t *testing.T) {
	e := authtest.NewEnv()
	a := e.AddUser("admin.a", domain.RoleAdmin, pw)
	b := e.AddUser("admin.b", domain.RoleAdmin, pw)

	// a is disabled by someone else while a's access token is still valid.
	a.Disabled = true
	_, _ = e.Users.Update(ctx, a)

	viewer, yes := domain.RoleViewer, true
	if _, err := e.Svc.UpdateUser(ctx, adminOf(a), b.ID, usecase.UpdateUserInput{Role: &viewer}); !errors.Is(err, domain.ErrLastAdmin) {
		t.Fatalf("demote last admin: %v", err)
	}
	if _, err := e.Svc.UpdateUser(ctx, adminOf(a), b.ID, usecase.UpdateUserInput{Disabled: &yes}); !errors.Is(err, domain.ErrLastAdmin) {
		t.Fatalf("disable last admin: %v", err)
	}
	got, _ := e.Users.GetByID(ctx, b.ID)
	if got.Role != domain.RoleAdmin || got.Disabled {
		t.Fatalf("b changed: %+v", got)
	}
	// Other changes to the last admin still work.
	dn := "หัวหน้า"
	if u, err := e.Svc.UpdateUser(ctx, adminOf(a), b.ID, usecase.UpdateUserInput{DisplayName: &dn}); err != nil || u.DisplayName != dn {
		t.Fatalf("rename: %+v %v", u, err)
	}
}

func TestSessionEndCutsAccessTokens(t *testing.T) {
	e := authtest.NewEnv()
	p := adminOf(e.AddUser("admin.demo", domain.RoleAdmin, pw))
	op := e.AddUser("operator.demo", domain.RoleOperator, pw)
	s, _ := e.Svc.Login(ctx, "operator.demo", pw, ci)

	e.Advance(2 * time.Minute)
	if _, err := e.Issuer.Verify(ctx, s.AccessToken); err != nil {
		t.Fatalf("before change: %v", err)
	}
	yes := true
	if _, err := e.Svc.UpdateUser(ctx, p, op.ID, usecase.UpdateUserInput{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Issuer.Verify(ctx, s.AccessToken); !errors.Is(err, domain.ErrTokenInvalid) {
		t.Fatalf("after disable: %v, want token_invalid", err)
	}

	// Re-enabled: a new login gets a working token again.
	no := false
	_, _ = e.Svc.UpdateUser(ctx, p, op.ID, usecase.UpdateUserInput{Disabled: &no})
	e.Advance(time.Second)
	s2, err := e.Svc.Login(ctx, "operator.demo", pw, ci)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Issuer.Verify(ctx, s2.AccessToken); err != nil {
		t.Fatalf("new token: %v", err)
	}

	// A display-name change does not end sessions.
	dn := "นักบิน"
	_, _ = e.Svc.UpdateUser(ctx, p, op.ID, usecase.UpdateUserInput{DisplayName: &dn})
	e.Advance(time.Second)
	if _, err := e.Issuer.Verify(ctx, s2.AccessToken); err != nil {
		t.Fatalf("after rename: %v", err)
	}
}

type busyHasher struct{ usecase.PasswordHasher }

func (busyHasher) Verify(string, string) (bool, error) { return false, domain.ErrBusy }

func TestBusyHasherIsNotAFailedLogin(t *testing.T) {
	e := authtest.NewEnv()
	svc, err := usecase.New(usecase.Deps{
		Users: e.Users, Tokens: e.Tokens, Limiter: e.Limiter, IPLimiter: e.IPLimiter,
		Hasher: busyHasher{e.Svc.Hasher}, Issuer: e.Issuer, RefreshTTL: time.Hour, Now: func() time.Time { return e.Now },
	})
	if err != nil {
		t.Fatal(err)
	}
	e.AddUser("viewer.demo", domain.RoleViewer, pw)
	for _, name := range []string{"viewer.demo", "nobody"} {
		if _, err := svc.Login(ctx, name, pw, ci); !errors.Is(err, domain.ErrBusy) {
			t.Errorf("%s: err = %v, want server_busy", name, err)
		}
	}
	if len(e.Limiter.Fails) != 0 || len(e.IPLimiter.Fails) != 0 {
		t.Fatalf("busy counted as failure: %v %v", e.Limiter.Fails, e.IPLimiter.Fails)
	}
}
