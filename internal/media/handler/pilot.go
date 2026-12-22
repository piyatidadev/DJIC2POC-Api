package handler

import (
	"github.com/gofiber/fiber/v2"

	fleetdomain "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
)

// PilotAuth is fleet's RequirePilot and Pilot (passed in so this package
// does not import the fleet handler).
type PilotAuth struct {
	Require fiber.Handler
	Get     func(c *fiber.Ctx) (fleetdomain.PilotPrincipal, bool)
}

// RegisterPilot mounts the Pilot 2 media routes on the app root, at the
// paths of the DJI Cloud API (Pilot joins them to the api_host from bind).
// Traefik sends /storage/api/ and /media/api/ to c2-server.
func (h *Handler) RegisterPilot(app fiber.Router, auth PilotAuth) {
	pilot := func(c *fiber.Ctx) usecase.Pilot {
		p, _ := auth.Get(c)
		return usecase.Pilot{RCSN: p.RCSN, WorkspaceID: p.WorkspaceID, Active: p.Status == fleetdomain.StatusActive}
	}

	st := app.Group("/storage/api/v1/workspaces/:workspace_id", auth.Require)
	st.Post("/sts", func(c *fiber.Ctx) error {
		res, err := h.svc.STS(c.UserContext(), pilot(c), c.Params("workspace_id"))
		if err != nil {
			return err
		}
		c.Set(fiber.HeaderCacheControl, "no-store")
		return ok(c, res)
	})

	md := app.Group("/media/api/v1/workspaces/:workspace_id", auth.Require)
	md.Post("/fast-upload", func(c *fiber.Ctx) error {
		var in struct {
			Fingerprint string `json:"fingerprint"`
		}
		if err := c.BodyParser(&in); err != nil {
			return badBody()
		}
		exists, err := h.svc.FastUpload(c.UserContext(), pilot(c), c.Params("workspace_id"), in.Fingerprint)
		if err != nil {
			return err
		}
		if !exists {
			// Non-zero code: Pilot uploads the file.
			return c.JSON(djiResponse{Code: 1, Message: "file not found"})
		}
		return ok(c, nil)
	})
	md.Post("/files/tiny-fingerprints", func(c *fiber.Ctx) error {
		var in struct {
			TinyFingerprints []string `json:"tiny_fingerprints"`
		}
		if err := c.BodyParser(&in); err != nil {
			return badBody()
		}
		fps, err := h.svc.TinyFingerprints(c.UserContext(), pilot(c), c.Params("workspace_id"), in.TinyFingerprints)
		if err != nil {
			return err
		}
		return ok(c, fiber.Map{"tiny_fingerprints": fps})
	})
	md.Post("/upload-callback", func(c *fiber.Ctx) error {
		var in usecase.UploadCallback
		if err := c.BodyParser(&in); err != nil {
			return badBody()
		}
		f, err := h.svc.UploadCallback(c.UserContext(), pilot(c), c.Params("workspace_id"), in)
		if err != nil {
			return err
		}
		return ok(c, fiber.Map{"object_key": f.ObjectKey, "id": f.ID})
	})
}

// djiResponse is the envelope every Pilot 2 HTTP answer uses.
type djiResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
}

func ok(c *fiber.Ctx, data any) error {
	if data == nil {
		data = fiber.Map{}
	}
	return c.JSON(djiResponse{Code: 0, Message: "success", Data: data})
}

func badBody() error {
	return domainInvalid("รูปแบบข้อมูลไม่ถูกต้อง")
}
