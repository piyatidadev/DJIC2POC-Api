package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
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
	acSN = "AIRCRAFT01"
	rcSN = "RCSN000001"
)

var (
	op    = Actor{UserID: "u1", Username: "op"}
	other = Actor{UserID: "u2", Username: "other"}
	admin = Actor{UserID: "u3", Username: "admin", Admin: true}
)

// world is every dependency of the service, with a controller that answers.
type world struct {
	t  *testing.T
	s  *Service
	mu sync.Mutex

	now      time.Time
	live     telemetry.Live
	home     *[2]float64
	noFly    string
	outside  bool
	denied   bool // the user lost the right
	logErr   error
	mute     map[string]bool // methods the controller does not answer
	refuse   map[string]int
	sent     []string // methods, in order
	data     map[string]map[string]any
	seq      []int64           // heartbeats
	status   map[string]string // command_log: tid → status
	ends     []string
	open     []Session
	revoked  int
	views    []Session
	audited  []string
	loggedPW bool
}

func (w *world) lock() func() { w.mu.Lock(); return w.mu.Unlock }

func (w *world) Create(context.Context, Session) error   { return nil }
func (w *world) Authorize(context.Context, string) error { return nil }
func (w *world) Open(context.Context) ([]Session, error) { return w.open, nil }
func (w *world) Allowed(context.Context, string) (bool, error) {
	defer w.lock()()
	return !w.denied, nil
}
func (w *world) LogTimeout(_ context.Context, tid string) error {
	defer w.lock()()
	w.status[tid] = "timeout"
	return nil
}
func (w *world) End(_ context.Context, _, reason string) error {
	defer w.lock()()
	w.ends = append(w.ends, reason)
	return nil
}
func (w *world) RevokeDRC(context.Context, string) error                    { defer w.lock()(); w.revoked++; return nil }
func (w *world) IsConnected() bool                                          { return true }
func (w *world) MainCamera(context.Context, string, string) (string, error) { return "99-0-0", nil }
func (w *world) GrantDRC(context.Context, string) (string, string, error) {
	return "drc", "topsecret", nil
}

func (w *world) LogSent(_ context.Context, c Sent) error {
	defer w.lock()()
	if w.logErr != nil {
		return w.logErr
	}
	b, _ := json.Marshal(c.Payload)
	w.loggedPW = w.loggedPW || strings.Contains(string(b), "topsecret")
	w.status[c.TID] = "sent"
	return nil
}

func (w *world) LogReply(_ context.Context, tid, _ string, result int, _ json.RawMessage) error {
	defer w.lock()()
	w.status[tid] = map[bool]string{true: "ok", false: "failed"}[result == 0]
	return nil
}

func (w *world) Record(_ context.Context, e audit.Entry) error {
	defer w.lock()()
	w.audited = append(w.audited, e.Action)
	return nil
}

func (w *world) Device(_ context.Context, sn string) (fleet.Device, error) {
	if sn == rcSN {
		return fleet.Device{SN: rcSN, Kind: fleet.KindRC, Domain: 2, Type: 174, Status: fleet.StatusActive}, nil
	}
	rc := rcSN
	return fleet.Device{SN: sn, Kind: fleet.KindAircraft, Type: 99, SubType: 1, Status: fleet.StatusActive, Capability: fleet.CapFly, LinkedSN: &rc}, nil
}

func (w *world) Current(string) (telemetry.Live, *[2]float64) {
	defer w.lock()()
	return w.live, w.home
}

func (w *world) PathBreach(context.Context, float64, float64, float64, float64) (string, bool, error) {
	defer w.lock()()
	return w.noFly, w.outside, nil
}

func (w *world) Publish(_ context.Context, topic string, _ byte, payload []byte) error {
	var m struct {
		TID    string         `json:"tid"`
		Method string         `json:"method"`
		Seq    int64          `json:"seq"`
		Data   map[string]any `json:"data"`
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		w.t.Error(err)
	}
	defer w.lock()()
	if m.Method == methodHeartbeat {
		w.seq = append(w.seq, m.Seq)
		return nil
	}
	w.sent = append(w.sent, m.Method)
	w.data[m.Method] = m.Data
	if w.mute[m.Method] || strings.HasSuffix(topic, "events_reply") {
		return nil
	}
	reply := mqttbridge.Message{SN: rcSN, TID: m.TID, Method: m.Method, Seq: m.Seq, Data: json.RawMessage(fmt.Sprintf(`{"result":%d}`, w.refuse[m.Method]))}
	if strings.HasSuffix(topic, "drc/down") {
		go w.s.OnDRC(context.Background(), reply)
	} else {
		go w.s.OnReply(context.Background(), reply)
	}
	return nil
}

func (w *world) event(method, data string) {
	w.s.OnEvent(context.Background(), mqttbridge.Message{SN: rcSN, Method: method, TID: "e", Data: json.RawMessage(data)})
}

func (w *world) state(data string) {
	w.s.OnState(context.Background(), mqttbridge.Message{SN: rcSN, Data: json.RawMessage(data)})
}

func (w *world) eventually(what string, ok func() bool) {
	w.t.Helper()
	for range 400 {
		w.mu.Lock()
		done := ok()
		w.mu.Unlock()
		if done {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.t.Fatalf("never happened: %s (sent %v, ends %v)", what, w.sent, w.ends)
}

func (w *world) did(method string) bool {
	for _, m := range w.sent {
		if m == method {
			return true
		}
	}
	return false
}

func ptr[T any](v T) *T { return &v }

func newWorld(t *testing.T) *world {
	now := time.Unix(1_800_000_000, 0)
	w := &world{
		t: t, now: now, home: &[2]float64{13.75, 100.5},
		live: telemetry.Live{SN: acSN, Online: true, TS: now, Lat: ptr(13.75), Lng: ptr(100.5), Height: ptr(38.0), Elevation: ptr(60.0),
			Battery: ptr(90), HomeDist: ptr(0.0), Airborne: true},
		mute: map[string]bool{}, refuse: map[string]int{}, data: map[string]map[string]any{}, status: map[string]string{},
	}
	w.s = New(Deps{
		Rows: w, Devices: w, MQTT: w, DRC: w, BrokerURL: "ssl://c2.example:8883", Telemetry: w, Zones: w, Cameras: w, Audit: w,
		Publish: func(s Session) { w.mu.Lock(); w.views = append(w.views, s); w.mu.Unlock() },
		Log:     zerolog.Nop(),
	})
	w.s.now = func() time.Time { defer w.lock()(); return w.now }
	w.s.reply = 100 * time.Millisecond
	return w
}

// authorized returns a world in which op has control.
func authorized(t *testing.T) (*world, string) {
	t.Helper()
	w := newWorld(t)
	x, err := w.s.Request(context.Background(), acSN, op)
	if err != nil || x.State != StateRequested {
		t.Fatalf("%+v %v", x, err)
	}
	if _, err := w.s.FlyTo(context.Background(), x.ID, near, op); !errors.Is(err, ErrNotReady) {
		t.Fatalf("flew before the pilot agreed: %v", err)
	}
	w.event(methodNotify, `{"result":0,"output":{"status":"ok"}}`)
	w.eventually("authorized", func() bool { return len(w.views) > 0 && w.views[len(w.views)-1].State == StateAuthorized })
	return w, x.ID
}

var near = Target{Lat: 13.755, Lng: 100.5, HeightAGL: 50, MaxSpeed: 10} // 556 m north

func code(err error) string {
	var e *apperr.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestFlight(t *testing.T) {
	w, id := authorized(t)
	ctx := context.Background()
	if b := w.data[methodDRCEnter]["mqtt_broker"].(map[string]any); b["address"] != "c2.example:8883" || b["enable_tls"] != true || b["password"] != "topsecret" {
		t.Fatalf("drc broker %v", b)
	}
	if w.loggedPW {
		t.Fatal("DRC password written to command_log")
	}
	if _, err := w.s.Request(ctx, acSN, other); !errors.Is(err, ErrHeld) {
		t.Fatalf("second holder: %v", err)
	}
	for name, err := range map[string]error{
		"fly":     func() error { _, err := w.s.FlyTo(ctx, id, near, other); return err }(),
		"stop":    func() error { _, err := w.s.Stop(ctx, id, admin); return err }(),
		"release": w.s.Release(ctx, id, other),
	} {
		if !errors.Is(err, ErrNotHolder) {
			t.Errorf("%s by someone else: %v", name, err)
		}
	}

	cmd, err := w.s.FlyTo(ctx, id, near, op)
	if err != nil || cmd.Status != StatusOK {
		t.Fatalf("%+v %v", cmd, err)
	}
	// Ellipsoid: takeoff 38-60 = -22, plus 50 above it.
	p := w.data[methodFlyTo]["points"].([]any)[0].(map[string]any)
	if p["height"] != 28.0 || p["latitude"] != 13.755 || w.data[methodFlyTo]["max_speed"] != 10.0 {
		t.Fatalf("sent %v", w.data[methodFlyTo])
	}
	if _, err := w.s.FlyTo(ctx, id, near, op); !errors.Is(err, ErrTaskActive) {
		t.Fatalf("second flight: %v", err)
	}
	if _, err := w.s.UpdateFlyTo(ctx, id, near, op); err != nil {
		t.Fatal(err)
	}
	fid := w.data[methodFlyTo]["fly_to_id"].(string)
	w.event("fly_to_point_progress", `{"fly_to_id":"older","status":"wayline_ok"}`)
	w.event("fly_to_point_progress", `{"fly_to_id":"`+fid+`","status":"wayline_progress","remaining_distance":120,"remaining_time":12}`)
	if task := w.s.Sessions()[0].Task; !task.active() || *task.RemainingDistance != 120 {
		t.Fatalf("task %+v", task)
	}
	if _, err := w.s.Stop(ctx, id, op); err != nil {
		t.Fatal(err)
	}
	if task := w.s.Sessions()[0].Task; task.active() {
		t.Fatalf("still flying after stop: %+v", task)
	}
	if _, err := w.s.UpdateFlyTo(ctx, id, near, op); !errors.Is(err, ErrNoTask) {
		t.Fatalf("update without a flight: %v", err)
	}
	if _, err := w.s.Camera(ctx, id, "photo", 0, op); err != nil || w.data[methodPhoto]["payload_index"] != "99-0-0" {
		t.Fatalf("photo: %v %v", err, w.data[methodPhoto])
	}
	if _, err := w.s.Camera(ctx, id, "zoom", 1000, op); !errors.Is(err, ErrCameraInput) {
		t.Fatalf("zoom: %v", err)
	}
	w.s.tick(ctx)
	w.s.tick(ctx)
	if len(w.seq) != 2 || w.seq[1] <= w.seq[0] {
		t.Fatalf("heartbeats %v", w.seq)
	}

	if err := w.s.Release(ctx, id, op); err != nil {
		t.Fatal(err)
	}
	w.eventually("handed back", func() bool { return w.did(methodDRCExit) && w.did(methodRelease) && w.revoked == 1 })
	if w.ends[0] != ReasonReleased {
		t.Fatal(w.ends)
	}
	if _, err := w.s.FlyTo(ctx, id, near, op); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after release: %v", err)
	}
}

func TestPilotTakesControlBack(t *testing.T) {
	w, id := authorized(t)
	if _, err := w.s.FlyTo(context.Background(), id, near, op); err != nil {
		t.Fatal(err)
	}
	w.state(`{"cloud_control_auth":["flight"]}`)
	if len(w.s.Sessions()) != 1 {
		t.Fatal("ended while still granted")
	}
	w.state(`{"cloud_control_auth":[]}`)
	if _, err := w.s.FlyTo(context.Background(), id, near, op); !errors.Is(err, ErrNotFound) {
		t.Fatalf("flew after the revoke: %v", err)
	}
	w.eventually("closed", func() bool { return w.revoked == 1 })
	// The pilot is flying now: a stop from here would fight them.
	if w.did(methodStop) || w.did(methodRelease) || w.ends[0] != ReasonRevoked {
		t.Fatalf("sent %v ends %v", w.sent, w.ends)
	}
}

func TestGates(t *testing.T) {
	far := near
	far.Lat = 13.77 // 2.2 km
	low := near
	low.HeightAGL = 20 // ellipsoid -2
	for name, c := range map[string]struct {
		change func(w *world)
		target Target
		why    string
	}{
		"no-fly":           {func(w *world) { w.noFly = "วัด" }, near, "วัด"},
		"outside":          {func(w *world) { w.outside = true }, near, "นอกเขต"},
		"too far":          {func(*world) {}, far, "ห่างจุดขึ้นบิน"},
		"battery":          {func(w *world) { w.live.Battery = ptr(29) }, near, "แบต"},
		"battery unknown":  {func(w *world) { w.live.Battery = nil }, near, "แบต"},
		"old position":     {func(w *world) { w.live.TS = w.now.Add(-6 * time.Second) }, near, "ปัจจุบัน"},
		"offline":          {func(w *world) { w.live.Online = false }, near, "ปัจจุบัน"},
		"no takeoff point": {func(w *world) { w.home = nil }, near, "จุดขึ้นบิน"},
		"wrong takeoff":    {func(w *world) { w.live.HomeDist = ptr(400.0) }, near, "จุดขึ้นบิน"},
		"below ellipsoid":  {func(*world) {}, low, "24 ม."},
		"takeoff off":      {func(w *world) { w.live.Airborne = false }, near, "ยังไม่เปิดใช้"},
	} {
		t.Run(name, func(t *testing.T) {
			w, id := authorized(t)
			w.mu.Lock()
			c.change(w)
			w.mu.Unlock()
			p, err := w.s.Check(context.Background(), id, c.target, op)
			if err != nil || p.OK {
				t.Fatalf("check: %+v %v", p, err)
			}
			_, err = w.s.FlyTo(context.Background(), id, c.target, op)
			if code(err) != "target_blocked" || !strings.Contains(err.Error(), c.why) {
				t.Fatalf("got %v", err)
			}
			if w.did(methodFlyTo) || w.audited[len(w.audited)-1] != audit.ActionControlBlocked {
				t.Fatalf("sent %v audited %v", w.sent, w.audited)
			}
		})
	}
	w, id := authorized(t)
	for _, bad := range []Target{{}, {Lat: 13, Lng: 100, HeightAGL: 121, MaxSpeed: 5}, {Lat: 13, Lng: 100, HeightAGL: 50, MaxSpeed: 13}, {Lat: 91, Lng: 100, HeightAGL: 50, MaxSpeed: 5}} {
		if _, err := w.s.FlyTo(context.Background(), id, bad, op); code(err) != "invalid_target" {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

func TestTakeoff(t *testing.T) {
	w, id := authorized(t)
	w.s.TakeoffEnabled = true
	w.mu.Lock()
	w.live.Airborne, w.live.Height, w.live.Elevation = false, ptr(-22.0), ptr(0.0)
	w.mu.Unlock()
	if _, err := w.s.FlyTo(context.Background(), id, near, op); code(err) != "target_blocked" {
		t.Fatalf("fly_to_point on the ground: %v", err)
	}
	if _, err := w.s.Takeoff(context.Background(), id, near, op); err != nil {
		t.Fatal(err)
	}
	if d := w.data[methodTakeoff]; d["target_height"] != 28.0 || d["security_takeoff_height"] != 20.0 || d["rc_lost_action"] != 2.0 {
		t.Fatalf("sent %v", d)
	}
}

func TestUnansweredAndRefused(t *testing.T) {
	w, id := authorized(t)
	ctx := context.Background()
	w.mu.Lock()
	w.refuse[methodFlyTo] = 316001
	w.mu.Unlock()
	if _, err := w.s.FlyTo(ctx, id, near, op); code(err) != "controller_refused" || w.s.Sessions()[0].Task != nil {
		t.Fatalf("refused: %v", err)
	}
	w.mu.Lock()
	w.refuse, w.mute[methodFlyTo] = nil, true
	w.mu.Unlock()
	cmd, err := w.s.FlyTo(ctx, id, near, op)
	if err != nil || cmd.Status != StatusUnknown || w.status[cmd.TID] != "timeout" {
		t.Fatalf("%+v %v", cmd, err)
	}
	// It may be flying, so it counts as active: no second fly_to_point.
	if task := w.s.Sessions()[0].Task; !task.active() || task.Status != StatusUnknown {
		t.Fatalf("task %+v", task)
	}
	w.s.OnReply(ctx, mqttbridge.Message{SN: rcSN, TID: cmd.TID, Data: json.RawMessage(`{"result":0}`)})
	if w.status[cmd.TID] != "ok" {
		t.Fatal("late answer not logged")
	}

	// Without a log entry nothing flies, but stopping still works.
	w.mu.Lock()
	w.logErr = errors.New("disk full")
	before := len(w.sent)
	w.mu.Unlock()
	if _, err := w.s.UpdateFlyTo(ctx, id, near, op); err == nil || len(w.sent) != before {
		t.Fatalf("unlogged flight: %v", err)
	}
	if _, err := w.s.Stop(ctx, id, op); err != nil || !w.did(methodStop) {
		t.Fatalf("stop: %v", err)
	}
}

func TestEndings(t *testing.T) {
	ctx := context.Background()
	request := func(t *testing.T) *world {
		w := newWorld(t)
		if _, err := w.s.Request(ctx, acSN, op); err != nil {
			t.Fatal(err)
		}
		return w
	}
	ended := func(w *world, reason string) {
		w.t.Helper()
		w.eventually(reason, func() bool { return len(w.ends) == 1 && w.ends[0] == reason })
	}
	t.Run("pilot says no", func(t *testing.T) {
		w := request(t)
		w.event(methodNotify, `{"result":1,"output":{"status":"failed"}}`)
		ended(w, ReasonDenied)
	})
	t.Run("pilot does not answer", func(t *testing.T) {
		w := request(t)
		w.mu.Lock()
		w.now = w.now.Add(pilotTimeout)
		w.mu.Unlock()
		w.s.tick(ctx)
		ended(w, ReasonTimeout)
		w.eventually("popup closed", func() bool { return w.did(methodRelease) })
	})
	t.Run("controller silent", func(t *testing.T) {
		w := newWorld(t)
		w.mute[methodAuth] = true
		if _, err := w.s.Request(ctx, acSN, op); !errors.Is(err, ErrNoReply) {
			t.Fatal(err)
		}
		ended(w, ReasonNoReply)
	})
	t.Run("DRC refused", func(t *testing.T) {
		w := request(t)
		w.mu.Lock()
		w.refuse[methodDRCEnter] = 1
		w.mu.Unlock()
		w.event(methodNotify, `{"output":{"status":"ok"}}`)
		ended(w, ReasonDRC)
	})
	t.Run("link lost", func(t *testing.T) {
		w, _ := authorized(t)
		w.mu.Lock()
		w.now = w.now.Add(linkLostAfter)
		w.mu.Unlock()
		w.s.watch(ctx)
		ended(w, ReasonLinkLost)
	})
	t.Run("right taken away", func(t *testing.T) {
		w, id := authorized(t)
		if _, err := w.s.FlyTo(ctx, id, near, op); err != nil {
			t.Fatal(err)
		}
		w.mu.Lock()
		w.denied = true
		w.mu.Unlock()
		w.s.watch(ctx)
		ended(w, ReasonAccessRevoked)
		w.eventually("stopped and released", func() bool { return w.did(methodStop) && w.did(methodRelease) })
	})
	t.Run("accepted too late", func(t *testing.T) {
		w := newWorld(t)
		w.event(methodNotify, `{"output":{"status":"ok"}}`)
		w.eventually("right given back", func() bool { return w.did(methodRelease) })
	})
}

func TestResume(t *testing.T) {
	w := newWorld(t)
	id := uuid.NewString()
	w.open = []Session{
		{ID: id, AircraftSN: acSN, RCSN: rcSN, UserID: op.UserID, Holder: op.Username, State: StateAuthorized},
		{ID: uuid.NewString(), AircraftSN: "AIRCRAFT02", RCSN: "RCSN000002", UserID: other.UserID, State: StateRequested},
	}
	if err := w.s.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.eventually("request ended", func() bool { return len(w.ends) == 1 && w.ends[0] == ReasonRestart })
	w.s.tick(context.Background())
	if len(w.seq) != 1 {
		t.Fatal("no heartbeat after a restart")
	}
	if _, err := w.s.FlyTo(context.Background(), id, near, op); err != nil {
		t.Fatal(err)
	}
	// The controller left DRC meanwhile: open it again.
	w.state(`{"drc_state":0}`)
	w.s.tick(context.Background())
	w.eventually("DRC again", func() bool { return w.did(methodDRCEnter) })
}

// hungDB never answers, like a database host that is gone without a reset.
type hungDB struct{ *world }

func (hungDB) LogSent(ctx context.Context, _ Sent) error  { <-ctx.Done(); return ctx.Err() }
func (hungDB) End(ctx context.Context, _, _ string) error { <-ctx.Done(); return ctx.Err() }

func TestStopWithHungDatabase(t *testing.T) {
	for name, act := range map[string]func(*world, string){
		"stop":    func(w *world, id string) { _, _ = w.s.Stop(context.Background(), id, op) },
		"release": func(w *world, id string) { _ = w.s.Release(context.Background(), id, op) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, id := authorized(t)
			if _, err := w.s.FlyTo(context.Background(), id, near, op); err != nil {
				t.Fatal(err)
			}
			w.s.Rows = hungDB{w}
			go act(w, id)
			time.Sleep(dbTimeout)
			w.eventually("stop sent", func() bool { return w.did(methodStop) })
		})
	}
}

// slowCreate is a database that has not written the session's row yet.
type slowCreate struct {
	*world
	creating, written chan struct{}
}

func (d slowCreate) Create(context.Context, Session) error {
	close(d.creating)
	<-d.written
	return nil
}

func TestWatchBeforeRowIsWritten(t *testing.T) {
	w := newWorld(t)
	w.denied = true // no row: Allowed finds nothing
	d := slowCreate{w, make(chan struct{}), make(chan struct{})}
	w.s.Rows = d
	done := make(chan Session)
	go func() {
		x, _ := w.s.Request(context.Background(), acSN, op)
		done <- x
	}()
	<-d.creating
	w.s.watch(context.Background())
	close(d.written)
	if x := <-done; x.State != StateRequested {
		t.Fatalf("ended while its row was being written: %+v", x)
	}
}
