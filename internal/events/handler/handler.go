// Package handler exposes device alerts over HTTP under /api/v1.
package handler

import (
	"context"
	"strconv"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/events"
)

// Store is events.Store.
type Store interface {
	List(ctx context.Context, f events.Filter) ([]events.Alert, error)
	Ack(ctx context.Context, id int64, userID string) (sn string, first bool, err error)
	AckAll(ctx context.Context, upTo int64, level *int, userID string) (int64, error)
}

const (
	limitDefault = 50
	limitMax     = 200
)

type Handler struct {
	store  Store
	audit  audit.Recorder
	issuer *token.Issuer
	log    zerolog.Logger
}

func New(store Store, rec audit.Recorder, iss *token.Issuer, log zerolog.Logger) *Handler {
	return &Handler{store: store, audit: rec, issuer: iss, log: log}
}

// Register mounts the routes on the /api/v1 router. Every role may read;
// operators acknowledge.
func (h *Handler) Register(r fiber.Router) {
	auth := middleware.RequireAuth(h.issuer)
	r.Get("/alerts", auth, h.list)
	r.Post("/alerts/ack", auth, middleware.RequireRole(domain.RoleOperator), h.ackAll)
	r.Post("/alerts/:id/ack", auth, middleware.RequireRole(domain.RoleOperator), h.ack)
}

// level reads ?level=; nil = any.
func level(c *fiber.Ctx) (*int, error) {
	v := c.Query("level")
	if v == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < events.LevelNotice || n > events.LevelWarning {
		return nil, domain.ErrInvalid("level ต้องเป็น 0, 1 หรือ 2")
	}
	return &n, nil
}

// list reads ?level=&unacked=&limit=&cursor=; the cursor is the last row's id.
func (h *Handler) list(c *fiber.Ctx) error {
	lv, err := level(c)
	if err != nil {
		return err
	}
	f := events.Filter{Level: lv, Limit: limitDefault}
	if v := c.Query("unacked"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return domain.ErrInvalid("unacked ต้องเป็น true หรือ false")
		}
		f.Unacked = b
	}
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return domain.ErrInvalid("limit ต้องเป็นจำนวนเต็มบวก")
		}
		f.Limit = min(n, limitMax)
	}
	if v := c.Query("cursor"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			return domain.ErrInvalid("cursor ไม่ถูกต้อง")
		}
		f.After = n
	}
	limit := f.Limit
	f.Limit++ // one more row tells whether there is a next page
	items, err := h.store.List(c.UserContext(), f)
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

func (h *Handler) ack(c *fiber.Ctx) error {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return events.ErrNotFound
	}
	p, _ := middleware.Principal(c)
	sn, first, err := h.store.Ack(c.UserContext(), id, p.UserID)
	if err != nil {
		return err
	}
	if first {
		if err := h.audit.Record(c.UserContext(), audit.Entry{
			UserID: p.UserID, Username: p.Username, Action: audit.ActionAlertAck, Target: sn,
			Detail: map[string]any{"alert_id": id}, IP: c.IP(),
		}); err != nil {
			h.log.Error().Err(err).Str("action", audit.ActionAlertAck).Msg("audit write failed")
		}
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// ackAll reads ?up_to=&level=; up_to is the newest alert the user saw.
func (h *Handler) ackAll(c *fiber.Ctx) error {
	upTo, err := strconv.ParseInt(c.Query("up_to"), 10, 64)
	if err != nil || upTo < 1 {
		return domain.ErrInvalid("up_to ไม่ถูกต้อง")
	}
	lv, err := level(c)
	if err != nil {
		return err
	}
	p, _ := middleware.Principal(c)
	n, err := h.store.AckAll(c.UserContext(), upTo, lv, p.UserID)
	if err != nil {
		return err
	}
	if n > 0 {
		detail := map[string]any{"count": n, "up_to": upTo}
		if lv != nil {
			detail["level"] = *lv
		}
		if err := h.audit.Record(c.UserContext(), audit.Entry{
			UserID: p.UserID, Username: p.Username, Action: audit.ActionAlertAck, Detail: detail, IP: c.IP(),
		}); err != nil {
			h.log.Error().Err(err).Str("action", audit.ActionAlertAck).Msg("audit write failed")
		}
	}
	return c.SendStatus(fiber.StatusNoContent)
}
