package handler_test

import (
	"bytes"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/authtest"
	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	fleetdomain "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/mediatest"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/thumb"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

const ws = "f307e8fb-6498-4ec8-a119-90bb831ce5fd"

type env struct {
	app    *fiber.App
	issuer *token.Issuer
	obj    *mediatest.Objects
	status fleetdomain.Status
}

func newEnv() *env {
	e := &env{issuer: token.NewIssuer([]byte(authtest.TestKey), time.Hour, nil), obj: mediatest.NewObjects(),
		status: fleetdomain.StatusActive}
	svc := usecase.New(usecase.Deps{
		Store: mediatest.NewStore(), Objects: e.obj, Devices: mediatest.Devices{"AC1SN0001": true},
		Thumb: thumb.Make, Log: zerolog.Nop(), WorkspaceID: ws,
	})
	e.app = fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	h := handler.New(svc, e.issuer)
	h.Register(e.app.Group("/api/v1"))
	// Stand-in for fleet's RequirePilot: token "good" is controller RC1.
	h.RegisterPilot(e.app, handler.PilotAuth{
		Require: func(c *fiber.Ctx) error {
			if c.Get("X-Auth-Token") != "good" {
				return apperr.New(apperr.Unauthorized, "pilot_token_invalid", "bad token")
			}
			c.Locals("p", fleetdomain.PilotPrincipal{RCSN: "RC1", WorkspaceID: ws, Status: e.status})
			return c.Next()
		},
		Get: func(c *fiber.Ctx) (fleetdomain.PilotPrincipal, bool) {
			p, ok := c.Locals("p").(fleetdomain.PilotPrincipal)
			return p, ok
		},
	})
	return e
}

func (e *env) do(t *testing.T, method, path, body string, hdr map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := e.app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return res, m
}

func (e *env) viewer(t *testing.T) map[string]string {
	t.Helper()
	tok, _, err := e.issuer.Issue(authdomain.User{ID: "11111111-1111-1111-1111-111111111111", Username: "v", Role: authdomain.RoleViewer})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"Authorization": "Bearer " + tok}
}

var pilot = map[string]string{"X-Auth-Token": "good"}

func TestPilotUploadFlow(t *testing.T) {
	e := newEnv()
	base := "/media/api/v1/workspaces/" + ws

	if r, _ := e.do(t, "POST", "/storage/api/v1/workspaces/"+ws+"/sts", "", nil); r.StatusCode != 401 {
		t.Fatalf("sts without token: %d", r.StatusCode)
	}
	r, m := e.do(t, "POST", "/storage/api/v1/workspaces/"+ws+"/sts", "", pilot)
	data, _ := m["data"].(map[string]any)
	if r.StatusCode != 200 || m["code"] != 0.0 || data["object_key_prefix"] != "ws/"+ws+"/RC1" || data["provider"] != "minio" {
		t.Fatalf("sts: %d %v", r.StatusCode, m)
	}

	_, m = e.do(t, "POST", base+"/fast-upload", `{"fingerprint":"fp1"}`, pilot)
	if m["code"] == 0.0 {
		t.Fatal("fast-upload claims an unknown file exists")
	}

	key := "ws/" + ws + "/RC1/DJI_20261221120000_0001_Z.JPG"
	var img bytes.Buffer
	_ = jpeg.Encode(&img, image.NewRGBA(image.Rect(0, 0, 64, 48)), nil)
	e.obj.Data["c2-media/"+key] = img.Bytes()
	body := `{"object_key":"` + key + `","name":"DJI_20261221120000_0001_Z.JPG","fingerprint":"fp1",
		"ext":{"sn":"AC1SN0001","tinny_fingerprint":"t1"},
		"metadata":{"created_time":"2026-12-21T12:00:00+07:00","shoot_position":{"lat":13.7,"lng":100.5}}}`
	r, m = e.do(t, "POST", base+"/upload-callback", body, pilot)
	if r.StatusCode != 200 || m["code"] != 0.0 {
		t.Fatalf("callback: %d %v", r.StatusCode, m)
	}
	_, m = e.do(t, "POST", base+"/fast-upload", `{"fingerprint":"fp1"}`, pilot)
	if m["code"] != 0.0 {
		t.Fatal("fast-upload misses a stored file")
	}
	_, m = e.do(t, "POST", base+"/files/tiny-fingerprints", `{"tiny_fingerprints":["t1","t2"]}`, pilot)
	if fps := m["data"].(map[string]any)["tiny_fingerprints"].([]any); len(fps) != 1 || fps[0] != "t1" {
		t.Fatalf("tiny: %v", m)
	}

	// The web console sees it, with every role.
	r, m = e.do(t, "GET", "/api/v1/media?lens=zoom&aircraft_sn=AC1SN0001", "", e.viewer(t))
	items, _ := m["items"].([]any)
	if r.StatusCode != 200 || len(items) != 1 {
		t.Fatalf("list: %d %v", r.StatusCode, m)
	}
	id := items[0].(map[string]any)["id"].(string)
	r, m = e.do(t, "GET", "/api/v1/media/"+id, "", e.viewer(t))
	if r.StatusCode != 200 || m["download_url"] == nil || m["lat"] != 13.7 {
		t.Fatalf("get: %d %v", r.StatusCode, m)
	}
	r, m = e.do(t, "GET", "/api/v1/media/points?bbox=100,13,101,14", "", e.viewer(t))
	if r.StatusCode != 200 || len(m["items"].([]any)) != 1 {
		t.Fatalf("points: %d %v", r.StatusCode, m)
	}
	if r, _ := e.do(t, "GET", "/api/v1/media/facets", "", e.viewer(t)); r.StatusCode != 200 {
		t.Fatalf("facets: %d", r.StatusCode)
	}
}

func TestPendingControllerCannotUpload(t *testing.T) {
	e := newEnv()
	e.status = fleetdomain.StatusPending
	if r, _ := e.do(t, "POST", "/storage/api/v1/workspaces/"+ws+"/sts", "", pilot); r.StatusCode != 403 {
		t.Fatalf("pending sts: %d", r.StatusCode)
	}
}

func TestWebNeedsLoginAndValidatesQuery(t *testing.T) {
	e := newEnv()
	if r, _ := e.do(t, "GET", "/api/v1/media", "", nil); r.StatusCode != 401 {
		t.Fatalf("no token: %d", r.StatusCode)
	}
	for _, q := range []string{
		"lens=fisheye", "from=yesterday", "bbox=1,2,3", "bbox=a,b,c,d", "limit=0", "cursor=!!",
		"aircraft_sn=bad sn", "from=2026-12-21T10:00:00Z&to=2026-12-21T09:00:00Z", "kind=gif",
	} {
		if r, _ := e.do(t, "GET", "/api/v1/media?"+strings.ReplaceAll(q, " ", "%20"), "", e.viewer(t)); r.StatusCode != 400 {
			t.Errorf("%s: %d", q, r.StatusCode)
		}
	}
	if r, _ := e.do(t, "GET", "/api/v1/media/not-a-uuid", "", e.viewer(t)); r.StatusCode != 404 {
		t.Fatalf("bad id: %d", r.StatusCode)
	}
}
