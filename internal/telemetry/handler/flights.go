package handler

import (
	"context"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

// History is the store of past flights (repository.History).
type History interface {
	Flights(ctx context.Context, f domain.FlightFilter) ([]domain.FlightSummary, error)
	Track(ctx context.Context, flightID string) ([]domain.Point, error) // domain.ErrFlightNotFound
}

const (
	flightsDefault = 50
	flightsMax     = 200
)

// flights reads ?aircraft_sn=&limit=&cursor=; the cursor is the last flight's id.
func (h *Handler) flights(c *fiber.Ctx) error {
	f := domain.FlightFilter{AircraftSN: c.Query("aircraft_sn"), Limit: flightsDefault}
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return domain.ErrInvalid("limit ต้องเป็นจำนวนเต็มบวก")
		}
		f.Limit = min(n, flightsMax)
	}
	if v := c.Query("cursor"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			return domain.ErrInvalid("cursor ไม่ถูกต้อง")
		}
		f.After = id.String()
	}
	limit := f.Limit
	f.Limit++ // one more row tells whether there is a next page
	items, err := h.history.Flights(c.UserContext(), f)
	if err != nil {
		return err
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		next = &items[limit-1].ID
	}
	return c.JSON(fiber.Map{"items": items, "next_cursor": next})
}

// trackProps holds one value per coordinate, in the same order.
type trackProps struct {
	FlightID  string      `json:"flight_id"`
	TS        []time.Time `json:"ts"`
	Elevation []*float64  `json:"elevation"`
	HSpeed    []*float64  `json:"h_speed"`
	Heading   []*float64  `json:"heading"`
	Battery   []*int      `json:"battery"`
	ModeCode  []*int      `json:"mode_code"`
}

// track answers a GeoJSON Feature. A LineString needs two positions, so the
// geometry is null (and the arrays empty) for a shorter track.
func (h *Handler) track(c *fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return domain.ErrFlightNotFound
	}
	pts, err := h.history.Track(c.UserContext(), id.String())
	if err != nil {
		return err
	}
	if len(pts) < 2 {
		pts = nil
	}
	n := len(pts)
	coords := make([][2]float64, n)
	props := trackProps{
		FlightID: id.String(), TS: make([]time.Time, n), Elevation: make([]*float64, n), HSpeed: make([]*float64, n),
		Heading: make([]*float64, n), Battery: make([]*int, n), ModeCode: make([]*int, n),
	}
	for i, p := range pts {
		coords[i] = [2]float64{p.Lng, p.Lat}
		props.TS[i], props.Elevation[i], props.HSpeed[i] = p.TS, p.Elevation, p.HSpeed
		props.Heading[i], props.Battery[i], props.ModeCode[i] = p.Heading, p.Battery, p.ModeCode
	}
	var geometry any
	if n > 0 {
		geometry = fiber.Map{"type": "LineString", "coordinates": coords}
	}
	return c.JSON(fiber.Map{"type": "Feature", "geometry": geometry, "properties": props})
}
