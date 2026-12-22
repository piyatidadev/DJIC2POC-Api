// Package handler exposes the media module: the photos page API under
// /api/v1/media (every role) and the Pilot 2 media routes at the paths the
// DJI Cloud API fixes (/storage/api/v1/…, /media/api/v1/…).
package handler

import (
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	fleetdomain "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
)

type Handler struct {
	svc    *usecase.Service
	issuer *token.Issuer
}

func New(svc *usecase.Service, iss *token.Issuer) *Handler {
	return &Handler{svc: svc, issuer: iss}
}

// Register mounts the web routes on the /api/v1 router. Every role may see
// the photos (doc: หน้ารูปภาพ — ทุกคนใช้).
func (h *Handler) Register(r fiber.Router) {
	g := r.Group("/media", middleware.RequireAuth(h.issuer))
	g.Get("/", h.list)
	g.Get("/points", h.points)
	g.Get("/facets", h.facets)
	g.Get("/:id", h.get)
}

func (h *Handler) list(c *fiber.Ctx) error {
	f, err := parseFilter(c)
	if err != nil {
		return err
	}
	p, err := h.svc.List(c.UserContext(), f)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "no-store") // holds presigned URLs
	return c.JSON(p)
}

func (h *Handler) points(c *fiber.Ctx) error {
	f, err := parseFilter(c)
	if err != nil {
		return err
	}
	p, err := h.svc.Points(c.UserContext(), f)
	if err != nil {
		return err
	}
	return c.JSON(p)
}

func (h *Handler) facets(c *fiber.Ctx) error {
	f, err := h.svc.Facets(c.UserContext())
	if err != nil {
		return err
	}
	return c.JSON(f)
}

func (h *Handler) get(c *fiber.Ctx) error {
	v, err := h.svc.Get(c.UserContext(), c.Params("id"))
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(v)
}

func list(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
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

// parseFilter reads ?lens=wide,ir&aircraft_sn=A,B&kind=photo&from=&to=
// &bbox=minLng,minLat,maxLng,maxLat&has_location=true&flight_id=&cursor=&limit=
func parseFilter(c *fiber.Ctx) (domain.Filter, error) {
	var f domain.Filter
	for _, l := range list(c.Query("lens")) {
		f.Lenses = append(f.Lenses, domain.Lens(l))
	}
	f.AircraftSNs = list(c.Query("aircraft_sn"))
	f.Kind = domain.Kind(c.Query("kind"))
	f.FlightID = c.Query("flight_id")
	f.HasLocation = c.QueryBool("has_location", false)
	var err error
	if f.From, err = parseTime(c, "from"); err != nil {
		return f, err
	}
	if f.To, err = parseTime(c, "to"); err != nil {
		return f, err
	}
	if v := c.Query("bbox"); v != "" {
		parts := strings.Split(v, ",")
		if len(parts) != 4 {
			return f, domain.ErrInvalid("bbox ต้องเป็น minLng,minLat,maxLng,maxLat")
		}
		var n [4]float64
		for i, p := range parts {
			if n[i], err = strconv.ParseFloat(strings.TrimSpace(p), 64); err != nil {
				return f, domain.ErrInvalid("bbox ต้องเป็นตัวเลข")
			}
		}
		f.BBox = &domain.BBox{MinLng: n[0], MinLat: n[1], MaxLng: n[2], MaxLat: n[3]}
	}
	if v := c.Query("limit"); v != "" {
		if f.Limit, err = strconv.Atoi(v); err != nil || f.Limit < 1 {
			return f, domain.ErrInvalid("limit ต้องเป็นจำนวนเต็มบวก")
		}
	}
	if v := c.Query("cursor"); v != "" {
		if f.After, err = usecase.DecodeCursor(v); err != nil {
			return f, err
		}
	}
	for _, sn := range f.AircraftSNs {
		if !fleetdomain.SNPattern.MatchString(sn) {
			return f, domain.ErrInvalid("SN โดรนไม่ถูกต้อง")
		}
	}
	return f, nil
}

func domainInvalid(msg string) error { return domain.ErrInvalid(msg) }
