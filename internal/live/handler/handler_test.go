package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/live"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

type fake struct {
	quality int
	audits  []string
}

func (f *fake) List(context.Context) ([]live.Stream, error) { return []live.Stream{}, nil }
func (f *fake) Start(_ context.Context, sn string, q int, _, _ string) (live.Stream, error) {
	f.quality = q
	return live.Stream{AircraftSN: sn}, nil
}
func (f *fake) Stop(context.Context, string) error { return nil }
func (f *fake) SetLens(_ context.Context, _, lens string) error {
	if lens != "zoom" {
		return live.ErrLens
	}
	return nil
}
func (f *fake) Play(context.Context, string) (live.PlayURLs, error) {
	return live.PlayURLs{WHEP: "/w"}, nil
}
func (f *fake) Allow(_ context.Context, h live.Hook) (bool, error) { return h.Param == "?ok", nil }
func (f *fake) Record(_ context.Context, e audit.Entry) error {
	f.audits = append(f.audits, e.Action+" "+e.Target)
	return nil
}

func TestRoutes(t *testing.T) {
	f := &fake{}
	iss := token.NewIssuer([]byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, nil)
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	h := New(f, f, iss, zerolog.Nop())
	h.Register(app.Group("/api/v1"))
	h.RegisterHook(app)
	for _, c := range []struct {
		role         domain.Role
		method, path string
		body         string
		code         int
		want         string
	}{
		{"", "GET", "/api/v1/live/streams", "", 401, ""},
		{domain.RoleViewer, "GET", "/api/v1/live/streams", "", 200, `{"items":[]}`},
		{domain.RoleViewer, "POST", "/api/v1/live/streams/x/play", "", 200, `"whep":"/w"`},
		{"", "POST", "/api/v1/live/streams/x/play", "", 401, ""},
		{domain.RoleViewer, "POST", "/api/v1/devices/SN1/live/start", "", 403, ""},
		{domain.RoleViewer, "POST", "/api/v1/devices/SN1/live/stop", "", 403, ""},
		{domain.RoleOperator, "POST", "/api/v1/devices/SN1/live/start", `{"quality":0}`, 201, ""},
		{domain.RoleOperator, "POST", "/api/v1/devices/SN1/live/start", `{`, 400, ""},
		{domain.RoleOperator, "POST", "/api/v1/devices/SN1/live/stop", "", 204, ""},
		{domain.RoleViewer, "PUT", "/api/v1/devices/SN1/live/lens", `{"lens":"zoom"}`, 403, ""},
		{domain.RoleOperator, "PUT", "/api/v1/devices/SN1/live/lens", `{"lens":"zoom"}`, 204, ""},
		{domain.RoleOperator, "PUT", "/api/v1/devices/SN1/live/lens", `{"lens":"x"}`, 400, "invalid_lens"},
		{domain.RoleOperator, "PUT", "/api/v1/devices/SN1/live/lens", `{`, 400, ""},
		{"", "POST", "/internal/srs", `{"param":"?ok"}`, 200, `{"code":0}`},
		{"", "POST", "/internal/srs", `{"param":"?no"}`, 200, `{"code":1}`},
	} {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		req.Header.Set("Content-Type", "application/json")
		if c.role != "" {
			tok, _, err := iss.Issue(domain.User{ID: "u1", Username: "someone", Role: c.role})
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != c.code || !strings.Contains(string(b), c.want) {
			t.Errorf("%s %s %s %s: %d %s", c.role, c.method, c.path, c.body, res.StatusCode, b)
		}
	}
	if f.quality != 0 || strings.Join(f.audits, ",") != "live.start SN1,live.stop SN1,live.lens SN1" {
		t.Errorf("quality %d audits %v", f.quality, f.audits)
	}

	// Without a body the default quality applies.
	tok, _, _ := iss.Issue(domain.User{ID: "u1", Username: "someone", Role: domain.RoleOperator})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/devices/SN1/live/start", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if res, err := app.Test(req); err != nil || res.StatusCode != 201 || f.quality != live.QualityDefault {
		t.Errorf("default quality: %v %d", err, f.quality)
	}
}
