// Package control is click-to-fly: one operator at a time asks the pilot for
// flight control of an aircraft, then sends it to points on the map. Every
// target passes the gates in gates.go first, every command is written to
// command_log before it leaves, and the pilot can take control back at any
// moment (doc: Click-to-fly).
//
// Message formats: DJI Cloud API, RC Plus 2, "Live Flight Controls"
// (services, events) and "Remote Control" (drc/down, drc/up).
package control

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	fleet "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
	telemetry "gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

const (
	StateRequested  = "requested"  // waiting for the pilot, then for the DRC link
	StateAuthorized = "authorized" // commands are allowed
	StateEnded      = "ended"

	ReasonReleased      = "released"
	ReasonAdmin         = "released_by_admin"
	ReasonDenied        = "pilot_denied"
	ReasonTimeout       = "pilot_timeout"
	ReasonRevoked       = "pilot_revoked"
	ReasonLinkLost      = "link_lost"
	ReasonRestart       = "server_restart"
	ReasonNoReply       = "controller_no_reply"
	ReasonDRC           = "drc_failed"
	ReasonAccessRevoked = "access_revoked" // user or device lost the right during the session

	StatusOK      = "ok"
	StatusFailed  = "failed"
	StatusUnknown = "timeout" // no answer: the aircraft may still have done it

	TaskFlyTo   = "flyto"
	TaskTakeoff = "takeoff"

	methodAuth      = "cloud_control_auth_request"
	methodRelease   = "cloud_control_release"
	methodNotify    = "cloud_control_auth_notify"
	methodDRCEnter  = "drc_mode_enter"
	methodDRCExit   = "drc_mode_exit"
	methodHeartbeat = "heart_beat"

	replyTimeout   = 10 * time.Second
	publishTimeout = 5 * time.Second
	dbTimeout      = 2 * time.Second // a database that hangs must not hold up a stop
	pilotTimeout   = 60 * time.Second
	linkLostAfter  = 5 * time.Minute
	watchEvery     = 5 * time.Second
	drcRetryEvery  = 10 * time.Second
	orphanEvery    = 30 * time.Second
	drcLoginTTL    = 24 * time.Hour

	keyFlight = "flight"
)

var (
	ErrNotFound    = apperr.New(apperr.NotFound, "control_not_found", "สิทธิ์ควบคุมนี้สิ้นสุดแล้ว")
	ErrNotHolder   = apperr.New(apperr.Forbidden, "not_control_holder", "ผู้ใช้อื่นเป็นผู้ควบคุมลำนี้อยู่")
	ErrHeld        = apperr.New(apperr.Conflict, "control_held", "มีผู้ควบคุมหรือกำลังขอสิทธิ์ลำนี้อยู่แล้ว")
	ErrClosing     = apperr.New(apperr.Conflict, "control_closing", "กำลังคืนสิทธิ์รอบก่อนให้นักบิน ลองใหม่ในไม่กี่วินาที")
	ErrNotReady    = apperr.New(apperr.Conflict, "control_not_authorized", "นักบินยังไม่ได้ให้สิทธิ์ควบคุม")
	ErrNotActive   = apperr.New(apperr.Conflict, "device_not_active", "โดรนหรือรีโมตยังไม่ได้รับอนุมัติ")
	ErrNoGateway   = apperr.New(apperr.Conflict, "no_controller", "โดรนไม่ได้เชื่อมกับรีโมตอยู่")
	ErrCapability  = apperr.New(apperr.Conflict, "cannot_fly", "ลำนี้ไม่ได้เปิดให้สั่งบินจากเว็บ")
	ErrController  = apperr.New(apperr.Conflict, "controller_unsupported", "รีโมตรุ่นนี้ไม่รองรับการสั่งบินจากเว็บ ต้องใช้ RC Plus 2")
	ErrNoReply     = apperr.New(apperr.Unavailable, "controller_no_reply", "รีโมตไม่ตอบคำสั่ง ตรวจว่า Pilot 2 เปิดและออนไลน์อยู่")
	ErrNoBroker    = apperr.New(apperr.Unavailable, "mqtt_unavailable", "ยังไม่ได้เชื่อมต่อ MQTT คำสั่งยังไม่ถูกส่ง")
	ErrTaskActive  = apperr.New(apperr.Conflict, "task_active", "โดรนกำลังบินไปจุดอยู่ ให้เปลี่ยนจุดหรือหยุดก่อน")
	ErrNoTask      = apperr.New(apperr.Conflict, "no_task", "โดรนไม่ได้กำลังบินไปจุดใด")
	ErrNoCamera    = apperr.New(apperr.Conflict, "no_camera", "รีโมตยังไม่ได้แจ้งว่ามีกล้องใด ให้เชื่อมต่อ Pilot 2 ใหม่แล้วลองอีกครั้ง")
	ErrCameraInput = apperr.New(apperr.Invalid, "invalid_camera_action", "action ต้องเป็น photo, gimbal_reset หรือ zoom (zoom_factor 2 ถึง 200)")
)

// Actor is the user behind a request.
type Actor struct {
	UserID, Username, IP string
	Admin                bool
}

// Session is what the console sees, over HTTP and the WebSocket.
type Session struct {
	ID         string    `json:"id"`
	AircraftSN string    `json:"aircraft_sn"`
	RCSN       string    `json:"rc_sn"`
	UserID     string    `json:"-"`
	Holder     string    `json:"holder"` // username
	State      string    `json:"state"`
	StartedAt  time.Time `json:"started_at"`
	EndReason  string    `json:"end_reason,omitempty" db:"-"`
	Task       *Task     `json:"task,omitempty" db:"-"`
}

// Task is the flight to a point under way, or the last one.
type Task struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Target        // zero when c2-server restarted during the flight
	// sent, timeout (no answer), or DJI's status from the progress events.
	Status            string   `json:"status"`
	RemainingDistance *float64 `json:"remaining_distance,omitempty"` // m
	RemainingTime     *float64 `json:"remaining_time,omitempty"`     // s
}

func (t *Task) active() bool {
	return t != nil && !slices.Contains([]string{"wayline_ok", "wayline_cancel", "wayline_failed", "task_finish"}, t.Status)
}

// Command is the outcome of one command.
type Command struct {
	TID    string `json:"tid"`
	Method string `json:"method"`
	Status string `json:"status"` // ok or timeout; a refusal is an error
}

// Sent is a new command_log row.
type Sent struct {
	SessionID, GatewaySN, TID, BID, Method, UserID string // SessionID and UserID may be empty
	Payload                                        any
}

// Rows is the database side (Store). Its unique index on open sessions is the
// lock: one holder per aircraft, also across restarts.
type Rows interface {
	Create(ctx context.Context, s Session) error // ErrHeld
	Authorize(ctx context.Context, id string) error
	End(ctx context.Context, id, reason string) error
	Open(ctx context.Context) ([]Session, error)
	// Allowed: the user is still an operator, the devices still approved to fly.
	Allowed(ctx context.Context, id string) (bool, error)
	LogSent(ctx context.Context, c Sent) error
	LogReply(ctx context.Context, tid, gatewaySN string, result int, reply json.RawMessage) error
	LogTimeout(ctx context.Context, tid string) error
}

type Devices interface {
	Device(ctx context.Context, sn string) (fleet.Device, error)
}

type MQTT interface {
	Publish(ctx context.Context, topic string, qos byte, payload []byte) error
	IsConnected() bool
}

// DRCUsers makes the broker login Pilot 2 uses for its DRC connection.
type DRCUsers interface {
	GrantDRC(ctx context.Context, rcSN string) (username, password string, err error)
	RevokeDRC(ctx context.Context, rcSN string) error
}

// Telemetry returns an aircraft's live status and its takeoff point as
// [lat, lng], nil when unknown.
type Telemetry interface {
	Current(sn string) (l telemetry.Live, takeoff *[2]float64)
}

type Zones interface {
	PathBreach(ctx context.Context, fromLat, fromLng, toLat, toLng float64) (noFly string, outside bool, err error)
}

type Cameras interface {
	// MainCamera returns the payload index (e.g. "99-0-0"), "" when unknown.
	MainCamera(ctx context.Context, gatewaySN, aircraftSN string) (string, error)
}

type Deps struct {
	Rows      Rows
	Devices   Devices
	MQTT      MQTT // nil without a broker
	DRC       DRCUsers
	BrokerURL string // what Pilot 2 connects to: ssl://host:8883
	Telemetry Telemetry
	Zones     Zones
	Cameras   Cameras
	Audit     audit.Recorder
	Publish   func(Session) // to the WebSocket clients; must not block
	// TakeoffEnabled opens takeoff_to_point. Off until a test with a real
	// aircraft shows what DJI measures target_height from.
	TakeoffEnabled bool
	Log            zerolog.Logger
}

type Service struct {
	Deps
	now   func() time.Time
	reply time.Duration

	mu      sync.Mutex
	open    map[string]*session  // id → session that has not ended
	closing map[string]bool      // controller SN → the last session is still being handed back
	orphan  map[string]time.Time // controller SN → when a leftover right was last released
	waiting map[string]waiter    // tid, or drcKey, of a command waiting for its answer
}

type session struct {
	Session               // guarded by Service.mu, like the fields below
	accepted bool         // the pilot said yes
	heard    time.Time    // last message from the controller
	drcDown  bool         // the DRC link must be opened again
	drcAt    time.Time    // last attempt to open it
	send     sync.Mutex   // held from the checks of a command until it is published
	seq      atomic.Int64 // drc/down sequence number
}

type waiter struct {
	tid, gateway string
	result       chan int
}

func New(d Deps) *Service {
	return &Service{
		Deps: d, now: time.Now, reply: replyTimeout,
		open: map[string]*session{}, closing: map[string]bool{}, orphan: map[string]time.Time{}, waiting: map[string]waiter{},
	}
}

func (s *Service) newSession(v Session) *session {
	x := &session{Session: v, heard: s.now()}
	x.seq.Store(s.now().Unix()) // keeps rising across a restart
	return x
}

// view copies the session for readers outside the lock. Call with s.mu held.
func (x *session) view() Session {
	v := x.Session
	if v.Task != nil {
		t := *v.Task
		v.Task = &t
	}
	return v
}

// changed tells the consoles. Call with s.mu held, so they hear it in order.
func (s *Service) changed(x *session) { s.Publish(x.view()) }

// Sessions lists the open ones, for a console that just connected.
func (s *Service) Sessions() []Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Session, 0, len(s.open))
	for _, x := range s.open {
		out = append(out, x.view())
	}
	return out
}

func (s *Service) byGateway(gw string) *session {
	for _, x := range s.open {
		if x.RCSN == gw {
			return x
		}
	}
	return nil
}

// Resume takes up the sessions a restart left open: an authorized one goes on
// (AT-19), one still waiting for the pilot ends. Call it before messages flow.
func (s *Service) Resume(ctx context.Context) error {
	rows, err := s.Rows.Open(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		x := s.newSession(r)
		x.accepted = r.State == StateAuthorized
		s.mu.Lock()
		s.open[r.ID] = x
		s.mu.Unlock()
		if !x.accepted {
			s.end(x, ReasonRestart, Actor{})
		}
	}
	return nil
}

// Run sends the heartbeats and watches the sessions until ctx ends.
func (s *Service) Run(ctx context.Context) {
	go func() {
		t := time.NewTicker(watchEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.watch(ctx)
			}
		}
	}()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.tick(ctx)
		}
	}
}

func (s *Service) all() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.open))
	for _, x := range s.open {
		out = append(out, x)
	}
	return out
}

// tick runs once a second: heartbeats, and requests the pilot left unanswered.
func (s *Service) tick(ctx context.Context) {
	for _, x := range s.all() {
		now := s.now()
		s.mu.Lock()
		state, accepted := x.State, x.accepted
		reopen := state == StateAuthorized && x.drcDown && now.Sub(x.drcAt) >= drcRetryEvery
		s.mu.Unlock()
		switch {
		case state == StateRequested && !accepted && now.Sub(x.StartedAt) >= pilotTimeout:
			s.end(x, ReasonTimeout, Actor{})
		case reopen:
			go s.enterDRC(context.WithoutCancel(ctx), x)
		case state == StateAuthorized:
			s.beat(ctx, x, now)
		}
	}
}

func (s *Service) beat(ctx context.Context, x *session, now time.Time) {
	if s.MQTT == nil || !s.MQTT.IsConnected() {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"method": methodHeartbeat, "seq": x.seq.Add(1), "data": map[string]any{"timestamp": now.UnixMilli()},
	})
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := s.MQTT.Publish(ctx, "thing/product/"+x.RCSN+"/drc/down", 0, b); err != nil {
		s.Log.Warn().Err(err).Str("gateway", x.RCSN).Msg("control.heartbeat")
	}
}

// watch ends sessions whose link is gone or whose user or devices lost the right.
func (s *Service) watch(ctx context.Context) {
	for _, x := range s.all() {
		l, _ := s.Telemetry.Current(x.AircraftSN)
		s.mu.Lock()
		state, heard := x.State, x.heard
		s.mu.Unlock()
		if state == StateRequested { // its row may not be written yet; tick ends it
			continue
		}
		if l.TS.After(heard) {
			heard = l.TS
		}
		if s.now().Sub(heard) >= linkLostAfter {
			s.end(x, ReasonLinkLost, Actor{})
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		ok, err := s.Rows.Allowed(cctx, x.ID)
		cancel()
		if err != nil {
			s.Log.Warn().Err(err).Msg("control.allowed")
		} else if !ok {
			s.end(x, ReasonAccessRevoked, Actor{})
		}
	}
}

// pair returns the aircraft with its controller once both may be flown from
// the console.
func (s *Service) pair(ctx context.Context, sn string) (rcSN string, err error) {
	a, err := s.Devices.Device(ctx, sn)
	if err != nil {
		return "", err
	}
	if a.Kind != fleet.KindAircraft || a.Capability != fleet.CapFly {
		return "", ErrCapability
	}
	if a.Status != fleet.StatusActive {
		return "", ErrNotActive
	}
	if a.LinkedSN == nil {
		return "", ErrNoGateway
	}
	g, err := s.Devices.Device(ctx, *a.LinkedSN)
	if err != nil {
		return "", err
	}
	if g.Status != fleet.StatusActive {
		return "", ErrNotActive
	}
	if !fleet.LookupModel(g.Domain, g.Type, g.SubType).Features.FlyTo {
		return "", ErrController
	}
	return g.SN, nil
}

// Request asks the pilot for flight control. It returns once the controller
// has shown the question; the answer arrives over the WebSocket.
func (s *Service) Request(ctx context.Context, sn string, by Actor) (Session, error) {
	rc, err := s.pair(ctx, sn)
	if err != nil {
		return Session{}, err
	}
	x := s.newSession(Session{
		ID: uuid.NewString(), AircraftSN: sn, RCSN: rc, UserID: by.UserID, Holder: by.Username,
		State: StateRequested, StartedAt: s.now(),
	})
	s.mu.Lock()
	if s.closing[rc] {
		s.mu.Unlock()
		return Session{}, ErrClosing
	}
	for _, o := range s.open {
		if o.RCSN == rc || o.AircraftSN == sn {
			s.mu.Unlock()
			return Session{}, ErrHeld
		}
	}
	s.open[x.ID] = x // holds the place while the row is written
	s.mu.Unlock()
	if err := s.Rows.Create(ctx, x.Session); err != nil {
		s.mu.Lock()
		delete(s.open, x.ID)
		s.mu.Unlock()
		return Session{}, err
	}
	s.mu.Lock()
	s.changed(x)
	s.mu.Unlock()
	s.record(ctx, by, audit.ActionControlRequest, sn, nil)

	cmd, err := s.call(ctx, x, by.UserID, methodAuth, true, plain(map[string]any{
		"user_id": by.UserID, "user_callsign": by.Username, "control_keys": []string{keyFlight},
	}))
	if err == nil && cmd.Status != StatusOK {
		err = ErrNoReply
	}
	if err != nil {
		s.end(x, ReasonNoReply, Actor{})
		return Session{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return x.view(), nil
}

// Release gives control back to the pilot. An admin may release anyone's.
func (s *Service) Release(_ context.Context, id string, by Actor) error {
	x, err := s.held(id, by)
	reason := ReasonReleased
	if err == ErrNotHolder && by.Admin { //nolint:errorlint // our own sentinel, never wrapped
		err, reason = nil, ReasonAdmin
	}
	if err != nil {
		return err
	}
	s.end(x, reason, by)
	return nil
}

// held returns an open session. The error is ErrNotHolder, with the session,
// when it belongs to someone else.
func (s *Service) held(id string, by Actor) (*session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.open[id]
	if x == nil {
		return nil, ErrNotFound
	}
	if x.UserID != by.UserID {
		return x, ErrNotHolder
	}
	return x, nil
}

// ready is checked again right before a command leaves.
func (s *Service) ready(x *session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch x.State {
	case StateAuthorized:
		return nil
	case StateEnded:
		return ErrNotFound
	}
	return ErrNotReady
}

// end closes a session once: commands stop at once, the controller is told in
// the background.
func (s *Service) end(x *session, reason string, by Actor) {
	s.mu.Lock()
	if x.State == StateEnded {
		s.mu.Unlock()
		return
	}
	accepted, flying := x.accepted, x.Task.active()
	x.State, x.EndReason = StateEnded, reason
	delete(s.open, x.ID)
	s.closing[x.RCSN] = true
	s.changed(x)
	s.mu.Unlock()
	go s.handBack(x, reason, by, accepted, flying)
}

func (s *Service) handBack(x *session, reason string, by Actor, accepted, flying bool) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	send := func(method string, data any) {
		if _, err := s.call(ctx, x, by.UserID, method, false, plain(data)); err != nil {
			s.Log.Warn().Err(err).Str("gateway", x.RCSN).Str("method", method).Msg("control.hand_back")
		}
	}
	byPilot := reason == ReasonDenied || reason == ReasonRevoked
	if flying && !byPilot {
		send(methodStop, map[string]any{}) // hovers until the pilot takes over
	}
	saved := s.saveEnd(ctx, x.ID, reason)
	s.record(ctx, by, audit.ActionControlEnd, x.AircraftSN, map[string]any{"reason": reason, "holder": x.Holder})
	if accepted {
		send(methodDRCExit, map[string]any{})
	}
	if !byPilot {
		send(methodRelease, map[string]any{"control_keys": []string{keyFlight}})
	}
	if accepted {
		if err := s.DRC.RevokeDRC(ctx, x.RCSN); err != nil {
			s.Log.Warn().Err(err).Str("gateway", x.RCSN).Msg("control.drc_revoke")
		}
	}
	s.mu.Lock()
	delete(s.closing, x.RCSN)
	s.mu.Unlock()
	// An open row would come back to life at the next start, and blocks the aircraft.
	for saved != nil {
		s.Log.Error().Err(saved).Str("session", x.ID).Msg("control.end_not_saved")
		time.Sleep(5 * time.Second)
		saved = s.saveEnd(context.Background(), x.ID, reason)
	}
}

func (s *Service) saveEnd(ctx context.Context, id, reason string) error {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return s.Rows.End(ctx, id, reason)
}

// enterDRC opens the DRC link and, the first time, turns the session authorized.
func (s *Service) enterDRC(ctx context.Context, x *session) {
	s.mu.Lock()
	first := x.State == StateRequested
	x.drcAt = s.now()
	s.mu.Unlock()

	err := func() error {
		user, pass, err := s.DRC.GrantDRC(ctx, x.RCSN)
		if err != nil {
			return err
		}
		u, err := url.Parse(s.BrokerURL)
		if err != nil {
			return err
		}
		data := func(password string) map[string]any {
			return map[string]any{
				"mqtt_broker": map[string]any{
					"address": u.Host, "client_id": user, "username": user, "password": password,
					"expire_time": s.now().Add(drcLoginTTL).Unix(),
					"enable_tls":  u.Scheme == "ssl" || u.Scheme == "tls" || u.Scheme == "mqtts",
				},
				// Not used yet: positions come from the normal osd.
				"osd_frequency": 1, "hsi_frequency": 1,
			}
		}
		cmd, err := s.call(ctx, x, x.UserID, methodDRCEnter, true, func() (any, any, error) {
			return data(pass), data("***"), nil
		})
		if err == nil && cmd.Status != StatusOK {
			err = ErrNoReply
		}
		if err == nil && first {
			err = s.Rows.Authorize(ctx, x.ID)
		}
		return err
	}()

	s.mu.Lock()
	ended := x.State == StateEnded
	if err == nil && !ended {
		x.drcDown = false
		if first {
			x.State = StateAuthorized
			s.changed(x)
		}
	}
	s.mu.Unlock()
	switch {
	case ended:
		_ = s.DRC.RevokeDRC(ctx, x.RCSN) // handBack may have run before the login was made
	case err != nil:
		s.Log.Warn().Err(err).Str("gateway", x.RCSN).Msg("control.drc_enter")
		if first {
			s.end(x, ReasonDRC, Actor{})
		}
	}
}

// ---- commands ----

// prepare returns the data to send and the version to log. It runs with the
// session's send lock held, so checks and publishing cannot interleave with
// another command.
type prepare func() (data, logged any, err error)

func plain(data any) prepare { return func() (any, any, error) { return data, data, nil } }

// call sends a service command and waits for the answer. strict: do not send
// what cannot be logged. A missing answer is StatusUnknown, not an error.
func (s *Service) call(ctx context.Context, x *session, userID, method string, strict bool, p prepare) (Command, error) {
	x.send.Lock()
	data, logged, err := p()
	var w waiter
	if err == nil {
		tid := uuid.NewString()
		w, err = s.post(ctx, tid, "services", strict,
			Sent{SessionID: x.ID, GatewaySN: x.RCSN, TID: tid, BID: x.ID, Method: method, UserID: userID, Payload: logged},
			map[string]any{"tid": tid, "bid": x.ID, "timestamp": s.now().UnixMilli(), "method": method, "data": data})
	}
	x.send.Unlock()
	if err != nil {
		return Command{}, err
	}
	return s.await(ctx, w, w.tid, method)
}

func drcKey(gateway string, seq int64) string { return gateway + "#" + strconv.FormatInt(seq, 10) }

// callDRC sends a command over the DRC link (drc/down), which has a sequence
// number instead of a tid.
func (s *Service) callDRC(ctx context.Context, x *session, userID, method string, data any) (Command, error) {
	x.send.Lock()
	err := s.ready(x)
	seq := x.seq.Add(1)
	key := drcKey(x.RCSN, seq)
	var w waiter
	if err == nil {
		w, err = s.post(ctx, key, "drc/down", true,
			Sent{SessionID: x.ID, GatewaySN: x.RCSN, TID: uuid.NewString(), BID: x.ID, Method: method, UserID: userID, Payload: data},
			map[string]any{"method": method, "seq": seq, "data": data})
	}
	x.send.Unlock()
	if err != nil {
		return Command{}, err
	}
	return s.await(ctx, w, key, method)
}

func (s *Service) post(ctx context.Context, key, topic string, strict bool, row Sent, msg any) (waiter, error) {
	// Checked first: the client would keep a message and send it after a
	// reconnect, when the aircraft is somewhere else.
	if s.MQTT == nil || !s.MQTT.IsConnected() {
		return waiter{}, ErrNoBroker
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return waiter{}, err
	}
	lctx, lcancel := context.WithTimeout(ctx, dbTimeout)
	defer lcancel()
	if err := s.Rows.LogSent(lctx, row); err != nil {
		if strict {
			return waiter{}, err
		}
		s.Log.Error().Err(err).Str("method", row.Method).Msg("control.command_not_logged")
	}
	w := waiter{tid: row.TID, gateway: row.GatewaySN, result: make(chan int, 1)}
	s.mu.Lock()
	s.waiting[key] = w
	s.mu.Unlock()
	pctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if err := s.MQTT.Publish(pctx, "thing/product/"+row.GatewaySN+"/"+topic, 1, b); err != nil {
		// It may still have left, so wait for the answer like any other.
		s.Log.Warn().Err(err).Str("gateway", row.GatewaySN).Str("method", row.Method).Msg("control.publish")
	}
	return w, nil
}

func (s *Service) await(ctx context.Context, w waiter, key, method string) (Command, error) {
	defer func() {
		s.mu.Lock()
		delete(s.waiting, key)
		s.mu.Unlock()
	}()
	cmd := Command{TID: w.tid, Method: method, Status: StatusOK}
	t := time.NewTimer(s.reply)
	defer t.Stop()
	select {
	case code := <-w.result:
		if code != 0 {
			return Command{}, apperr.New(apperr.Conflict, "controller_refused", fmt.Sprintf("รีโมตปฏิเสธคำสั่ง (รหัส DJI %d)", code))
		}
		return cmd, nil
	case <-t.C:
	case <-ctx.Done():
	}
	cmd.Status = StatusUnknown
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dbTimeout)
	defer cancel()
	if err := s.Rows.LogTimeout(lctx, w.tid); err != nil {
		s.Log.Warn().Err(err).Msg("control.log_timeout")
	}
	return cmd, nil
}

// ---- messages from the controller ----

func (s *Service) hear(gw string) {
	s.mu.Lock()
	if x := s.byGateway(gw); x != nil {
		x.heard = s.now()
	}
	s.mu.Unlock()
}

func (s *Service) answered(ctx context.Context, key, tid string, m mqttbridge.Message) {
	var d struct {
		Result *int `json:"result"`
	}
	if json.Unmarshal(m.Data, &d) != nil || d.Result == nil {
		return
	}
	s.mu.Lock()
	w, ok := s.waiting[key]
	ok = ok && w.gateway == m.SN
	if ok {
		delete(s.waiting, key)
		tid = w.tid
	}
	s.mu.Unlock()
	if ok {
		w.result <- *d.Result // buffered
	}
	if _, err := uuid.Parse(tid); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	// Also for an answer after the wait: the row says "timeout" until then.
	if err := s.Rows.LogReply(ctx, tid, m.SN, *d.Result, m.Data); err != nil {
		s.Log.Warn().Err(err).Str("tid", tid).Msg("control.log_reply")
	}
}

// OnReply is the mqttbridge sink for services_reply.
func (s *Service) OnReply(ctx context.Context, m mqttbridge.Message) {
	s.hear(m.SN)
	s.answered(ctx, m.TID, m.TID, m)
}

// OnDRC is the mqttbridge sink for drc/up.
func (s *Service) OnDRC(ctx context.Context, m mqttbridge.Message) {
	s.hear(m.SN)
	if m.Method != methodHeartbeat && m.Seq != 0 {
		s.answered(ctx, drcKey(m.SN, m.Seq), "", m)
	}
}

// OnState is the mqttbridge sink for state: the pilot taking control back
// shows as cloud_control_auth without "flight".
func (s *Service) OnState(_ context.Context, m mqttbridge.Message) {
	var d struct {
		Auth *[]string `json:"cloud_control_auth"`
		DRC  *int      `json:"drc_state"`
	}
	if json.Unmarshal(m.Data, &d) != nil {
		return
	}
	s.hear(m.SN)
	s.mu.Lock()
	x := s.byGateway(m.SN)
	accepted := x != nil && x.accepted
	if accepted && d.DRC != nil {
		x.drcDown = *d.DRC == 0
	}
	s.mu.Unlock()
	if d.Auth == nil {
		return
	}
	switch granted := slices.Contains(*d.Auth, keyFlight); {
	case accepted && !granted:
		s.end(x, ReasonRevoked, Actor{})
	case x == nil && granted:
		s.releaseOrphan(m.SN)
	}
}

// OnEvent is the mqttbridge sink for events.
func (s *Service) OnEvent(ctx context.Context, m mqttbridge.Message) {
	s.hear(m.SN)
	switch m.Method {
	case methodNotify:
		s.onNotify(m)
	case methodFlyTo + "_progress":
		s.onProgress(m, TaskFlyTo)
	case methodTakeoff + "_progress":
		s.onProgress(m, TaskTakeoff)
	default:
		return
	}
	if m.NeedReply {
		go s.replyEvent(context.WithoutCancel(ctx), m)
	}
}

func (s *Service) replyEvent(ctx context.Context, m mqttbridge.Message) {
	b, _ := json.Marshal(map[string]any{
		"tid": m.TID, "bid": m.BID, "timestamp": s.now().UnixMilli(), "method": m.Method, "data": map[string]any{"result": 0},
	})
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if err := s.MQTT.Publish(ctx, "thing/product/"+m.SN+"/events_reply", 0, b); err != nil {
		s.Log.Warn().Err(err).Str("gateway", m.SN).Msg("control.events_reply")
	}
}

func (s *Service) onNotify(m mqttbridge.Message) {
	var d struct {
		Output struct {
			Status string `json:"status"`
		} `json:"output"`
	}
	if json.Unmarshal(m.Data, &d) != nil {
		return
	}
	s.mu.Lock()
	x := s.byGateway(m.SN)
	waiting := x != nil && x.State == StateRequested && !x.accepted
	yes := d.Output.Status == "ok"
	if waiting && yes {
		x.accepted = true
	}
	s.mu.Unlock()
	switch {
	case waiting && yes:
		// Not on this worker: it also delivers the reply the call waits for.
		go s.enterDRC(context.Background(), x)
	case waiting && d.Output.Status == "canceled" && m.BID != x.ID:
		// Our request replaced an older popup; this is about that one.
	case waiting:
		s.end(x, ReasonDenied, Actor{})
	case x == nil && yes:
		s.releaseOrphan(m.SN) // accepted after the request was given up
	}
}

// releaseOrphan gives back a right that no session uses.
func (s *Service) releaseOrphan(gw string) {
	s.mu.Lock()
	skip := s.closing[gw] || s.now().Sub(s.orphan[gw]) < orphanEvery
	if !skip {
		s.orphan[gw] = s.now()
	}
	s.mu.Unlock()
	if skip {
		return
	}
	go func() {
		ctx := context.Background()
		tid, bid := uuid.NewString(), uuid.NewString()
		data := map[string]any{"control_keys": []string{keyFlight}}
		w, err := s.post(ctx, tid, "services", false,
			Sent{GatewaySN: gw, TID: tid, BID: bid, Method: methodRelease, Payload: data},
			map[string]any{"tid": tid, "bid": bid, "timestamp": s.now().UnixMilli(), "method": methodRelease, "data": data})
		if err == nil {
			_, err = s.await(ctx, w, tid, methodRelease)
		}
		if err != nil {
			s.Log.Warn().Err(err).Str("gateway", gw).Msg("control.release_orphan")
		}
	}()
}

func (s *Service) onProgress(m mqttbridge.Message, kind string) {
	var d struct {
		FlyToID   string   `json:"fly_to_id"`
		FlightID  string   `json:"flight_id"`
		Status    string   `json:"status"`
		Distance  *float64 `json:"remaining_distance"`
		Remaining *float64 `json:"remaining_time"`
	}
	if json.Unmarshal(m.Data, &d) != nil || d.Status == "" {
		return
	}
	id := d.FlyToID
	if kind == TaskTakeoff {
		id = d.FlightID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.byGateway(m.SN)
	if x == nil || !x.accepted {
		return
	}
	if x.Task == nil { // c2-server restarted during the flight
		x.Task = &Task{ID: id, Kind: kind}
	}
	if x.Task.ID != id || !x.Task.active() {
		return // about an earlier flight
	}
	x.Task.Status, x.Task.RemainingDistance, x.Task.RemainingTime = d.Status, d.Distance, d.Remaining
	s.changed(x)
}

func (s *Service) record(ctx context.Context, by Actor, action, sn string, detail map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	if err := s.Audit.Record(ctx, audit.Entry{
		UserID: by.UserID, Username: by.Username, IP: by.IP, Action: action, Target: sn, Detail: detail,
	}); err != nil {
		s.Log.Error().Err(err).Str("action", action).Msg("audit write failed")
	}
}

// failures joins the texts of the checks that did not pass.
func failures(checks []Check) string {
	var out []string
	for _, c := range checks {
		if !c.OK {
			out = append(out, c.Text)
		}
	}
	return strings.Join(out, " · ")
}
