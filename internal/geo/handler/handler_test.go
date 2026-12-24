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
	"gitlab.com/djic2poc/djic2poc-api/internal/geo"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

const id = "5f2b7c1e-0000-4000-8000-000000000001"

type fake struct {
	calls  int
	edit   geo.Edit
	audits []audit.Entry
}

func (f *fake) List(context.Context) ([]geo.Zone, error) { return []geo.Zone{{ID: id}}, nil }

func (f *fake) Create(_ context.Context, name, kind string, geom geo.Polygon, _ string) (geo.Zone, error) {
	f.calls++
	return geo.Zone{ID: id, Name: name, Kind: kind, Geom: geom, Active: true}, nil
}

func (f *fake) Update(_ context.Context, zid string, e geo.Edit) (geo.Zone, error) {
	f.calls++
	f.edit = e
	return geo.Zone{ID: zid, Name: "A"}, nil
}

func (f *fake) Delete(_ context.Context, zid string) (geo.Zone, error) {
	f.calls++
	if zid != id {
		return geo.Zone{}, geo.ErrNotFound
	}
	return geo.Zone{ID: id, Name: "A"}, nil
}

func (f *fake) Record(_ context.Context, e audit.Entry) error {
	f.audits = append(f.audits, e)
	return nil
}

func TestZones(t *testing.T) {
	f := &fake{}
	iss := token.NewIssuer([]byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, nil)
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	New(f, f, iss, zerolog.Nop()).Register(app.Group("/api/v1"))
	call := func(role domain.Role, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/zones"+path, strings.NewReader(body))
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
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	const zone = `{"name":"A","kind":"allow","geom":{"type":"Polygon","coordinates":[[[100,14],[101,14],[101,15],[100,14]]]}}`

	for _, r := range []struct{ method, path string }{
		{http.MethodGet, ""}, {http.MethodPost, ""}, {http.MethodPatch, "/" + id}, {http.MethodDelete, "/" + id},
	} {
		if code, _ := call("", r.method, r.path, zone); code != 401 {
			t.Errorf("%s no token: %d", r.method, code)
		}
		if r.method == http.MethodGet {
			continue // every role reads
		}
		if code, _ := call(domain.RoleOperator, r.method, r.path, zone); code != 403 {
			t.Errorf("%s operator: %d", r.method, code)
		}
	}

	for _, r := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, "", `{`, 400},
		{http.MethodPost, "", `{"name":"A","kind":"allow"}`, 400},
		{http.MethodPost, "", strings.Replace(zone, "allow", "x", 1), 400},
		{http.MethodPatch, "/" + id, `{}`, 400},
		{http.MethodPatch, "/" + id, `{"name":""}`, 400},
		{http.MethodPatch, "/x", `{"active":false}`, 404},
		{http.MethodDelete, "/x", "", 404},
	} {
		if code, body := call(domain.RoleAdmin, r.method, r.path, r.body); code != r.want {
			t.Errorf("%s %s %s: %d %s", r.method, r.path, r.body, code, body)
		}
	}
	if f.calls != 0 || len(f.audits) != 0 {
		t.Fatalf("refused requests reached the store: %d calls, %+v", f.calls, f.audits)
	}

	if code, body := call(domain.RoleViewer, http.MethodGet, "", ""); code != 200 || !strings.Contains(body, `"items":[{"id":"`+id) {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, body := call(domain.RoleAdmin, http.MethodPost, "", zone); code != 201 || !strings.Contains(body, `"active":true`) {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, _ := call(domain.RoleAdmin, http.MethodPatch, "/"+id, `{"active":false}`); code != 200 ||
		f.edit.Active == nil || *f.edit.Active || f.edit.Name != nil || f.edit.Geom != nil {
		t.Fatalf("update: %d %+v", code, f.edit)
	}
	if code, _ := call(domain.RoleAdmin, http.MethodDelete, "/"+id, ""); code != 204 {
		t.Fatalf("delete: %d", code)
	}
	if len(f.audits) != 3 || f.audits[0].Action != audit.ActionZoneCreate || f.audits[2].Action != audit.ActionZoneDelete ||
		f.audits[1].Detail["active"] != false || f.audits[1].Detail["zone_id"] != id || f.audits[1].Target != "A" {
		t.Fatalf("audit: %+v", f.audits)
	}
}
