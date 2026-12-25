package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
)

// gateway is the simulated Pilot 2's MQTT side.
type gateway struct {
	c       mqtt.Client
	p       *pairState
	o       options
	log     *slog.Logger
	replies chan string // tid of each status_reply
	video   *video
	pilot   *pilot
}

func connectGateway(ctx context.Context, broker string, p *pairState, o options, log *slog.Logger) (*gateway, error) {
	g := &gateway{p: p, o: o, log: log, replies: make(chan string, 8), video: &video{ctx: ctx, o: o, log: log}}
	g.pilot = newPilot(g)
	// Not on paho's callback, because some answers wait for the flight or a new
	// connection; one at a time, so a stop never overtakes a fly-to.
	services := make(chan []byte, 64)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case b := <-services:
				g.onService(ctx, b)
			}
		}
	}()
	opts := mqtt.NewClientOptions().
		AddBroker(broker).
		SetClientID(p.RCSN). // Pilot 2 uses the SN as client id
		SetUsername(p.MQTTUsername).
		SetPassword(p.MQTTPassword).
		SetCleanSession(true).
		SetKeepAlive(30 * time.Second).
		SetConnectTimeout(10 * time.Second).
		SetAutoReconnect(true).
		SetConnectRetry(false).
		SetOnConnectHandler(func(c mqtt.Client) {
			c.Subscribe("sys/product/"+p.RCSN+"/status_reply", 1, func(_ mqtt.Client, m mqtt.Message) {
				var r struct {
					TID string `json:"tid"`
				}
				_ = json.Unmarshal(m.Payload(), &r)
				select {
				case g.replies <- r.TID:
				default:
				}
			})
			c.Subscribe("thing/product/"+p.RCSN+"/services", 1, func(_ mqtt.Client, m mqtt.Message) {
				services <- m.Payload()
			})
		}).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			// Mosquitto drops a client whose ACLs change (first update_topo
			// for a new aircraft); paho reconnects by itself.
			log.Warn("mqtt connection lost, reconnecting", "err", err)
		})
	g.c = mqtt.NewClient(opts)
	tok := g.c.Connect()
	select {
	case <-tok.Done():
		if err := tok.Error(); err != nil {
			return nil, fmt.Errorf("mqtt connect %s as %s: %w (a 'not authorized' means the controller was rejected or rebound: delete %s or pass -code)",
				broker, p.MQTTUsername, err, o.State)
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	log.Info("mqtt connected", "broker", broker)
	return g, nil
}

func (g *gateway) close() {
	g.video.stop()
	g.pilot.exitDRC(context.Background())
	g.c.Disconnect(500)
}

func (g *gateway) publish(ctx context.Context, topic string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	g.log.Debug("publish", "topic", topic, "payload", string(b))
	tok := g.c.Publish(topic, 0, false, b)
	select {
	case <-tok.Done():
		return tok.Error()
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return fmt.Errorf("publish %s: timeout", topic)
	}
}

func splitModel(key string) (d, t, s int, err error) {
	parts := strings.Split(key, "-")
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("model %q is not domain-type-sub_type", key)
	}
	var n [3]int
	for i, p := range parts {
		if n[i], err = strconv.Atoi(p); err != nil {
			return 0, 0, 0, fmt.Errorf("model %q: %w", key, err)
		}
	}
	return n[0], n[1], n[2], nil
}

// sendTopo publishes update_topo (with or without the aircraft) and waits
// for c2-server's status_reply. Retries a few times: the first one for a new
// aircraft changes our ACLs, and Mosquitto then drops the connection.
func (g *gateway) sendTopo(ctx context.Context, withAircraft bool) error {
	rd, rt, rs, err := splitModel(g.o.RCModel)
	if err != nil {
		return err
	}
	ad, at, as, err := splitModel(g.o.Model)
	if err != nil {
		return err
	}
	subs := []map[string]any{}
	if withAircraft {
		subs = append(subs, map[string]any{
			"sn": g.p.AircraftSN, "domain": strconv.Itoa(ad), "type": at, "sub_type": as,
			"index": "A", "thing_version": "1.1.2",
		})
	}
	for attempt := 1; attempt <= 5; attempt++ {
		tid := uuid.NewString()
		msg := map[string]any{
			"tid": tid, "bid": uuid.NewString(), "timestamp": time.Now().UnixMilli(), "method": "update_topo",
			"data": map[string]any{
				"domain": strconv.Itoa(rd), "type": rt, "sub_type": rs, "device_secret": "", "nonce": "",
				"thing_version": "1.1.2", "sub_devices": subs,
			},
		}
		if err := g.publish(ctx, "sys/product/"+g.p.RCSN+"/status", msg); err != nil {
			g.log.Warn("update_topo publish", "err", err)
		} else {
			deadline := time.After(5 * time.Second)
		wait:
			for {
				select {
				case got := <-g.replies:
					if got == tid {
						g.log.Info("update_topo acknowledged", "aircraft", withAircraft)
						return nil
					}
				case <-deadline:
					break wait
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		g.log.Warn("no status_reply yet, retrying", "attempt", attempt)
		time.Sleep(time.Second)
	}
	return fmt.Errorf("update_topo: no status_reply (is c2-server connected to the same broker?)")
}

// publishEvent sends one events message; Pilot 2 reports the aircraft's events
// on the controller's topic.
func (g *gateway) publishEvent(ctx context.Context, method string, data map[string]any) error {
	return g.publish(ctx, "thing/product/"+g.p.RCSN+"/events", map[string]any{
		"tid": uuid.NewString(), "bid": uuid.NewString(), "timestamp": time.Now().UnixMilli(),
		"gateway": g.p.RCSN, "method": method, "data": data,
	})
}

// phaseEvents sends an HMS alarm that is on from takeoff until the return
// home, and the return itself.
func (g *gateway) phaseEvents(ctx context.Context, p phase) error {
	switch p {
	case phaseTakeoff:
		return g.publishEvent(ctx, "hms", map[string]any{"list": []map[string]any{{
			"code": "0x16100083", "device_type": g.o.Model, "level": 2, "module": 3, "in_the_sky": 1, "imminent": 1,
			"args": map[string]any{"component_index": 0, "sensor_index": 0},
		}}})
	case phaseRTH:
		if err := g.publishEvent(ctx, "hms", map[string]any{"list": []any{}}); err != nil {
			return err
		}
		return g.publishEvent(ctx, "return_home_info", map[string]any{"planned_path_points": []any{}, "last_point_type": 0})
	}
	return nil
}

// publishOSD sends one osd message for sn with this controller as gateway.
func (g *gateway) publishOSD(ctx context.Context, sn string, data map[string]any) error {
	return g.publish(ctx, "thing/product/"+sn+"/osd", map[string]any{
		"tid": uuid.NewString(), "bid": uuid.NewString(), "timestamp": time.Now().UnixMilli(),
		"gateway": g.p.RCSN, "data": data,
	})
}
