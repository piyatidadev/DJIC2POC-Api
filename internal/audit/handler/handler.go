// Package handler exposes the audit log over HTTP under /api/v1 (admin only).
package handler

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
)

// Store is the audit log reader (audit.PGRecorder).
type Store interface {
	Search(ctx context.Context, f audit.Filter) ([]audit.Row, error)
}

const (
	limitDefault = 50
	limitMax     = 200
)

type Handler struct {
	store  Store
	issuer *token.Issuer
}

func New(store Store, iss *token.Issuer) *Handler { return &Handler{store: store, issuer: iss} }

// Register mounts the route on the /api/v1 router.
func (h *Handler) Register(r fiber.Router) {
	r.Get("/audit", middleware.RequireAuth(h.issuer), middleware.RequireRole(domain.RoleAdmin), h.search)
}

// search reads ?from=&to=&user=&type=&limit=&cursor=; the cursor is the last row's id.
func (h *Handler) search(c *fiber.Ctx) error {
	f := audit.Filter{
		Username: strings.ToLower(strings.TrimSpace(c.Query("user"))),
		Type:     c.Query("type"),
		Limit:    limitDefault,
	}
	if !audit.ValidType(f.Type) {
		return domain.ErrInvalid("type ต้องเป็น auth, user, fleet, alert, zone, live, control หรือ denied")
	}
	var err error
	if f.From, err = parseTime(c, "from"); err != nil {
		return err
	}
	if f.To, err = parseTime(c, "to"); err != nil {
		return err
	}
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return domain.ErrInvalid("limit ต้องเป็นจำนวนเต็มบวก")
		}
		f.Limit = min(n, limitMax)
	}
	if v := c.Query("cursor"); v != "" {
		if f.After, err = strconv.ParseInt(v, 10, 64); err != nil || f.After < 1 {
			return domain.ErrInvalid("cursor ไม่ถูกต้อง")
		}
	}
	limit := f.Limit
	f.Limit++ // one more row tells whether there is a next page
	items, err := h.store.Search(c.UserContext(), f)
	if err != nil {
		return err
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		s := strconv.FormatInt(items[limit-1].ID, 10)
		next = &s
	}
	return c.JSON(fiber.Map{"items": items, "next_cursor": next})
}

func parseTime(c *fiber.Ctx, key string) (*time.Time, error) {
	v := c.Query(key)
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return nil, domain.ErrInvalid(key + " ต้องเป็นเวลาแบบ RFC 3339 เช่น 2026-12-21T00:00:00+07:00")
	}
	return &t, nil
}
