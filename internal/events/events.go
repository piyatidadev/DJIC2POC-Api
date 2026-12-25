// Package events stores device events (HMS alarms, return to home, stick
// control lost) from thing/product/{gateway_sn}/events, flights that break the
// zones, takeoffs, landings, low battery, strong wind, weak video link and
// started live video, in hms_event.
// Service receives them; Store and the handler package serve /api/v1/alerts.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	fleet "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
)

// Levels of hms_event, as DJI numbers them.
const (
	LevelNotice  = 0
	LevelCaution = 1
	LevelWarning = 2
)

const (
	methodHMS             = "hms"
	methodReturnHome      = "return_home_info"
	methodJoystickInvalid = "joystick_invalid_notify"

	codeNoFly       = "zone_nofly"
	codeOutsideZone = "zone_outside"
	codeTakeoff     = "flight_started"
	codeLanded      = "flight_ended"
	codeBattery     = "battery_low"
	codeWind        = "wind_high"
	codeLink        = "link_weak"
	codeLive        = "live_start_push"

	batteryLow = 45  // percent (doc)
	windHigh   = 100 // 0.1 m/s; the Matrice 4 series is rated for 12 m/s

	maxAlarms  = 20 // DJI's limit per hms message
	maxCodeLen = 64
	// The same notice again within this time is one event: the return path is
	// sent again whenever it changes, and GPS jitters across a zone's border.
	repeatWithin = 2 * time.Minute
)

// Event is a new hms_event row.
type Event struct {
	SN      string
	Level   int
	Code    string // DJI alarm code, the method for events that have none, or a code* above
	Module  *int16
	Message string
	TS      time.Time
}

// Devices is the fleet module.
type Devices interface {
	Device(ctx context.Context, sn string) (fleet.Device, error) // fleet.ErrDeviceNotFound
}

type Inserter interface {
	Insert(ctx context.Context, e Event) error
}

// Zones is the geo module.
type Zones interface {
	Breach(ctx context.Context, lat, lng float64) (noFly string, outside bool, err error)
}

type Service struct {
	devices Devices
	zones   Zones
	store   Inserter
	log     zerolog.Logger

	// shortcut: kept in memory, so an alarm still on is stored again after a
	// restart; load the last rows at start if that gets noisy.
	mu     sync.Mutex
	alarms map[string]map[string]bool // gateway SN → alarms in its last hms message
	heard  map[string]time.Time       // aircraft SN + code + message → last time heard
}

func New(d Devices, z Zones, s Inserter, log zerolog.Logger) *Service {
	return &Service{devices: d, zones: z, store: s, log: log, alarms: map[string]map[string]bool{}, heard: map[string]time.Time{}}
}

// OnEvent is the mqttbridge sink for thing/product/{gateway_sn}/events.
func (s *Service) OnEvent(ctx context.Context, m mqttbridge.Message) {
	var err error
	switch m.Method {
	case methodHMS:
		err = s.onHMS(ctx, m)
	case methodReturnHome:
		err = s.onNotice(ctx, m, LevelNotice, "กำลังบินกลับจุดขึ้นบิน")
	case methodJoystickInvalid:
		var d struct {
			Reason *int `json:"reason"`
		}
		if err = json.Unmarshal(m.Data, &d); err == nil {
			err = s.onNotice(ctx, m, LevelCaution, joystickMessage(d.Reason))
		}
	}
	if err != nil {
		s.log.Warn().Err(err).Str("sn", m.SN).Str("method", m.Method).Msg("events.handle")
	}
}

// onHMS stores the alarms that were not in the gateway's previous message:
// every hms message lists all alarms that are on, and a missing one is over.
func (s *Service) onHMS(ctx context.Context, m mqttbridge.Message) error {
	var d struct {
		List []struct {
			Level      int     `json:"level"`
			Module     *int16  `json:"module"`
			Code       string  `json:"code"`
			DeviceType string  `json:"device_type"`
			InTheSky   int     `json:"in_the_sky"`
			Args       hmsArgs `json:"args"`
		} `json:"list"`
	}
	if err := json.Unmarshal(m.Data, &d); err != nil {
		return err
	}
	rc, aircraft, err := s.resolve(ctx, m.SN)
	if err != nil {
		return err
	}
	s.mu.Lock()
	before := s.alarms[m.SN]
	s.mu.Unlock()
	now := map[string]bool{}
	var errs []error
	for _, a := range d.List[:min(len(d.List), maxAlarms)] {
		sn := aircraft
		if strings.HasPrefix(a.DeviceType, "2-") { // DJI domain 2 = remote controller
			sn = rc
		}
		if sn == "" || a.Code == "" || len(a.Code) > maxCodeLen {
			continue
		}
		message := hmsMessage(a.Code, a.InTheSky == 1, a.Args)
		key := sn + " " + a.Code
		if a.Args.Sensor != nil { // the left and the right battery are two alarms
			key += " " + strconv.Itoa(*a.Args.Sensor)
		}
		if now[key] {
			continue
		}
		if !before[key] {
			if err := s.store.Insert(ctx, Event{
				SN: sn, Level: min(max(a.Level, LevelNotice), LevelWarning), Code: a.Code, Module: a.Module,
				Message: message, TS: m.Received,
			}); err != nil {
				errs = append(errs, err) // not remembered, so the next message tries again
				continue
			}
		}
		now[key] = true
	}
	s.mu.Lock()
	s.alarms[m.SN] = now
	s.mu.Unlock()
	return errors.Join(errs...)
}

// onNotice stores an event about the aircraft, once while it keeps repeating.
func (s *Service) onNotice(ctx context.Context, m mqttbridge.Message, level int, message string) error {
	_, sn, err := s.resolve(ctx, m.SN)
	if err != nil || sn == "" {
		return err
	}
	return s.notice(ctx, Event{SN: sn, Level: level, Code: m.Method, Message: message, TS: m.Received})
}

// OnFix checks the position of a flying, approved aircraft against the zones.
// The live map shows the same messages (zoneBreach in the web client).
func (s *Service) OnFix(ctx context.Context, sn string, lat, lng float64, at time.Time) error {
	noFly, outside, err := s.zones.Breach(ctx, lat, lng)
	if err != nil {
		return err
	}
	e := Event{SN: sn, Level: LevelWarning, TS: at}
	switch {
	case noFly != "":
		e.Code, e.Message = codeNoFly, fmt.Sprintf(`อยู่ในเขตห้ามบิน "%s"`, noFly)
	case outside:
		e.Code, e.Message = codeOutsideZone, "อยู่นอกเขตที่อนุญาต"
	default:
		return nil
	}
	return s.notice(ctx, e)
}

// OnVitals checks what a flying, approved aircraft reports, once a second;
// nil = not reported. wind is in 0.1 m/s.
func (s *Service) OnVitals(ctx context.Context, sn string, battery *int, wind *float64, weakLink bool, at time.Time) error {
	var errs []error
	// The messages hold no reading: notice tells repeats apart by their text.
	if battery != nil && *battery < batteryLow {
		errs = append(errs, s.notice(ctx, Event{SN: sn, Level: LevelCaution, Code: codeBattery, TS: at,
			Message: fmt.Sprintf("แบตเตอรี่ต่ำกว่า %d%% แนะนำวางแผนกลับจุดขึ้นบิน", batteryLow)}))
	}
	if wind != nil && *wind >= windHigh {
		errs = append(errs, s.notice(ctx, Event{SN: sn, Level: LevelCaution, Code: codeWind, TS: at,
			Message: "ลมแรงที่ระดับความสูงปัจจุบัน"}))
	}
	if weakLink {
		errs = append(errs, s.notice(ctx, Event{SN: sn, Level: LevelWarning, Code: codeLink, TS: at,
			Message: "สัญญาณภาพอ่อน ภาพอาจหยุดชั่วคราว"}))
	}
	return errors.Join(errs...)
}

// OnTakeoff and OnLanded store the ends of a flight, each heard once.
func (s *Service) OnTakeoff(ctx context.Context, sn string, at time.Time) error {
	return s.store.Insert(ctx, Event{SN: sn, Level: LevelNotice, Code: codeTakeoff, Message: "ขึ้นบินแล้ว", TS: at})
}

func (s *Service) OnLanded(ctx context.Context, sn string, returnedHome bool, at time.Time) error {
	msg := "ลงจอดแล้ว"
	if returnedHome {
		msg = "กลับจุดขึ้นบินและลงจอดแล้ว"
	}
	return s.store.Insert(ctx, Event{SN: sn, Level: LevelNotice, Code: codeLanded, Message: msg, TS: at})
}

// OnLiveStart hears that the controller accepted a live_start_push.
func (s *Service) OnLiveStart(ctx context.Context, sn string, at time.Time) error {
	return s.store.Insert(ctx, Event{SN: sn, Level: LevelNotice, Code: codeLive, Message: "เริ่มส่งภาพสด RTMP สำเร็จ", TS: at})
}

// notice stores e unless the same one was heard within repeatWithin.
func (s *Service) notice(ctx context.Context, e Event) error {
	key := e.SN + " " + e.Code + " " + e.Message
	s.mu.Lock()
	last, ok := s.heard[key]
	s.mu.Unlock()
	if !ok || e.TS.Sub(last) >= repeatWithin {
		if err := s.store.Insert(ctx, e); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.heard[key] = e.TS
	s.mu.Unlock()
	return nil
}

// resolve returns the controller and its aircraft, each empty unless
// approved: nothing from other devices may reach users. Without a paired
// aircraft, events count as the controller's.
func (s *Service) resolve(ctx context.Context, gateway string) (rc, aircraft string, err error) {
	g, err := s.devices.Device(ctx, gateway)
	if errors.Is(err, fleet.ErrDeviceNotFound) {
		return "", "", nil
	}
	if err != nil || g.Status != fleet.StatusActive {
		return "", "", err
	}
	if g.LinkedSN == nil {
		return g.SN, g.SN, nil
	}
	a, err := s.devices.Device(ctx, *g.LinkedSN)
	if err != nil {
		return "", "", err
	}
	if a.Status != fleet.StatusActive {
		return g.SN, "", nil
	}
	return g.SN, a.SN, nil
}

func joystickMessage(reason *int) string {
	why := "ไม่ทราบสาเหตุ"
	if reason != nil {
		switch *reason {
		case 0:
			why = "รีโมตขาดการเชื่อมต่อ"
		case 1:
			why = "แบตเตอรี่ต่ำ กำลังบินกลับ"
		case 2:
			why = "แบตเตอรี่ต่ำ กำลังลงจอด"
		case 3:
			why = "ใกล้เขตห้ามบิน"
		case 4:
			why = "รีโมตดึงสิทธิ์ควบคุมคืน"
		}
	}
	return "การควบคุมจาก cloud หยุดทำงาน: " + why
}
