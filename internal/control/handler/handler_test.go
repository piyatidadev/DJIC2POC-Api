package handler

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/control"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

// AT-17: a viewer gets 403 on every control route.
func TestOperatorsOnly(t *testing.T) {
	iss := token.NewIssuer([]byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, nil)
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	// A service without sessions: an operator gets as far as 404.
	New(control.New(control.Deps{}), iss).Register(app.Group("/api/v1"))

	const target = `{"lat":13.75,"lng":100.5,"height_agl":50,"max_speed":5}`
	for _, r := range [][2]string{
		{"DELETE", "/x"}, {"POST", "/x/check"}, {"POST", "/x/flyto"}, {"PUT", "/x/flyto"}, {"POST", "/x/flyto/stop"},
		{"POST", "/x/takeoff"}, {"POST", "/x/rth"}, {"POST", "/x/rth/cancel"}, {"POST", "/x/camera"}, {"POST", ""},
	} {
		for role, want := range map[domain.Role]int{"": 401, domain.RoleViewer: 403, domain.RoleOperator: 404} {
			if r[1] == "" && role == domain.RoleOperator {
				want = 400 // the body names no aircraft
			}
			req := httptest.NewRequest(r[0], "/api/v1/control/sessions"+r[1], strings.NewReader(target))
			req.Header.Set("Content-Type", "application/json")
			if role != "" {
				tok, _, err := iss.Issue(domain.User{ID: "u1", Username: "someone", Role: role})
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			res, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != want {
				t.Errorf("%s %s as %q: %d, want %d", r[0], r[1], role, res.StatusCode, want)
			}
		}
	}
}

type keepActor struct {
	Service
	got []control.Actor
}

func (k *keepActor) Release(_ context.Context, _ string, by control.Actor) error {
	k.got = append(k.got, by)
	return nil
}

// The service writes the audit entry after the request; the next request on
// the proxy's connection must not change the address in it.
func TestActorOutlivesRequest(t *testing.T) {
	iss := token.NewIssuer([]byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, nil)
	app := fiber.New(fiber.Config{
		DisableStartupMessage: true, ProxyHeader: fiber.HeaderXForwardedFor, EnableIPValidation: true,
		EnableTrustedProxyCheck: true, TrustedProxies: []string{"127.0.0.1"},
	})
	svc := &keepActor{}
	New(svc, iss).Register(app.Group("/api/v1"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.Shutdown() }()

	tok, _, err := iss.Issue(domain.User{ID: "u1", Username: "op", Role: domain.RoleOperator})
	if err != nil {
		t.Fatal(err)
	}
	for _, ip := range []string{"10.1.1.1", "10.2.2.2"} {
		req, _ := http.NewRequest(http.MethodDelete, "http://"+ln.Addr().String()+"/api/v1/control/sessions/x", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Forwarded-For", ip)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	if len(svc.got) != 2 || svc.got[0].IP != "10.1.1.1" {
		t.Fatalf("%+v", svc.got)
	}
}
