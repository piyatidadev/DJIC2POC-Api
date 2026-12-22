// Package handler exposes the fleet module: the web console API under
// /api/v1/fleet, the Pilot 2 H5 bind under /pilot-api/v1, and the MQTT
// update_topo listener.
package handler

import (
	"github.com/gofiber/fiber/v2"

	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
)

type Handler struct {
	svc          *usecase.Service
	issuer       *token.Issuer
	platformInfo Platform
}

func New(svc *usecase.Service, iss *token.Issuer) *Handler {
	return &Handler{svc: svc, issuer: iss}
}

// Register mounts the web routes on the /api/v1 router. Reading the fleet
// is open to every role; changing it is admin only (doc: admin — fleet).
func (h *Handler) Register(r fiber.Router) {
	g := r.Group("/fleet", middleware.RequireAuth(h.issuer))
	g.Get("/models", h.models)
	g.Get("/devices", h.listDevices)
	g.Get("/devices/:sn", h.getDevice)
	g.Get("/devices/:sn/links", h.deviceLinks)

	admin := middleware.RequireRole(authdomain.RoleAdmin)
	g.Get("/enrollments", admin, h.listEnrollments)
	g.Post("/enrollments", admin, h.createEnrollment)
	g.Delete("/enrollments/:id", admin, h.revokeEnrollment)
	g.Patch("/devices/:sn", admin, h.updateDevice)
	g.Post("/devices/:sn/approve", admin, h.approve)
	g.Post("/devices/:sn/reject", admin, h.reject)
	g.Post("/devices/:sn/suspend", admin, h.suspend)
}

func actor(c *fiber.Ctx) usecase.Actor {
	p, _ := middleware.Principal(c)
	return usecase.Actor{UserID: p.UserID, Username: p.Username, IP: c.IP(), Admin: p.Role == authdomain.RoleAdmin}
}

func badBody() error {
	return domain.ErrInvalid("รูปแบบข้อมูลไม่ถูกต้อง")
}

func (h *Handler) models(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{"items": domain.Models()})
}

func (h *Handler) listDevices(c *fiber.Ctx) error {
	ds, err := h.svc.ListDevices(c.UserContext(), domain.Kind(c.Query("kind")), domain.Status(c.Query("status")))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": ds})
}

func (h *Handler) getDevice(c *fiber.Ctx) error {
	d, err := h.svc.GetDevice(c.UserContext(), c.Params("sn"))
	if err != nil {
		return err
	}
	return c.JSON(d)
}

func (h *Handler) deviceLinks(c *fiber.Ctx) error {
	ls, err := h.svc.DeviceLinks(c.UserContext(), c.Params("sn"))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": ls})
}

func (h *Handler) listEnrollments(c *fiber.Ctx) error {
	es, err := h.svc.ListEnrollments(c.UserContext(), actor(c))
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": es})
}

func (h *Handler) createEnrollment(c *fiber.Ctx) error {
	var in struct {
		AutoApprove bool `json:"auto_approve"`
	}
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&in); err != nil {
			return badBody()
		}
	}
	e, err := h.svc.CreateEnrollment(c.UserContext(), actor(c), in.AutoApprove)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(fiber.StatusCreated).JSON(e)
}

func (h *Handler) revokeEnrollment(c *fiber.Ctx) error {
	if err := h.svc.RevokeEnrollment(c.UserContext(), actor(c), c.Params("id")); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handler) parseEdit(c *fiber.Ctx) (usecase.DeviceEdit, error) {
	var in usecase.DeviceEdit
	if len(c.Body()) == 0 {
		return in, nil
	}
	if err := c.BodyParser(&in); err != nil {
		return in, badBody()
	}
	return in, nil
}

func (h *Handler) updateDevice(c *fiber.Ctx) error {
	in, err := h.parseEdit(c)
	if err != nil {
		return err
	}
	d, err := h.svc.UpdateDevice(c.UserContext(), actor(c), c.Params("sn"), in)
	if err != nil {
		return err
	}
	return c.JSON(d)
}

func (h *Handler) approve(c *fiber.Ctx) error {
	in, err := h.parseEdit(c)
	if err != nil {
		return err
	}
	d, err := h.svc.Approve(c.UserContext(), actor(c), c.Params("sn"), in)
	if err != nil {
		return err
	}
	return c.JSON(d)
}

func (h *Handler) reject(c *fiber.Ctx) error {
	d, err := h.svc.Reject(c.UserContext(), actor(c), c.Params("sn"))
	if err != nil {
		return err
	}
	return c.JSON(d)
}

func (h *Handler) suspend(c *fiber.Ctx) error {
	d, err := h.svc.Suspend(c.UserContext(), actor(c), c.Params("sn"))
	if err != nil {
		return err
	}
	return c.JSON(d)
}
