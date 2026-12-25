// Package domain holds the telemetry module's types: the live status of a
// device as the web console sees it, the parts of DJI's osd message that
// feed it, flights and track points.
package domain

import (
	"encoding/json"
	"math"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

// ErrTicket: the WebSocket ticket is unknown, already used or expired.
var ErrTicket = apperr.New(apperr.Unauthorized, "ws_ticket_invalid", "ตั๋วเชื่อมต่อสดไม่ถูกต้องหรือหมดอายุ กรุณาเชื่อมต่อใหม่")

var ErrFlightNotFound = apperr.New(apperr.NotFound, "flight_not_found", "ไม่พบเที่ยวบิน")

func ErrInvalid(msg string) error { return apperr.New(apperr.Invalid, "invalid_input", msg) }

type Kind string

const (
	KindAircraft Kind = "aircraft"
	KindRC       Kind = "rc"
)

// Live is the latest status of one device, kept in Redis (latest:{sn}) and
// pushed to the web console over WebSocket. Pointer fields are omitted when
// the device has not reported them yet.
type Live struct {
	SN        string    `json:"sn"`
	Kind      Kind      `json:"kind"`
	GatewaySN string    `json:"gateway_sn"`
	TS        time.Time `json:"ts"` // server receive time
	Online    bool      `json:"online"`

	Lat       *float64 `json:"lat,omitempty"`
	Lng       *float64 `json:"lng,omitempty"`
	Height    *float64 `json:"height,omitempty"`    // ellipsoid height (m)
	Elevation *float64 `json:"elevation,omitempty"` // above takeoff (m)
	HSpeed    *float64 `json:"h_speed,omitempty"`   // m/s
	VSpeed    *float64 `json:"v_speed,omitempty"`   // m/s
	Heading   *float64 `json:"heading,omitempty"`   // degrees, -180..180 from DJI
	Battery   *int     `json:"battery,omitempty"`   // percent
	ModeCode  *int     `json:"mode_code,omitempty"`
	GPSCount  *int     `json:"gps_count,omitempty"`
	HomeDist  *float64 `json:"home_distance,omitempty"` // m

	WindSpeed *float64 `json:"-"` // 0.1 m/s, for alerts only

	Airborne bool    `json:"airborne"`
	FlightID *string `json:"flight_id,omitempty"`
}

// HasPosition reports whether Live carries a usable fix. DJI sends 0,0
// before the aircraft has GPS.
func (l Live) HasPosition() bool {
	return l.Lat != nil && l.Lng != nil && !(*l.Lat == 0 && *l.Lng == 0) &&
		*l.Lat >= -90 && *l.Lat <= 90 && *l.Lng >= -180 && *l.Lng <= 180
}

// OSD is the subset of an osd message's data we use. Aircraft and remote
// controllers share the position fields; battery sits in battery.* for an
// aircraft and in capacity_percent for a controller. Every field is a
// pointer because firmware may send partial messages: only what is present
// overwrites the previous value.
type OSD struct {
	Latitude        *float64 `json:"latitude"`
	Longitude       *float64 `json:"longitude"`
	Height          *float64 `json:"height"`
	Elevation       *float64 `json:"elevation"`
	HorizontalSpeed *float64 `json:"horizontal_speed"`
	VerticalSpeed   *float64 `json:"vertical_speed"`
	AttitudeHead    *float64 `json:"attitude_head"`
	ModeCode        *int     `json:"mode_code"`
	HomeDistance    *float64 `json:"home_distance"`
	WindSpeed       *float64 `json:"wind_speed"`       // 0.1 m/s
	CapacityPercent *int     `json:"capacity_percent"` // remote controller
	WirelessLink    *struct {
		SDRQuality *int `json:"sdr_quality"` // 0 to 5
		LTEQuality int  `json:"4g_quality"`  // 0 to 5, 0 without a dongle
	} `json:"wireless_link"` // remote controller
	Battery *struct {
		CapacityPercent *int `json:"capacity_percent"`
	} `json:"battery"`
	PositionState *struct {
		GPSNumber *int `json:"gps_number"`
	} `json:"position_state"`
}

func ParseOSD(data json.RawMessage) (OSD, error) {
	var o OSD
	err := json.Unmarshal(data, &o)
	return o, err
}

// Merge copies the fields present in o into l.
func (l *Live) Merge(o OSD) {
	set := func(dst **float64, v *float64) {
		if v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) {
			x := *v
			*dst = &x
		}
	}
	setInt := func(dst **int, v *int) {
		if v != nil {
			x := *v
			*dst = &x
		}
	}
	set(&l.Lat, o.Latitude)
	set(&l.Lng, o.Longitude)
	set(&l.Height, o.Height)
	set(&l.Elevation, o.Elevation)
	set(&l.HSpeed, o.HorizontalSpeed)
	set(&l.VSpeed, o.VerticalSpeed)
	set(&l.Heading, o.AttitudeHead)
	set(&l.HomeDist, o.HomeDistance)
	set(&l.WindSpeed, o.WindSpeed)
	setInt(&l.ModeCode, o.ModeCode)
	setInt(&l.Battery, o.CapacityPercent)
	if o.Battery != nil {
		setInt(&l.Battery, o.Battery.CapacityPercent)
	}
	if o.PositionState != nil {
		setInt(&l.GPSCount, o.PositionState.GPSNumber)
	}
}

// Aircraft mode_code values (DJI Cloud API, Pilot 2 osd).
const (
	ModeStandby         = 0
	ModeTakeoffPrep     = 1
	ModeTakeoffPrepDone = 2
	ModeManual          = 3
	ModeAutoTakeoff     = 4
	ModeWayline         = 5
	ModePanoramic       = 6
	ModeTracking        = 7
	ModeADSBAvoid       = 8
	ModeAutoRTH         = 9
	ModeAutoLanding     = 10
	ModeForcedLanding   = 11
	ModeThreeBladeLand  = 12
	ModeUpgrading       = 13
	ModeDisconnected    = 14
	ModeAPAS            = 15
	ModeVirtualStick    = 16
	ModeLiveControl     = 17
)

// ModeAirborne reports whether an aircraft mode_code means it is in the air.
func ModeAirborne(m int) bool {
	switch m {
	case ModeManual, ModeAutoTakeoff, ModeWayline, ModePanoramic, ModeTracking, ModeADSBAvoid,
		ModeAutoRTH, ModeAutoLanding, ModeForcedLanding, ModeThreeBladeLand, ModeAPAS,
		ModeVirtualStick, ModeLiveControl:
		return true
	}
	return false
}

// IsAirborne decides from mode_code, or from the height above takeoff when
// the firmware sends no mode_code.
func (l Live) IsAirborne() bool {
	if l.Kind != KindAircraft {
		return false
	}
	if l.ModeCode != nil {
		return ModeAirborne(*l.ModeCode)
	}
	return l.Elevation != nil && *l.Elevation > 1
}

// Flight is one takeoff-to-landing, cut by c2-server from osd.
type Flight struct {
	ID           string
	WorkspaceID  string
	AircraftSN   string
	RCSN         string
	StartedAt    time.Time
	EndedAt      *time.Time
	TakeoffLat   *float64
	TakeoffLng   *float64
	TakeoffEll   *float64
	DistanceM    float64
	MaxElevation *float64
	LastActivity time.Time // newest track point (or StartedAt), filled when loading an open flight
}

// FlightSummary is one row of the flights page.
type FlightSummary struct {
	ID           string     `json:"id"`
	AircraftSN   string     `json:"aircraft_sn"`
	StartedAt    time.Time  `json:"started_at"`
	EndedAt      *time.Time `json:"ended_at"` // nil while flying
	DistanceM    float64    `json:"distance_m"`
	MaxElevation *float64   `json:"max_elevation"` // above takeoff (m)
	PhotoCount   int        `json:"photo_count"`
}

// FlightFilter selects a page of flights, newest first.
type FlightFilter struct {
	AircraftSN string // "" = every aircraft
	After      string // id of the last flight of the page before, "" = first page
	Limit      int
}

// Point is one telemetry_point row (1 per second per aircraft).
type Point struct {
	AircraftSN string
	TS         time.Time
	Lat, Lng   float64
	Height     *float64
	Elevation  *float64
	HSpeed     *float64
	VSpeed     *float64
	Heading    *float64
	Battery    *int
	ModeCode   *int
	FlightID   *string
}

// DistanceM is the great-circle distance between two points in metres.
func DistanceM(lat1, lng1, lat2, lng2 float64) float64 {
	const r = 6371008.8
	toRad := math.Pi / 180
	dLat := (lat2 - lat1) * toRad
	dLng := (lng2 - lng1) * toRad
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*toRad)*math.Cos(lat2*toRad)*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 2 * r * math.Asin(math.Min(1, math.Sqrt(a)))
}

// Event is what the hub fans out to WebSocket clients.
type Event struct {
	Type string `json:"type"` // "live", "offline" or "control"
	SN   string `json:"sn"`
	Live *Live  `json:"data,omitempty"`
	// Control is the control module's session, passed on as it is.
	Control any `json:"control,omitempty"`
}
