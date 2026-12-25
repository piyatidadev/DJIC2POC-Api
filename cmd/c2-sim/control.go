package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
)

// pilot plays the person holding the controller and Pilot 2's side of
// click-to-fly. Commands run on the flight loop (see runPair) through do.
type pilot struct {
	g  *gateway
	do chan func(f *flight)

	mu      sync.Mutex
	granted bool
	request int // number of the newest popup
	drc     mqtt.Client
	lastHB  time.Time
}

func newPilot(g *gateway) *pilot { return &pilot{g: g, do: make(chan func(*flight), 16)} }

func (p *pilot) hasGrant() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.granted
}

// setGrant changes who may fly and reports it like Pilot 2 (state).
func (p *pilot) setGrant(ctx context.Context, granted bool) {
	p.mu.Lock()
	p.granted = granted
	p.mu.Unlock()
	keys := []string{}
	if granted {
		keys = []string{"flight"}
	}
	p.do <- func(f *flight) { f.setCloud(granted) }
	p.state(ctx, map[string]any{"cloud_control_auth": keys})
}

func (p *pilot) state(ctx context.Context, data map[string]any) {
	if err := p.g.publish(ctx, "thing/product/"+p.g.p.RCSN+"/state", map[string]any{
		"tid": uuid.NewString(), "bid": uuid.NewString(), "timestamp": time.Now().UnixMilli(), "gateway": p.g.p.RCSN, "data": data,
	}); err != nil {
		p.g.log.Warn("publish state", "err", err)
	}
}

// popup answers the authorization request the way -pilot says.
func (p *pilot) popup(ctx context.Context, bid string) {
	p.mu.Lock()
	p.request++
	mine := p.request
	p.mu.Unlock()
	if p.g.o.Pilot == "ignore" {
		return
	}
	time.Sleep(2 * time.Second)
	p.mu.Lock()
	stale := mine != p.request
	p.mu.Unlock()
	if stale {
		return // given up or replaced meanwhile
	}
	status, result := "ok", 0
	if p.g.o.Pilot == "deny" {
		status, result = "failed", 1
	}
	if err := p.g.publish(ctx, "thing/product/"+p.g.p.RCSN+"/events", map[string]any{
		"tid": uuid.NewString(), "bid": bid, "timestamp": time.Now().UnixMilli(), "gateway": p.g.p.RCSN, "need_reply": 0,
		"method": "cloud_control_auth_notify", "data": map[string]any{"result": result, "output": map[string]any{"status": status}},
	}); err != nil {
		p.g.log.Warn("auth notify", "err", err)
	}
	p.g.log.Info("pilot answered the control request", "status", status)
	if status != "ok" {
		return
	}
	p.setGrant(ctx, true)
	if p.g.o.RevokeAfter > 0 {
		time.AfterFunc(p.g.o.RevokeAfter, func() {
			if p.hasGrant() && ctx.Err() == nil {
				p.g.log.Info("pilot takes control back")
				p.setGrant(ctx, false)
			}
		})
	}
}

type point struct {
	Lat    float64 `json:"latitude"`
	Lng    float64 `json:"longitude"`
	Height float64 `json:"height"`
}

type controlData struct {
	Speed    float64 `json:"max_speed"`
	FlyToID  string  `json:"fly_to_id"`
	FlightID string  `json:"flight_id"`
	Points   []point `json:"points"`
	Lat      float64 `json:"target_latitude"`
	Lng      float64 `json:"target_longitude"`
	Height   float64 `json:"target_height"`
	Safe     float64 `json:"security_takeoff_height"`
	Broker   struct {
		Address  string `json:"address"`
		ClientID string `json:"client_id"`
		Username string `json:"username"`
		Password string `json:"password"`
		TLS      bool   `json:"enable_tls"`
	} `json:"mqtt_broker"`
}

// handle answers a control service call with DJI's result code; ok is false
// for methods that are not about control.
func (p *pilot) handle(ctx context.Context, method, bid string, raw json.RawMessage) (result int, ok bool) {
	var d controlData
	_ = json.Unmarshal(raw, &d) // data is null for some methods
	fly := func(do func(f *flight) int) (int, bool) {
		if !p.hasGrant() {
			return 1, true
		}
		res := make(chan int, 1)
		p.do <- func(f *flight) { res <- do(f) }
		select {
		case r := <-res:
			return r, true
		case <-ctx.Done():
			return 1, true
		}
	}
	switch method {
	case "cloud_control_auth_request":
		go p.popup(ctx, bid)
		return 0, true
	case "cloud_control_release":
		p.mu.Lock()
		p.request++
		p.mu.Unlock()
		p.setGrant(ctx, false)
		return 0, true
	case "drc_mode_enter":
		if err := p.enterDRC(ctx, d); err != nil {
			p.g.log.Error("drc_mode_enter", "err", err)
			return 1, true
		}
		return 0, true
	case "drc_mode_exit":
		p.exitDRC(ctx)
		return 0, true
	case "fly_to_point":
		return fly(func(f *flight) int {
			if len(d.Points) != 1 {
				return 1
			}
			return f.flyTo("fly_to_point", d.FlyToID, d.Points[0], d.Speed)
		})
	case "fly_to_point_update":
		return fly(func(f *flight) int {
			if len(d.Points) != 1 || f.task == nil {
				return 1
			}
			return f.flyTo(f.task.method, f.task.id, d.Points[0], d.Speed)
		})
	case "takeoff_to_point":
		return fly(func(f *flight) int { return f.takeoffTo(d.FlightID, point{d.Lat, d.Lng, d.Height}, d.Speed, d.Safe) })
	case "fly_to_point_stop":
		return fly(func(f *flight) int { f.hover("wayline_cancel"); return 0 })
	case "return_home":
		return fly(func(f *flight) int {
			if f.phase == phaseGround {
				return 1
			}
			f.finishTask("wayline_cancel")
			f.setPhase(phaseRTH)
			return 0
		})
	case "return_home_cancel":
		return fly(func(f *flight) int { f.hover(""); return 0 })
	}
	return 0, false
}

// enterDRC opens the second connection with the login c2-server made.
func (p *pilot) enterDRC(ctx context.Context, d controlData) error {
	p.exitDRC(ctx)
	broker := p.g.o.MQTT
	if broker == "" {
		broker = "tcp://" + d.Broker.Address
		if d.Broker.TLS {
			broker = "ssl://" + d.Broker.Address
		}
	}
	rc := p.g.p.RCSN
	c := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(broker).SetClientID(d.Broker.ClientID).
		SetUsername(d.Broker.Username).SetPassword(d.Broker.Password).SetAutoReconnect(false).SetConnectTimeout(5 * time.Second))
	if t := c.Connect(); !t.WaitTimeout(6*time.Second) || t.Error() != nil {
		return fmt.Errorf("connect %s: %w", broker, t.Error())
	}
	t := c.Subscribe("thing/product/"+rc+"/drc/down", 1, func(c mqtt.Client, m mqtt.Message) {
		var msg struct {
			Method string          `json:"method"`
			Seq    int64           `json:"seq"`
			Data   json.RawMessage `json:"data"`
		}
		if json.Unmarshal(m.Payload(), &msg) != nil {
			return
		}
		data := any(map[string]any{"result": 0})
		if msg.Method == "heart_beat" {
			p.mu.Lock()
			p.lastHB = time.Now()
			p.mu.Unlock()
			data = msg.Data
		} else {
			p.g.log.Info("drc command", "method", msg.Method, "data", string(msg.Data))
		}
		b, _ := json.Marshal(map[string]any{"method": msg.Method, "seq": msg.Seq, "data": data})
		c.Publish("thing/product/"+rc+"/drc/up", 0, false, b)
	})
	if !t.WaitTimeout(5*time.Second) || t.Error() != nil {
		c.Disconnect(0)
		return fmt.Errorf("subscribe drc/down: %w", t.Error())
	}
	p.mu.Lock()
	p.drc, p.lastHB = c, time.Now()
	p.mu.Unlock()
	go p.state(ctx, map[string]any{"drc_state": 2})
	return nil
}

func (p *pilot) exitDRC(ctx context.Context) {
	p.mu.Lock()
	c := p.drc
	p.drc = nil
	p.mu.Unlock()
	if c != nil {
		c.Disconnect(100)
		go p.state(ctx, map[string]any{"drc_state": 0})
	}
}

// checkHeartbeat leaves DRC after a minute without one, as DJI documents.
func (p *pilot) checkHeartbeat(ctx context.Context) {
	p.mu.Lock()
	dead := p.drc != nil && time.Since(p.lastHB) > time.Minute
	p.mu.Unlock()
	if dead {
		p.g.log.Warn("no heart_beat for a minute: leaving DRC")
		p.exitDRC(ctx)
	}
}

// ---- the flight under cloud control ----

type task struct {
	method, id string
	x, y, elev float64
	speed      float64
	safe       float64 // climb to this height before moving off
	status     string  // set once it is over
}

// setCloud stops the loop flight while the console has control. Afterwards
// the "pilot" flies home, or carries on waiting on the ground.
func (f *flight) setCloud(on bool) {
	f.cloud = on
	switch {
	case on && f.phase != phaseGround && f.phase != phaseRTH && f.phase != phaseLanding:
		f.hover("")
	case !on && (f.phase == phaseHover || f.phase == phaseFlyTo):
		f.finishTask("wayline_cancel")
		f.setPhase(phaseRTH)
	case !on && f.phase == phaseGround:
		f.inPhase = 0
	}
}

func (f *flight) finishTask(status string) {
	if f.task != nil && f.task.status == "" {
		f.task.status = status
	}
}

func (f *flight) hover(status string) {
	if f.phase == phaseGround {
		return
	}
	f.finishTask(status)
	f.setPhase(phaseHover)
}

func (f *flight) flyTo(method, id string, p point, speed float64) int {
	if f.phase == phaseGround || speed <= 0 {
		return 1
	}
	const r = 6371008.8
	f.task = &task{
		method: method, id: id, speed: speed, safe: 20,
		x: (p.Lng - f.homeLng) * math.Pi / 180 * r * math.Cos(f.homeLat*math.Pi/180), y: (p.Lat - f.homeLat) * math.Pi / 180 * r,
		elev: p.Height - f.homeEll,
	}
	f.setPhase(phaseFlyTo)
	return 0
}

func (f *flight) takeoffTo(id string, p point, speed, safe float64) int {
	if f.phase != phaseGround {
		return 1
	}
	f.phase = phaseHover // off the ground, so flyTo accepts it
	if f.flyTo("takeoff_to_point", id, p, speed) != 0 {
		f.phase = phaseGround
		return 1
	}
	f.task.safe = safe
	return 0
}

// stepFlyTo climbs to the safe height first, then moves and climbs together.
func (f *flight) stepFlyTo(dt float64) {
	t := f.task
	if f.elev < t.safe-0.01 {
		f.vs = 3
		f.elev = math.Min(t.safe, f.elev+3*dt)
		return
	}
	there := f.moveTo(t.x, t.y, t.speed*dt)
	dz := math.Max(-3*dt, math.Min(3*dt, t.elev-f.elev))
	f.elev, f.vs = f.elev+dz, dz/dt
	if there && math.Abs(t.elev-f.elev) < 0.01 {
		f.hover("wayline_ok")
	}
}

// progress is the event about the flight to a point; the last one carries how
// it ended.
func (f *flight) progress() (method string, data map[string]any) {
	t := f.task
	if t == nil {
		return "", nil
	}
	status, dist := t.status, math.Hypot(t.x-f.x, t.y-f.y)
	if status == "" {
		status = "wayline_progress"
	} else {
		f.task = nil
	}
	id := "fly_to_id"
	if t.method == "takeoff_to_point" {
		id = "flight_id"
	}
	return t.method + "_progress", map[string]any{
		id: t.id, "status": status, "result": 0, "way_point_index": 0,
		"remaining_distance": round(dist, 1), "remaining_time": round(dist/t.speed, 1), "planned_path_points": []any{},
	}
}
