// Package handler exposes click-to-fly over HTTP. Operators only; the service
// also checks that the caller holds the session.
package handler

import (
	"context"
	"strings"

	"github.com/gofiber/fiber/v2"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/control"
)

// Service is control.Service.
type Service interface {
	Request(ctx context.Context, sn string, by control.Actor) (control.Session, error)
	Release(ctx context.Context, id string, by control.Actor) error
	Check(ctx context.Context, id string, t control.Target, by control.Actor) (control.Plan, error)
	FlyTo(ctx context.Context, id string, t control.Target, by control.Actor) (control.Command, error)
	UpdateFlyTo(ctx context.Context, id string, t control.Target, by control.Actor) (control.Command, error)
	Takeoff(ctx context.Context, id string, t control.Target, by control.Actor) (control.Command, error)
	Stop(ctx context.Context, id string, by control.Actor) (control.Command, error)
	ReturnHome(ctx context.Context, id string, by control.Actor) (control.Command, error)
	CancelReturn(ctx context.Context, id string, by control.Actor) (control.Command, error)
	Camera(ctx context.Context, id, action string, zoom float64, by control.Actor) (control.Command, error)
}

type Handler struct {
	svc    Service
	issuer *token.Issuer
}

func New(svc Service, iss *token.Issuer) *Handler { return &Handler{svc: svc, issuer: iss} }

// Register mounts the routes on the /api/v1 router.
func (h *Handler) Register(r fiber.Router) {
	g := r.Group("/control/sessions", middleware.RequireAuth(h.issuer), middleware.RequireRole(domain.RoleOperator))
	g.Post("", h.request)
	g.Delete("/:id", h.release)
	g.Post("/:id/check", h.check)
	g.Post("/:id/flyto", h.target(h.svc.FlyTo))
	g.Put("/:id/flyto", h.target(h.svc.UpdateFlyTo))
	g.Post("/:id/flyto/stop", h.plain(h.svc.Stop))
	g.Post("/:id/takeoff", h.target(h.svc.Takeoff))
	g.Post("/:id/rth", h.plain(h.svc.ReturnHome))
	g.Post("/:id/rth/cancel", h.plain(h.svc.CancelReturn))
	g.Post("/:id/camera", h.camera)
}

func actor(c *fiber.Ctx) control.Actor {
	p, _ := middleware.Principal(c)
	// Cloned: Fiber reuses the buffer behind c.IP(), and the service keeps the actor after the request.
	return control.Actor{UserID: p.UserID, Username: p.Username, IP: strings.Clone(c.IP()), Admin: p.Role == domain.RoleAdmin}
}

var errBody = domain.ErrInvalid("body ไม่ถูกต้อง")

func (h *Handler) request(c *fiber.Ctx) error {
	var in struct {
		SN string `json:"aircraft_sn"`
	}
	if err := c.BodyParser(&in); err != nil || in.SN == "" {
		return errBody
	}
	s, err := h.svc.Request(c.UserContext(), in.SN, actor(c))
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(s)
}

func (h *Handler) release(c *fiber.Ctx) error {
	if err := h.svc.Release(c.UserContext(), c.Params("id"), actor(c)); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handler) check(c *fiber.Ctx) error {
	var t control.Target
	if err := c.BodyParser(&t); err != nil {
		return errBody
	}
	p, err := h.svc.Check(c.UserContext(), c.Params("id"), t, actor(c))
	if err != nil {
		return err
	}
	return c.JSON(p)
}

func (h *Handler) target(do func(context.Context, string, control.Target, control.Actor) (control.Command, error)) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var t control.Target
		if err := c.BodyParser(&t); err != nil {
			return errBody
		}
		return answer(c)(do(c.UserContext(), c.Params("id"), t, actor(c)))
	}
}

func (h *Handler) plain(do func(context.Context, string, control.Actor) (control.Command, error)) fiber.Handler {
	return func(c *fiber.Ctx) error { return answer(c)(do(c.UserContext(), c.Params("id"), actor(c))) }
}

func (h *Handler) camera(c *fiber.Ctx) error {
	var in struct {
		Action string  `json:"action"`
		Zoom   float64 `json:"zoom_factor"`
	}
	if err := c.BodyParser(&in); err != nil {
		return errBody
	}
	return answer(c)(h.svc.Camera(c.UserContext(), c.Params("id"), in.Action, in.Zoom, actor(c)))
}

func answer(c *fiber.Ctx) func(control.Command, error) error {
	return func(cmd control.Command, err error) error {
		if err != nil {
			return err
		}
		return c.JSON(cmd)
	}
}
