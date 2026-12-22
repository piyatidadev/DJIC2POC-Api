package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/authtest"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

const pw = "correct-horse-battery"

func newApp(e *authtest.Env) *fiber.App {
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	handler.New(e.Svc, e.Issuer, true).Register(app.Group("/api/v1"))
	return app
}

func do(t *testing.T, app *fiber.App, method, path, body, bearer string, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	res, err := app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func decode[T any](t *testing.T, r *http.Response) T {
	t.Helper()
	var v T
	b, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
	return v
}

func refreshCookie(r *http.Response) *http.Cookie {
	for _, c := range r.Cookies() {
		if c.Name == handler.RefreshCookie {
			return c
		}
	}
	return nil
}

type session struct {
	AccessToken string      `json:"access_token"`
	TokenType   string      `json:"token_type"`
	ExpiresIn   int         `json:"expires_in"`
	User        domain.User `json:"user"`
}

type apiErr struct {
	Error struct{ Code string } `json:"error"`
}

func login(t *testing.T, app *fiber.App, user string) (session, *http.Cookie) {
	t.Helper()
	res := do(t, app, "POST", "/api/v1/auth/login", `{"username":"`+user+`","password":"`+pw+`"}`, "")
	if res.StatusCode != 200 {
		t.Fatalf("login %s: %d", user, res.StatusCode)
	}
	return decode[session](t, res), refreshCookie(res)
}

func TestLoginSetsSecureCookieAndHidesHash(t *testing.T) {
	e := authtest.NewEnv()
	e.AddUser("operator.demo", domain.RoleOperator, pw)
	app := newApp(e)

	res := do(t, app, "POST", "/api/v1/auth/login", `{"username":"operator.demo","password":"`+pw+`"}`, "")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	raw, _ := io.ReadAll(res.Body)
	if strings.Contains(string(raw), "argon2id") || strings.Contains(string(raw), "password") {
		t.Fatalf("response leaks password data: %s", raw)
	}
	c := refreshCookie(res)
	if c == nil || !c.HttpOnly || !c.Secure || c.Path != "/api/v1/auth" || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie = %+v", c)
	}
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("missing Cache-Control: no-store")
	}
}

func TestLoginErrors(t *testing.T) {
	e := authtest.NewEnv()
	e.AddUser("viewer.demo", domain.RoleViewer, pw)
	app := newApp(e)

	res := do(t, app, "POST", "/api/v1/auth/login", `{"username":"viewer.demo","password":"wrong-wrong"}`, "")
	if res.StatusCode != 401 || decode[apiErr](t, res).Error.Code != "invalid_credentials" {
		t.Fatalf("wrong pw: %d", res.StatusCode)
	}
	res = do(t, app, "POST", "/api/v1/auth/login", `not json`, "")
	if res.StatusCode != 400 {
		t.Fatalf("bad json: %d", res.StatusCode)
	}
	for i := 0; i < 5; i++ {
		do(t, app, "POST", "/api/v1/auth/login", `{"username":"viewer.demo","password":"wrong-wrong"}`, "")
	}
	res = do(t, app, "POST", "/api/v1/auth/login", `{"username":"viewer.demo","password":"`+pw+`"}`, "")
	if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Fatalf("locked: %d retry=%q", res.StatusCode, res.Header.Get("Retry-After"))
	}
}

func TestMeRefreshLogoutFlow(t *testing.T) {
	e := authtest.NewEnv()
	e.AddUser("viewer.demo", domain.RoleViewer, pw)
	app := newApp(e)
	s, c := login(t, app, "viewer.demo")

	if res := do(t, app, "GET", "/api/v1/me", "", ""); res.StatusCode != 401 {
		t.Fatalf("me without token: %d", res.StatusCode)
	}
	if res := do(t, app, "GET", "/api/v1/me", "", "not.a.jwt"); res.StatusCode != 401 {
		t.Fatalf("me with junk token: %d", res.StatusCode)
	}
	res := do(t, app, "GET", "/api/v1/me", "", s.AccessToken)
	if res.StatusCode != 200 || decode[domain.User](t, res).Username != "viewer.demo" {
		t.Fatalf("me: %d", res.StatusCode)
	}

	res = do(t, app, "POST", "/api/v1/auth/refresh", "", "", c)
	if res.StatusCode != 200 {
		t.Fatalf("refresh: %d", res.StatusCode)
	}
	c2 := refreshCookie(res)
	if c2 == nil || c2.Value == c.Value {
		t.Fatal("refresh cookie not rotated")
	}

	if res := do(t, app, "POST", "/api/v1/auth/logout", "", "", c2); res.StatusCode != 204 {
		t.Fatalf("logout: %d", res.StatusCode)
	}
	res = do(t, app, "POST", "/api/v1/auth/refresh", "", "", c2)
	if res.StatusCode != 401 {
		t.Fatalf("refresh after logout: %d", res.StatusCode)
	}
	if cl := refreshCookie(res); cl == nil || cl.Value != "" {
		t.Fatal("failed refresh should clear the cookie")
	}
}

// AT-17 style: lower roles get 403 from every admin route.
func TestUserRoutesNeedAdmin(t *testing.T) {
	e := authtest.NewEnv()
	e.AddUser("viewer.demo", domain.RoleViewer, pw)
	e.AddUser("operator.demo", domain.RoleOperator, pw)
	admin := e.AddUser("admin.demo", domain.RoleAdmin, pw)
	app := newApp(e)

	routes := [][3]string{
		{"GET", "/api/v1/users", ""},
		{"POST", "/api/v1/users", `{"username":"new.user","display_name":"n","role":"viewer","password":"` + pw + `"}`},
		{"PATCH", "/api/v1/users/" + admin.ID, `{"disabled":true}`},
	}
	for _, who := range []string{"viewer.demo", "operator.demo"} {
		s, _ := login(t, app, who)
		for _, r := range routes {
			if res := do(t, app, r[0], r[1], r[2], s.AccessToken); res.StatusCode != 403 {
				t.Errorf("%s %s %s: %d, want 403", who, r[0], r[1], res.StatusCode)
			}
		}
	}

	s, _ := login(t, app, "admin.demo")
	res := do(t, app, "POST", "/api/v1/users", routes[1][2], s.AccessToken)
	if res.StatusCode != 201 {
		t.Fatalf("admin create: %d", res.StatusCode)
	}
	created := decode[domain.User](t, res)
	res = do(t, app, "PATCH", "/api/v1/users/"+created.ID, `{"role":"operator"}`, s.AccessToken)
	if res.StatusCode != 200 || decode[domain.User](t, res).Role != domain.RoleOperator {
		t.Fatalf("admin patch: %d", res.StatusCode)
	}
	res = do(t, app, "GET", "/api/v1/users", "", s.AccessToken)
	list := decode[struct{ Items []domain.User }](t, res)
	if len(list.Items) != 4 {
		t.Fatalf("users = %d", len(list.Items))
	}
}

func TestRefreshKeepsCookieOnServerError(t *testing.T) {
	e := authtest.NewEnv()
	e.AddUser("viewer.demo", domain.RoleViewer, pw)
	app := newApp(e)
	_, c := login(t, app, "viewer.demo")

	e.Tokens.Err = errors.New("db down")
	res := do(t, app, "POST", "/api/v1/auth/refresh", "", "", c)
	if res.StatusCode != 500 {
		t.Fatalf("status %d, want 500", res.StatusCode)
	}
	if refreshCookie(res) != nil {
		t.Fatal("a 500 must not clear the refresh cookie")
	}
	e.Tokens.Err = nil
	if res := do(t, app, "POST", "/api/v1/auth/refresh", "", "", c); res.StatusCode != 200 {
		t.Fatalf("refresh after recovery: %d", res.StatusCode)
	}
}

func TestDemotedUsersAccessTokenStopsAtOnce(t *testing.T) {
	e := authtest.NewEnv()
	op := e.AddUser("operator.demo", domain.RoleOperator, pw)
	e.AddUser("admin.demo", domain.RoleAdmin, pw)
	app := newApp(e)
	so, _ := login(t, app, "operator.demo")
	sa, _ := login(t, app, "admin.demo")
	e.Advance(time.Minute)

	if res := do(t, app, "PATCH", "/api/v1/users/"+op.ID, `{"role":"viewer"}`, sa.AccessToken); res.StatusCode != 200 {
		t.Fatalf("demote: %d", res.StatusCode)
	}
	res := do(t, app, "GET", "/api/v1/me", "", so.AccessToken)
	if res.StatusCode != 401 || decode[apiErr](t, res).Error.Code != "token_invalid" {
		t.Fatalf("old token after demote: %d", res.StatusCode)
	}
	// The admin's own token is unaffected.
	if res := do(t, app, "GET", "/api/v1/me", "", sa.AccessToken); res.StatusCode != 200 {
		t.Fatalf("admin me: %d", res.StatusCode)
	}
}

func TestLastAdminConflict(t *testing.T) {
	e := authtest.NewEnv()
	a := e.AddUser("admin.a", domain.RoleAdmin, pw)
	b := e.AddUser("admin.b", domain.RoleAdmin, pw)
	app := newApp(e)
	sa, _ := login(t, app, "admin.a")
	a.Disabled = true
	_, _ = e.Users.Update(context.Background(), a)

	res := do(t, app, "PATCH", "/api/v1/users/"+b.ID, `{"disabled":true}`, sa.AccessToken)
	if res.StatusCode != 409 || decode[apiErr](t, res).Error.Code != "last_admin" {
		t.Fatalf("status %d", res.StatusCode)
	}
}
