package handler

import (
	"github.com/gofiber/fiber/v2"

	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
)

// PilotTokenHeader is the header Pilot 2 sends on every HTTP call once the
// H5 page has loaded the api component with our token.
const PilotTokenHeader = "X-Auth-Token"

const pilotLocalsKey = "c2.pilot"

// RegisterPilot mounts the Pilot 2 routes on the /pilot-api/v1 router.
func (h *Handler) RegisterPilot(r fiber.Router) {
	r.Get("/platform", h.platform)
	r.Post("/bind", h.bind)
	r.Get("/session", RequirePilot(h.svc), h.pilotSession)
}

// Platform is what the H5 page needs before bind: the DJI developer app it
// verifies with platformVerifyLicense and the names Pilot 2 shows. DJI's
// license check runs in the page, so these values reach the controller
// anyway; serving them here keeps them out of the web image.
type Platform struct {
	AppID         string `json:"app_id"`
	AppKey        string `json:"app_key"`
	License       string `json:"license"`
	PlatformName  string `json:"platform_name"`
	WorkspaceName string `json:"workspace_name"`
	Configured    bool   `json:"configured"` // false: DJI_APP_* not set
}

// SetPlatform sets the answer of GET /pilot-api/v1/platform.
func (h *Handler) SetPlatform(p Platform) {
	p.Configured = p.AppID != "" && p.AppKey != "" && p.License != ""
	h.platformInfo = p
}

func (h *Handler) platform(c *fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(h.platformInfo)
}

// RequirePilot accepts a valid X-Auth-Token of a pending or active
// controller. Other modules (media, storage) mount Pilot routes behind it
// and read the caller with Pilot(c).
func RequirePilot(svc *usecase.Service) fiber.Handler {
	return func(c *fiber.Ctx) error {
		p, err := svc.AuthenticatePilot(c.UserContext(), c.Get(PilotTokenHeader))
		if err != nil {
			return err
		}
		c.Locals(pilotLocalsKey, p)
		return c.Next()
	}
}

// Pilot returns the controller set by RequirePilot.
func Pilot(c *fiber.Ctx) (domain.PilotPrincipal, bool) {
	p, ok := c.Locals(pilotLocalsKey).(domain.PilotPrincipal)
	return p, ok
}

// bind is called by the H5 page inside Pilot 2 with the 6-digit code and
// the SNs it read through the JSBridge. The answer holds the token for the
// api component and the MQTT login for the thing component; the MQTT
// password is only ever sent here.
func (h *Handler) bind(c *fiber.Ctx) error {
	var in usecase.BindInput
	if err := c.BodyParser(&in); err != nil {
		return badBody()
	}
	res, err := h.svc.Bind(c.UserContext(), in, usecase.ClientInfo{IP: c.IP()})
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(res)
}

func (h *Handler) pilotSession(c *fiber.Ctx) error {
	p, _ := Pilot(c)
	return c.JSON(fiber.Map{"rc_sn": p.RCSN, "workspace_id": p.WorkspaceID, "status": p.Status})
}
