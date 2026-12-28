package control

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
	telemetry "gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

// Limits of the POC (doc: ตรวจจุดหมาย).
const (
	heightMin, heightMax = 20, 120 // m above takeoff
	speedMin, speedMax   = 1, 12   // m/s
	homeMax              = 1500    // m between target and takeoff point
	batteryKeep          = 25      // percent left when back at the takeoff point

	// From the design's 4.5 % per km at 10 m/s; replace with measured values
	// after the first field flights.
	drainPerSecond = 0.045
	returnSpeed    = 10.0 // m/s

	ellipsoidMin = 2 // m, DJI's lower limit for a target height

	freshFor   = 5 * time.Second // older osd cannot be trusted for a check
	homeJitter = 30.0            // m between DJI's home_distance and ours

	methodFlyTo     = "fly_to_point"
	methodUpdate    = "fly_to_point_update"
	methodStop      = "fly_to_point_stop"
	methodTakeoff   = "takeoff_to_point"
	methodRTH       = "return_home"
	methodRTHCancel = "return_home_cancel"
	methodPhoto     = "drc_camera_photo_take"
	methodGimbal    = "drc_gimbal_reset"
	methodZoom      = "drc_camera_focal_length_set"

	// takeoff_to_point settings (doc: เลือกคำสั่งตามสถานะโดรน).
	safeTakeoffHeight = 20  // m above takeoff before flying off
	rthAltitude       = 100 // m above takeoff
)

// Limits are the fixed limits of a flight, for the settings page.
type Limits struct {
	HeightMin   int `json:"height_min_m"` // above the takeoff point
	HeightMax   int `json:"height_max_m"`
	SpeedMax    int `json:"speed_max_ms"`
	HomeMax     int `json:"home_distance_max_m"`
	BatteryKeep int `json:"battery_keep_percent"` // left when back at the takeoff point
}

// FlightLimits returns the limits that validate and plan enforce.
func FlightLimits() Limits {
	return Limits{HeightMin: heightMin, HeightMax: heightMax, SpeedMax: speedMax, HomeMax: homeMax, BatteryKeep: batteryKeep}
}

// Target is where to fly, as the operator thinks of it.
type Target struct {
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	HeightAGL float64 `json:"height_agl"` // m above the takeoff point
	MaxSpeed  int     `json:"max_speed"`  // m/s
}

func (t Target) validate() error {
	in := func(v, lo, hi float64) bool { return v >= lo && v <= hi } // false for NaN
	switch {
	case !in(t.Lat, -90, 90) || !in(t.Lng, -180, 180):
		return apperr.New(apperr.Invalid, "invalid_target", "พิกัดไม่ถูกต้อง")
	case !in(t.HeightAGL, heightMin, heightMax):
		return apperr.New(apperr.Invalid, "invalid_target", "ความสูงต้องอยู่ระหว่าง 20 ถึง 120 ม. เหนือจุดขึ้นบิน")
	case t.MaxSpeed < speedMin || t.MaxSpeed > speedMax:
		return apperr.New(apperr.Invalid, "invalid_target", "ความเร็วต้องอยู่ระหว่าง 1 ถึง 12 ม./วิ")
	}
	return nil
}

// Check is one line of the confirmation dialog.
type Check struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
}

// Plan is the answer to "may the aircraft go there?".
type Plan struct {
	OK      bool    `json:"ok"`
	Method  string  `json:"method"` // fly_to_point or takeoff_to_point
	Checks  []Check `json:"checks"`
	Takeoff float64 `json:"takeoff_ellipsoid"` // m
	Height  float64 `json:"target_ellipsoid"`  // m, what DJI gets
}

func round(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}

// ellipsoid turns the height above takeoff into the WGS84 height DJI wants.
// The ground at the target is unknown, so this only holds over flat land.
func ellipsoid(osdHeight, osdElevation, agl float64) (takeoff, target float64) {
	takeoff = osdHeight - osdElevation
	return round(takeoff, 1), round(takeoff+agl, 1)
}

// batteryLeft estimates the percentage left back at the takeoff point.
func batteryLeft(now int, toTarget, toHome float64, speed int) float64 {
	return float64(now) - drainPerSecond*(toTarget/float64(speed)+toHome/returnSpeed)
}

// plan runs every check, so the operator sees all that is wrong at once. The
// error is for checks that could not run.
func (s *Service) plan(ctx context.Context, x *session, t Target) (Plan, error) {
	rc, err := s.pair(ctx, x.AircraftSN)
	if err != nil {
		return Plan{}, err
	}
	if rc != x.RCSN {
		return Plan{}, ErrNoGateway
	}
	l, home := s.Telemetry.Current(x.AircraftSN)
	p := Plan{Method: methodFlyTo}
	add := func(ok bool, good, bad string) {
		text := good
		if !ok {
			text = bad
		}
		p.Checks = append(p.Checks, Check{ok, text})
	}
	fresh := l.Online && s.now().Sub(l.TS) <= freshFor && l.HasPosition() && l.Height != nil && l.Elevation != nil
	add(fresh, "ข้อมูลตำแหน่งเป็นปัจจุบัน", "ไม่มีข้อมูลตำแหน่งที่เป็นปัจจุบันจากโดรน")
	if !fresh {
		return p, nil // nothing else can be judged
	}
	if !l.Airborne {
		p.Method = methodTakeoff
		if !s.TakeoffEnabled {
			add(false, "", "ยังไม่เปิดใช้การขึ้นบินจากเว็บ ให้นักบินขึ้นบินก่อน")
		}
	}

	noFly, outside, err := s.Zones.PathBreach(ctx, *l.Lat, *l.Lng, t.Lat, t.Lng)
	if err != nil {
		return Plan{}, err
	}
	add(!outside, "เส้นทางอยู่ในเขตบินที่อนุญาต", "เส้นทางหรือจุดหมายอยู่นอกเขตบินที่อนุญาต")
	add(noFly == "", "ไม่ผ่านเขตห้ามบิน", fmt.Sprintf(`เส้นทางหรือจุดหมายผ่านเขตห้ามบิน "%s"`, noFly))

	// A takeoff c2-server did not see leaves the wrong takeoff point.
	known := home != nil && (l.HomeDist == nil ||
		math.Abs(telemetry.DistanceM(*l.Lat, *l.Lng, home[0], home[1])-*l.HomeDist) <= homeJitter)
	if !known {
		add(false, "", "ไม่ทราบจุดขึ้นบินที่แน่นอน จึงตรวจระยะและแบตเตอรี่ไม่ได้")
	} else {
		toTarget := telemetry.DistanceM(*l.Lat, *l.Lng, t.Lat, t.Lng)
		toHome := telemetry.DistanceM(t.Lat, t.Lng, home[0], home[1])
		text := fmt.Sprintf("ห่างจุดขึ้นบิน %.0f ม. (เพดาน %d ม.)", toHome, homeMax)
		add(toHome <= homeMax, text, text)
		if l.Battery == nil {
			add(false, "", "ไม่ทราบระดับแบตเตอรี่")
		} else {
			left := batteryLeft(*l.Battery, toTarget, toHome, t.MaxSpeed)
			text := fmt.Sprintf("แบตคาดว่าเหลือ %.0f%% เมื่อกลับถึงจุดขึ้นบิน (ต้องเกิน %d%%)", math.Max(0, math.Floor(left)), batteryKeep)
			add(left > batteryKeep, text, text)
		}
	}

	p.Takeoff, p.Height = ellipsoid(*l.Height, *l.Elevation, t.HeightAGL)
	if p.Height < ellipsoidMin {
		add(false, "", fmt.Sprintf("DJI ไม่รับความสูง ellipsoid ต่ำกว่า %d ม. ที่นี่ต้องเลือกความสูงอย่างน้อย %.0f ม.",
			ellipsoidMin, math.Ceil(ellipsoidMin-p.Takeoff)))
	}
	p.OK = failures(p.Checks) == ""
	return p, nil
}

// Check is a dry run for the confirmation dialog; the same checks run again
// when the command is sent.
func (s *Service) Check(ctx context.Context, id string, t Target, by Actor) (Plan, error) {
	if err := t.validate(); err != nil {
		return Plan{}, err
	}
	x, err := s.held(id, by)
	if err == nil {
		err = s.ready(x)
	}
	if err != nil {
		return Plan{}, err
	}
	return s.plan(ctx, x, t)
}

// fly sends the aircraft to a point: method is fly_to_point,
// fly_to_point_update (during a flight to a point) or takeoff_to_point.
func (s *Service) fly(ctx context.Context, id, method string, t Target, by Actor) (Command, error) {
	if err := t.validate(); err != nil {
		return Command{}, err
	}
	x, err := s.held(id, by)
	if err != nil {
		return Command{}, err
	}
	var before *Task
	var mine *Task
	cmd, err := s.call(ctx, x, by.UserID, method, true, func() (any, any, error) {
		if err := s.ready(x); err != nil {
			return nil, nil, err
		}
		pctx, cancel := context.WithTimeout(ctx, dbTimeout) // a stop waits for this
		defer cancel()
		p, err := s.plan(pctx, x, t)
		if err != nil {
			return nil, nil, err
		}
		if onGround := p.Method == methodTakeoff; p.OK && onGround != (method == methodTakeoff) {
			text := "โดรนบินอยู่แล้ว ใช้คำสั่งบินไปจุด"
			if onGround {
				text = "โดรนจอดอยู่ ใช้คำสั่งขึ้นบินไปจุด"
			}
			p.OK, p.Checks = false, append(p.Checks, Check{false, text})
		}
		if !p.OK {
			why := failures(p.Checks)
			s.record(ctx, by, audit.ActionControlBlocked, x.AircraftSN, map[string]any{"method": method, "why": why, "lat": t.Lat, "lng": t.Lng})
			return nil, nil, apperr.New(apperr.Conflict, "target_blocked", "ไม่ได้ส่งคำสั่ง: "+why)
		}

		s.mu.Lock()
		defer s.mu.Unlock()
		if x.State != StateAuthorized { // ended during the checks
			return nil, nil, ErrNotFound
		}
		before = x.Task
		task := Task{ID: uuid.NewString(), Kind: TaskFlyTo, Target: t, Status: "sent"}
		points := []map[string]any{{"latitude": round(t.Lat, 6), "longitude": round(t.Lng, 6), "height": p.Height}}
		var data map[string]any
		switch active := x.Task.active(); {
		case method == methodUpdate && !active:
			return nil, nil, ErrNoTask
		case method != methodUpdate && active:
			return nil, nil, ErrTaskActive
		case method == methodUpdate:
			task.ID, task.Kind = x.Task.ID, x.Task.Kind
			data = map[string]any{"max_speed": t.MaxSpeed, "points": points}
		case method == methodFlyTo:
			data = map[string]any{"fly_to_id": task.ID, "max_speed": t.MaxSpeed, "points": points}
		default:
			task.Kind = TaskTakeoff
			data = map[string]any{
				"flight_id": task.ID, "max_speed": t.MaxSpeed,
				// Ellipsoid as DJI's Dock documentation says; the Pilot one is silent.
				"target_latitude": round(t.Lat, 6), "target_longitude": round(t.Lng, 6), "target_height": p.Height,
				"security_takeoff_height": safeTakeoffHeight,
				"rth_mode":                1, // preset altitude
				"rth_altitude":            rthAltitude,
				"rc_lost_action":          2, // return home
				// 1: leave the flight to the point and do rc_lost_action.
				"commander_mode_lost_action": 1,
				"commander_flight_mode":      1, // preset height
				"commander_flight_height":    t.HeightAGL,
			}
		}
		mine = &task
		x.Task = mine
		s.changed(x)
		return data, data, nil
	})

	s.mu.Lock()
	if mine != nil && x.Task == mine {
		if err != nil {
			x.Task = before // refused or not sent
		} else if cmd.Status == StatusUnknown && mine.Status == "sent" {
			mine.Status = StatusUnknown
		}
		if x.State != StateEnded {
			s.changed(x)
		}
	}
	s.mu.Unlock()
	if err == nil {
		s.record(ctx, by, audit.ActionControlFly, x.AircraftSN, map[string]any{
			"method": method, "status": cmd.Status, "lat": t.Lat, "lng": t.Lng, "height_agl": t.HeightAGL, "max_speed": t.MaxSpeed,
		})
	}
	return cmd, err
}

func (s *Service) FlyTo(ctx context.Context, id string, t Target, by Actor) (Command, error) {
	return s.fly(ctx, id, methodFlyTo, t, by)
}

func (s *Service) UpdateFlyTo(ctx context.Context, id string, t Target, by Actor) (Command, error) {
	return s.fly(ctx, id, methodUpdate, t, by)
}

func (s *Service) Takeoff(ctx context.Context, id string, t Target, by Actor) (Command, error) {
	return s.fly(ctx, id, methodTakeoff, t, by)
}

// Stop, ReturnHome and CancelReturn only need the right itself: nothing may
// keep an operator from stopping the aircraft, not even a full disk.
func (s *Service) Stop(ctx context.Context, id string, by Actor) (Command, error) {
	return s.simple(ctx, id, methodStop, by)
}

func (s *Service) ReturnHome(ctx context.Context, id string, by Actor) (Command, error) {
	return s.simple(ctx, id, methodRTH, by)
}

func (s *Service) CancelReturn(ctx context.Context, id string, by Actor) (Command, error) {
	return s.simple(ctx, id, methodRTHCancel, by)
}

func (s *Service) simple(ctx context.Context, id, method string, by Actor) (Command, error) {
	x, err := s.held(id, by)
	if err != nil {
		return Command{}, err
	}
	var flight *Task
	cmd, err := s.call(ctx, x, by.UserID, method, false, func() (any, any, error) {
		s.mu.Lock()
		flight = x.Task
		s.mu.Unlock()
		return map[string]any{}, map[string]any{}, s.ready(x)
	})
	if err != nil {
		return Command{}, err
	}
	s.mu.Lock()
	// Stopping or returning ends the flight to the point.
	if method != methodRTHCancel && cmd.Status == StatusOK && x.Task == flight && x.Task.active() && x.State != StateEnded {
		x.Task.Status = "wayline_cancel"
		s.changed(x)
	}
	s.mu.Unlock()
	s.record(ctx, by, audit.ActionControlCommand, x.AircraftSN, map[string]any{"method": method, "status": cmd.Status})
	return cmd, nil
}

// Camera takes a photo, resets the gimbal or zooms with the main camera.
func (s *Service) Camera(ctx context.Context, id, action string, zoom float64, by Actor) (Command, error) {
	x, err := s.held(id, by)
	if err != nil {
		return Command{}, err
	}
	index, err := s.Cameras.MainCamera(ctx, x.RCSN, x.AircraftSN)
	if err != nil {
		return Command{}, err
	}
	if index == "" {
		return Command{}, ErrNoCamera
	}
	data := map[string]any{"payload_index": index}
	var method string
	switch {
	case action == "photo":
		method = methodPhoto
	case action == "gimbal_reset":
		method, data["reset_mode"] = methodGimbal, 0
	case action == "zoom" && zoom >= 2 && zoom <= 200:
		method, data["camera_type"], data["zoom_factor"] = methodZoom, "zoom", zoom
	default:
		return Command{}, ErrCameraInput
	}
	cmd, err := s.callDRC(ctx, x, by.UserID, method, data)
	if err != nil {
		return Command{}, err
	}
	s.record(ctx, by, audit.ActionControlCommand, x.AircraftSN, map[string]any{"method": method, "status": cmd.Status})
	return cmd, nil
}
