// Package handler exposes the auth module over HTTP under /api/v1.
package handler

import (
	"time"

	"github.com/gofiber/fiber/v2"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

// RefreshCookie is httpOnly and scoped to the auth path, so it is only sent
// to /api/v1/auth/* and never readable from JavaScript.
const (
	RefreshCookie = "c2_refresh"
	refreshPath   = "/api/v1/auth"
)

type Handler struct {
	svc          *usecase.Service
	issuer       *token.Issuer
	cookieSecure bool
}

func New(svc *usecase.Service, iss *token.Issuer, cookieSecure bool) *Handler {
	return &Handler{svc: svc, issuer: iss, cookieSecure: cookieSecure}
}

// Register mounts the routes on the /api/v1 router.
func (h *Handler) Register(r fiber.Router) {
	r.Post("/auth/login", h.login)
	r.Post("/auth/refresh", h.refresh)
	r.Post("/auth/logout", h.logout)

	// Not r.Group("", RequireAuth): a prefix-less group's middleware would
	// also run for every /api/v1 route registered after it by other modules,
	// such as the WebSocket that authenticates with a ticket instead.
	r.Get("/me", middleware.RequireAuth(h.issuer), h.me)

	admin := r.Group("/users", middleware.RequireAuth(h.issuer), middleware.RequireRole(domain.RoleAdmin))
	admin.Get("", h.listUsers)
	admin.Post("", h.createUser)
	admin.Patch("/:id", h.updateUser)
}

type sessionResponse struct {
	AccessToken string      `json:"access_token"`
	TokenType   string      `json:"token_type"`
	ExpiresIn   int         `json:"expires_in"`
	ExpiresAt   time.Time   `json:"expires_at"`
	User        domain.User `json:"user"`
}

func clientInfo(c *fiber.Ctx) usecase.ClientInfo {
	return usecase.ClientInfo{IP: c.IP(), UserAgent: c.Get(fiber.HeaderUserAgent)}
}

func (h *Handler) login(c *fiber.Ctx) error {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.BodyParser(&in); err != nil {
		return domain.ErrInvalid("รูปแบบข้อมูลไม่ถูกต้อง")
	}
	s, err := h.svc.Login(c.UserContext(), in.Username, in.Password, clientInfo(c))
	if err != nil {
		return err
	}
	return h.writeSession(c, s)
}

func (h *Handler) refresh(c *fiber.Ctx) error {
	s, err := h.svc.Refresh(c.UserContext(), c.Cookies(RefreshCookie), clientInfo(c))
	if err != nil {
		// Drop the cookie only when the token itself is bad. On a 5xx (e.g.
		// the database blipped) keep it so the next refresh can still work.
		if ae, ok := apperr.As(err); ok && ae.Kind == apperr.Unauthorized {
			h.clearCookie(c)
		}
		return err
	}
	return h.writeSession(c, s)
}

func (h *Handler) logout(c *fiber.Ctx) error {
	err := h.svc.Logout(c.UserContext(), c.Cookies(RefreshCookie), clientInfo(c))
	h.clearCookie(c)
	if err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *Handler) me(c *fiber.Ctx) error {
	p, _ := middleware.Principal(c)
	u, err := h.svc.Me(c.UserContext(), p)
	if err != nil {
		return err
	}
	return c.JSON(u)
}

func (h *Handler) listUsers(c *fiber.Ctx) error {
	p, _ := middleware.Principal(c)
	us, err := h.svc.ListUsers(c.UserContext(), p)
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": us})
}

func (h *Handler) createUser(c *fiber.Ctx) error {
	p, _ := middleware.Principal(c)
	var in usecase.CreateUserInput
	if err := c.BodyParser(&in); err != nil {
		return domain.ErrInvalid("รูปแบบข้อมูลไม่ถูกต้อง")
	}
	u, err := h.svc.CreateUser(c.UserContext(), p, in)
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(u)
}

func (h *Handler) updateUser(c *fiber.Ctx) error {
	p, _ := middleware.Principal(c)
	var in usecase.UpdateUserInput
	if err := c.BodyParser(&in); err != nil {
		return domain.ErrInvalid("รูปแบบข้อมูลไม่ถูกต้อง")
	}
	u, err := h.svc.UpdateUser(c.UserContext(), p, c.Params("id"), in)
	if err != nil {
		return err
	}
	return c.JSON(u)
}

func (h *Handler) writeSession(c *fiber.Ctx, s usecase.Session) error {
	c.Cookie(&fiber.Cookie{
		Name:     RefreshCookie,
		Value:    s.RefreshToken,
		Path:     refreshPath,
		Expires:  s.RefreshExpiresAt,
		HTTPOnly: true,
		Secure:   h.cookieSecure,
		SameSite: fiber.CookieSameSiteStrictMode,
	})
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(sessionResponse{
		AccessToken: s.AccessToken,
		TokenType:   "Bearer",
		ExpiresIn:   int(time.Until(s.AccessExpiresAt).Seconds()),
		ExpiresAt:   s.AccessExpiresAt,
		User:        s.User,
	})
}

func (h *Handler) clearCookie(c *fiber.Ctx) {
	c.Cookie(&fiber.Cookie{
		Name:     RefreshCookie,
		Value:    "",
		Path:     refreshPath,
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HTTPOnly: true,
		Secure:   h.cookieSecure,
		SameSite: fiber.CookieSameSiteStrictMode,
	})
}
