// Package handler exposes flight zones over HTTP under /api/v1. Every role
// reads them (the live map shows them); only an admin changes them.
package handler

import (
	"context"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/geo"
)

// Store is geo.Store.
type Store interface {
	List(ctx context.Context) ([]geo.Zone, error)
	Create(ctx context.Context, name, kind string, geom geo.Polygon, userID string) (geo.Zone, error)
	Update(ctx context.Context, id string, e geo.Edit) (geo.Zone, error)
	Delete(ctx context.Context, id string) (geo.Zone, error)
}

type Handler struct {
	store  Store
	audit  audit.Recorder
	issuer *token.Issuer
	log    zerolog.Logger
}

func New(store Store, rec audit.Recorder, iss *token.Issuer, log zerolog.Logger) *Handler {
	return &Handler{store: store, audit: rec, issuer: iss, log: log}
}

func (h *Handler) Register(r fiber.Router) {
	g := r.Group("/zones", middleware.RequireAuth(h.issuer))
	admin := middleware.RequireRole(domain.RoleAdmin)
	g.Get("", h.list)
	g.Post("", admin, h.create)
	g.Patch("/:id", admin, h.update)
	g.Delete("/:id", admin, h.remove)
}

func (h *Handler) list(c *fiber.Ctx) error {
	zones, err := h.store.List(c.UserContext())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": zones})
}

func parse(c *fiber.Ctx) (geo.Edit, error) {
	var in geo.Edit
	if err := c.BodyParser(&in); err != nil {
		return in, domain.ErrInvalid("รูปแบบข้อมูลไม่ถูกต้อง")
	}
	return in, in.Normalize()
}

func (h *Handler) create(c *fiber.Ctx) error {
	in, err := parse(c)
	if err != nil {
		return err
	}
	if in.Name == nil || in.Kind == nil || in.Geom == nil {
		return domain.ErrInvalid("ต้องมี name, kind และ geom")
	}
	p, _ := middleware.Principal(c)
	z, err := h.store.Create(c.UserContext(), *in.Name, *in.Kind, *in.Geom, p.UserID)
	if err != nil {
		return err
	}
	h.record(c, audit.ActionZoneCreate, z, map[string]any{"kind": z.Kind, "geom": z.Geom})
	return c.Status(fiber.StatusCreated).JSON(z)
}

func (h *Handler) update(c *fiber.Ctx) error {
	id, err := zoneID(c)
	if err != nil {
		return err
	}
	in, err := parse(c)
	if err != nil {
		return err
	}
	changed := map[string]any{}
	if in.Name != nil {
		changed["name"] = *in.Name
	}
	if in.Kind != nil {
		changed["kind"] = *in.Kind
	}
	if in.Geom != nil {
		changed["geom"] = *in.Geom
	}
	if in.Active != nil {
		changed["active"] = *in.Active
	}
	if len(changed) == 0 {
		return domain.ErrInvalid("ไม่มีค่าที่จะแก้")
	}
	z, err := h.store.Update(c.UserContext(), id, in)
	if err != nil {
		return err
	}
	h.record(c, audit.ActionZoneUpdate, z, changed)
	return c.JSON(z)
}

func (h *Handler) remove(c *fiber.Ctx) error {
	id, err := zoneID(c)
	if err != nil {
		return err
	}
	z, err := h.store.Delete(c.UserContext(), id)
	if err != nil {
		return err
	}
	h.record(c, audit.ActionZoneDelete, z, map[string]any{"kind": z.Kind, "geom": z.Geom})
	return c.SendStatus(fiber.StatusNoContent)
}

func zoneID(c *fiber.Ctx) (string, error) {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return "", geo.ErrNotFound
	}
	return id.String(), nil
}

// record keeps the shape too: the log is the only history of a zone.
func (h *Handler) record(c *fiber.Ctx, action string, z geo.Zone, detail map[string]any) {
	p, _ := middleware.Principal(c)
	detail["zone_id"] = z.ID
	if err := h.audit.Record(c.UserContext(), audit.Entry{
		UserID: p.UserID, Username: p.Username, Action: action, Target: z.Name, Detail: detail, IP: c.IP(),
	}); err != nil {
		h.log.Error().Err(err).Str("action", action).Msg("audit write failed")
	}
}
