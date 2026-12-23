package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

type fakeStore struct{ filter audit.Filter }

func (f *fakeStore) Search(_ context.Context, q audit.Filter) ([]audit.Row, error) {
	f.filter = q
	all := []audit.Row{{ID: 9, Detail: json.RawMessage(`{}`)}, {ID: 8, Detail: json.RawMessage(`{}`)}}
	return all[:min(q.Limit, len(all))], nil
}

func TestSearch(t *testing.T) {
	store := &fakeStore{}
	iss := token.NewIssuer([]byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, nil)
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	New(store, iss).Register(app.Group("/api/v1"))
	get := func(role domain.Role, query string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/audit?"+query, nil)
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

	for role, want := range map[domain.Role]int{"": 401, domain.RoleViewer: 403, domain.RoleOperator: 403, domain.RoleAdmin: 200} {
		if code, body := get(role, ""); code != want {
			t.Errorf("role %q: %d, want %d: %s", role, code, want, body)
		}
	}

	var page struct {
		Items []audit.Row `json:"items"`
		Next  *string     `json:"next_cursor"`
	}
	code, body := get(domain.RoleAdmin, "limit=1&user=Admin&type=denied&from=2026-12-21T00:00:00%2B07:00&to=2026-12-22T00:00:00Z")
	_ = json.Unmarshal([]byte(body), &page)
	f := store.filter
	if code != 200 || len(page.Items) != 1 || page.Next == nil || *page.Next != "9" {
		t.Fatalf("%d %s", code, body)
	}
	if f.Username != "admin" || f.Type != "denied" || f.From == nil || f.From.UTC().Hour() != 17 || f.To == nil {
		t.Fatalf("filter: %+v", f)
	}
	code, body = get(domain.RoleAdmin, "limit=9999&cursor=9")
	_ = json.Unmarshal([]byte(body), &page)
	if code != 200 || page.Next != nil || store.filter.After != 9 || store.filter.Limit != limitMax+1 {
		t.Fatalf("%d %s %+v", code, body, store.filter)
	}
	for _, q := range []string{"limit=0", "cursor=x", "cursor=-1", "type=nope", "from=yesterday", "to=x"} {
		if code, body := get(domain.RoleAdmin, q); code != 400 {
			t.Errorf("%s: %d %s", q, code, body)
		}
	}
}
