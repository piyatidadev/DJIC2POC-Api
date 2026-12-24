// Package handler exposes live video over HTTP: /api/v1 for the console and
// /internal/srs for SRS's http_hooks.
package handler

import (
	"context"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/live"
)

// Service is live.Service.
type Service interface {
	List(ctx context.Context) ([]live.Stream, error)
	Start(ctx context.Context, sn string, quality int, userID, username string) (live.Stream, error)
	Stop(ctx context.Context, sn string) error
	SetLens(ctx context.Context, sn, lens string) error
	Play(ctx context.Context, id string) (live.PlayURLs, error)
	Allow(ctx context.Context, h live.Hook) (bool, error)
}

type Handler struct {
	svc    Service
	audit  audit.Recorder
	issuer *token.Issuer
	log    zerolog.Logger
}

func New(svc Service, rec audit.Recorder, iss *token.Issuer, log zerolog.Logger) *Handler {
	return &Handler{svc: svc, audit: rec, issuer: iss, log: log}
}

// Register mounts the routes on the /api/v1 router. Every role may watch;
// operators open, close and switch the lens.
func (h *Handler) Register(r fiber.Router) {
	auth := middleware.RequireAuth(h.issuer)
	operator := middleware.RequireRole(domain.RoleOperator)
	r.Get("/live/streams", auth, h.list)
	r.Post("/live/streams/:id/play", auth, h.play)
	r.Post("/devices/:sn/live/start", auth, operator, h.start)
	r.Post("/devices/:sn/live/stop", auth, operator, h.stop)
	r.Put("/devices/:sn/live/lens", auth, operator, h.lens)
}

// RegisterHook mounts SRS's callback. Traefik does not route /internal, so
// only the Docker network reaches it.
func (h *Handler) RegisterHook(r fiber.Router) { r.Post("/internal/srs", h.hook) }

func (h *Handler) list(c *fiber.Ctx) error {
	items, err := h.svc.List(c.UserContext())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items})
}

func (h *Handler) play(c *fiber.Ctx) error {
	urls, err := h.svc.Play(c.UserContext(), c.Params("id"))
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(urls)
}

func (h *Handler) start(c *fiber.Ctx) error {
	in := struct {
		Quality int `json:"quality"`
	}{live.QualityDefault}
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&in); err != nil {
			return domain.ErrInvalid("body ไม่ถูกต้อง")
		}
	}
	p, _ := middleware.Principal(c)
	sn := c.Params("sn")
	st, err := h.svc.Start(c.UserContext(), sn, in.Quality, p.UserID, p.Username)
	if err != nil {
		return err
	}
	h.record(c, p.UserID, p.Username, audit.ActionLiveStart, st.AircraftSN,
		map[string]any{"video_id": st.VideoID, "quality": st.Quality})
	return c.Status(fiber.StatusCreated).JSON(st)
}

func (h *Handler) stop(c *fiber.Ctx) error {
	p, _ := middleware.Principal(c)
	sn := c.Params("sn")
	if err := h.svc.Stop(c.UserContext(), sn); err != nil {
		return err
	}
	h.record(c, p.UserID, p.Username, audit.ActionLiveStop, sn, nil)
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handler) lens(c *fiber.Ctx) error {
	var in struct {
		Lens string `json:"lens"`
	}
	if err := c.BodyParser(&in); err != nil {
		return domain.ErrInvalid("body ไม่ถูกต้อง")
	}
	p, _ := middleware.Principal(c)
	sn := c.Params("sn")
	if err := h.svc.SetLens(c.UserContext(), sn, in.Lens); err != nil {
		return err
	}
	h.record(c, p.UserID, p.Username, audit.ActionLiveLens, sn, map[string]any{"lens": in.Lens})
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handler) record(c *fiber.Ctx, userID, username, action, sn string, detail map[string]any) {
	if err := h.audit.Record(c.UserContext(), audit.Entry{
		UserID: userID, Username: username, Action: action, Target: sn, Detail: detail, IP: c.IP(),
	}); err != nil {
		h.log.Error().Err(err).Str("action", action).Msg("audit write failed")
	}
}

// hook answers SRS: code 0 lets the client go on, anything else drops it.
func (h *Handler) hook(c *fiber.Ctx) error {
	var in live.Hook
	if err := c.BodyParser(&in); err != nil {
		return domain.ErrInvalid("body ไม่ถูกต้อง")
	}
	ok, err := h.svc.Allow(c.UserContext(), in)
	if err != nil {
		return err // not 200: SRS drops the client
	}
	code := 1
	if ok {
		code = 0
	}
	h.log.Info().Str("action", in.Action).Str("stream", in.Stream).Bool("ok", ok).Msg("live.hook")
	return c.JSON(fiber.Map{"code": code})
}
