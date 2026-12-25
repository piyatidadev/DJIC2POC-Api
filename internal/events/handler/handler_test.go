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
	"gitlab.com/djic2poc/djic2poc-api/internal/events"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

type fake struct {
	filter events.Filter
	acked  bool
	upTo   int64
	level  *int
	audits []audit.Entry
}

func (f *fake) List(_ context.Context, q events.Filter) ([]events.Alert, error) {
	f.filter = q
	all := []events.Alert{{ID: 9}, {ID: 8}}
	return all[:min(q.Limit, len(all))], nil
}

func (f *fake) Ack(_ context.Context, id int64, _ string) (string, bool, error) {
	if id != 9 {
		return "", false, events.ErrNotFound
	}
	first := !f.acked
	f.acked = true
	return "SN1", first, nil
}

func (f *fake) AckAll(_ context.Context, upTo int64, level *int, _ string) (int64, error) {
	first := f.upTo == 0
	f.upTo, f.level = upTo, level
	if first {
		return 2, nil
	}
	return 0, nil
}

func (f *fake) Record(_ context.Context, e audit.Entry) error {
	f.audits = append(f.audits, e)
	return nil
}

func TestAlerts(t *testing.T) {
	f := &fake{}
	iss := token.NewIssuer([]byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, nil)
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	New(f, f, iss, zerolog.Nop()).Register(app.Group("/api/v1"))
	call := func(role domain.Role, method, path string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/alerts"+path, nil)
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

	if code, _ := call("", http.MethodGet, ""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	code, body := call(domain.RoleViewer, http.MethodGet, "?level=0&unacked=true&limit=1&cursor=20")
	if code != 200 || !strings.Contains(body, `"next_cursor":"9"`) || f.filter.Level == nil || *f.filter.Level != 0 || !f.filter.Unacked || f.filter.After != 20 {
		t.Fatalf("%d %s %+v", code, body, f.filter)
	}
	if code, body = call(domain.RoleViewer, http.MethodGet, "?limit=9999"); code != 200 || f.filter.Level != nil || f.filter.Unacked ||
		f.filter.Limit != limitMax+1 || !strings.Contains(body, `"next_cursor":null`) {
		t.Fatalf("%d %s %+v", code, body, f.filter)
	}
	for _, q := range []string{"level=3", "level=x", "unacked=x", "limit=0", "cursor=x", "cursor=-1"} {
		if code, _ := call(domain.RoleViewer, http.MethodGet, "?"+q); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}

	if code, _ := call(domain.RoleViewer, http.MethodPost, "/9/ack"); code != 403 || f.acked {
		t.Fatalf("viewer ack: %d", code)
	}
	for range 2 { // the second one changes nothing and is not audited
		if code, _ := call(domain.RoleOperator, http.MethodPost, "/9/ack"); code != 204 {
			t.Fatalf("ack: %d", code)
		}
	}
	if len(f.audits) != 1 || f.audits[0].Action != audit.ActionAlertAck || f.audits[0].Target != "SN1" {
		t.Fatalf("audit: %+v", f.audits)
	}
	for _, id := range []string{"7", "x"} {
		if code, _ := call(domain.RoleOperator, http.MethodPost, "/"+id+"/ack"); code != 404 {
			t.Errorf("%s: %d", id, code)
		}
	}

	if code, _ := call(domain.RoleViewer, http.MethodPost, "/ack?up_to=9"); code != 403 || f.upTo != 0 {
		t.Fatalf("viewer ack all: %d", code)
	}
	for _, q := range []string{"", "?up_to=0", "?up_to=x", "?up_to=9&level=3"} {
		if code, _ := call(domain.RoleOperator, http.MethodPost, "/ack"+q); code != 400 || f.upTo != 0 {
			t.Errorf("ack all %q: %d", q, code)
		}
	}
	for range 2 { // the second one finds nothing and is not audited
		if code, _ := call(domain.RoleOperator, http.MethodPost, "/ack?up_to=9&level=2"); code != 204 || f.upTo != 9 || f.level == nil || *f.level != 2 {
			t.Fatalf("ack all: %d %+v", code, f)
		}
	}
	if len(f.audits) != 2 || f.audits[1].Action != audit.ActionAlertAck || f.audits[1].Detail["count"] != int64(2) {
		t.Fatalf("ack all audit: %+v", f.audits)
	}
}
