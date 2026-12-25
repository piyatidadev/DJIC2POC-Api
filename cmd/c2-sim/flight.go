package main

import (
	"math"
	"time"
)

type phase int

const (
	phaseGround phase = iota
	phaseTakeoff
	phaseOutbound
	phaseCircle
	phaseRTH
	phaseLanding
	phaseHover // under cloud control
	phaseFlyTo
)

func (p phase) String() string {
	return [...]string{"ground", "takeoff", "outbound", "circle", "rth", "landing", "hover", "fly-to"}[p]
}

// DJI mode_code for each phase.
func (p phase) modeCode() int {
	return [...]int{0, 4, 3, 5, 9, 10, 17, 17}[p]
}

// flight moves one aircraft in a local east/north frame around its home.
type flight struct {
	o                options
	homeLat, homeLng float64
	homeEll          float64 // ellipsoid height of home (m)
	dir              float64 // +1 counter-clockwise, -1 clockwise

	phase        phase
	phaseChanged bool
	inPhase      float64 // seconds in the current phase
	flights      int

	x, y, elev     float64 // m east, m north, m above takeoff
	hs, vs         float64
	heading        float64 // degrees, -180..180, 0 = north
	theta          float64 // circle angle travelled
	battery        float64
	totalDistance  float64
	firstGroundCut bool

	cloud bool // the console has flight control: no loop flight
	task  *task
}

func newFlight(o options, home [2]float64, idx int) *flight {
	dir := 1.0
	if idx%2 == 1 {
		dir = -1
	}
	return &flight{o: o, homeLat: home[0], homeLng: home[1], homeEll: -22 + float64(idx), dir: dir, battery: 100}
}

func (f *flight) setPhase(p phase) {
	f.phase, f.inPhase, f.phaseChanged = p, 0, true
}

// step advances the simulation by dt seconds.
func (f *flight) step(dt float64) {
	f.phaseChanged = false
	f.inPhase += dt
	speed, climb := f.o.Speed, 3.0
	px, py := f.x, f.y

	switch f.phase {
	case phaseGround:
		f.hs, f.vs, f.elev = 0, 0, 0
		f.battery = 100
		wait := f.o.Ground.Seconds()
		if !f.firstGroundCut {
			wait = 5 // first takeoff soon after start
		}
		if f.inPhase >= wait && !f.cloud {
			f.firstGroundCut = true
			f.setPhase(phaseTakeoff)
		}
	case phaseTakeoff:
		f.vs = climb
		f.elev = math.Min(f.o.Alt, f.elev+climb*dt)
		if f.elev >= f.o.Alt {
			f.setPhase(phaseOutbound)
		}
	case phaseOutbound: // to the circle's start, east of home
		f.vs = 0
		if f.moveTo(f.o.Radius, 0, speed*dt) {
			f.theta = 0
			f.setPhase(phaseCircle)
		}
	case phaseCircle:
		f.theta += f.dir * speed / f.o.Radius * dt
		f.x, f.y = f.o.Radius*math.Cos(f.theta), f.o.Radius*math.Sin(f.theta)
		if math.Abs(f.theta) >= 2*math.Pi {
			f.setPhase(phaseRTH)
		}
	case phaseRTH:
		if f.moveTo(0, 0, speed*dt) {
			f.setPhase(phaseLanding)
		}
	case phaseHover:
		f.vs = 0
	case phaseFlyTo:
		f.stepFlyTo(dt)
	case phaseLanding:
		f.vs = -2
		f.elev = math.Max(0, f.elev-2*dt)
		if f.elev <= 0 {
			f.flights++
			f.setPhase(phaseGround)
		}
	}

	dx, dy := f.x-px, f.y-py
	d := math.Hypot(dx, dy)
	f.hs = d / dt
	f.totalDistance += d
	if d > 0.01 {
		f.heading = math.Atan2(dx, dy) * 180 / math.Pi
	}
	if f.phase != phaseGround {
		f.battery = math.Max(5, f.battery-dt*0.05) // 3 % a minute
	}
}

// moveTo moves up to `step` metres toward (x, y) and reports arrival.
func (f *flight) moveTo(x, y, step float64) bool {
	dx, dy := x-f.x, y-f.y
	d := math.Hypot(dx, dy)
	if d <= step {
		f.x, f.y = x, y
		return true
	}
	f.x += dx / d * step
	f.y += dy / d * step
	return false
}

// offset returns the point east/north metres from lat/lng.
func offset(lat, lng, east, north float64) [2]float64 {
	const r = 6371008.8
	dLat := north / r * 180 / math.Pi
	dLng := east / (r * math.Cos(lat*math.Pi/180)) * 180 / math.Pi
	return [2]float64{lat + dLat, lng + dLng}
}

func round(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}

// aircraftOSD is the osd data Pilot 2 publishes for its aircraft (subset of
// the DJI Cloud API properties).
func (f *flight) aircraftOSD() map[string]any {
	pos := offset(f.homeLat, f.homeLng, f.x, f.y)
	remain := int(f.battery / 0.05 * 0.8) // seconds, rough
	return map[string]any{
		"latitude":              round(pos[0], 7),
		"longitude":             round(pos[1], 7),
		"height":                round(f.homeEll+f.elev, 2),
		"elevation":             round(f.elev, 2),
		"horizontal_speed":      round(f.hs, 2),
		"vertical_speed":        round(f.vs, 2),
		"attitude_head":         round(f.heading, 1),
		"attitude_pitch":        0,
		"attitude_roll":         0,
		"mode_code":             f.phase.modeCode(),
		"gear":                  1,
		"home_distance":         round(math.Hypot(f.x, f.y), 1),
		"total_flight_distance": round(f.totalDistance, 1),
		"total_flight_sorties":  f.flights,
		"wind_speed":            30, // 0.1 m/s
		"battery": map[string]any{
			"capacity_percent":   int(f.battery),
			"remain_flight_time": remain,
			"return_home_power":  25,
			"landing_power":      10,
		},
		"position_state": map[string]any{"gps_number": 18, "is_fixed": 2, "quality": 5, "rtk_number": 22},
		"time":           time.Now().UnixMilli(),
	}
}

// rcOSD is the controller's own osd: it stays 5 m south of home.
func (f *flight) rcOSD() map[string]any {
	pos := offset(f.homeLat, f.homeLng, 0, -5)
	return map[string]any{
		"latitude":         round(pos[0], 7),
		"longitude":        round(pos[1], 7),
		"height":           round(f.homeEll+1.5, 2),
		"capacity_percent": 78,
		"wireless_link":    map[string]any{"sdr_quality": 5, "4g_quality": 0, "link_workmode": 0},
	}
}
