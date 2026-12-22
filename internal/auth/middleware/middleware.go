// Package middleware authenticates requests with the access token and checks
// roles. Every module mounts its routes behind these, so the role check is
// always made on the server (doc: STRIDE "Elevation of privilege", AT-17).
package middleware

import (
	"strings"

	"github.com/gofiber/fiber/v2"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
)

const localsKey = "c2.principal"

// RequireAuth accepts "Authorization: Bearer <jwt>". Besides signature and
// expiry it runs the issuer's revocation check, so a user who was disabled or
// had their role or password changed is rejected at once, not after
// ACCESS_TTL.
func RequireAuth(iss *token.Issuer) fiber.Handler {
	return func(c *fiber.Ctx) error {
		h := c.Get(fiber.HeaderAuthorization)
		raw, ok := strings.CutPrefix(h, "Bearer ")
		if !ok || raw == "" {
			return domain.ErrUnauthenticated
		}
		p, err := iss.Verify(c.UserContext(), strings.TrimSpace(raw))
		if err != nil {
			return err
		}
		p.IP = c.IP()
		c.Locals(localsKey, p)
		return c.Next()
	}
}

// RequireRole must run after RequireAuth.
func RequireRole(minRole domain.Role) fiber.Handler {
	return func(c *fiber.Ctx) error {
		p, ok := Principal(c)
		if !ok {
			return domain.ErrUnauthenticated
		}
		if !p.Role.AtLeast(minRole) {
			return domain.ErrForbidden
		}
		return c.Next()
	}
}

// Principal returns the authenticated caller set by RequireAuth.
func Principal(c *fiber.Ctx) (domain.Principal, bool) {
	p, ok := c.Locals(localsKey).(domain.Principal)
	return p, ok
}
