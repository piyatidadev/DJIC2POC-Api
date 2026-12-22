package handler

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
)

// StatusTopic is where gateways publish update_topo (DJI Cloud API).
const StatusTopic = "sys/product/+/status"

// PubSub is the part of the MQTT client the listener needs (mqttx.Client).
type PubSub interface {
	Publish(ctx context.Context, topic string, qos byte, payload []byte) error
	Subscribe(ctx context.Context, topic string, qos byte, h func(topic string, payload []byte)) error
}

// TopoListener receives update_topo from sys/product/{gateway_sn}/status,
// applies it and answers on sys/product/{gateway_sn}/status_reply.
// Messages are handled one at a time, in arrival order, so a quick
// connect/disconnect from one controller cannot be applied backwards.
type TopoListener struct {
	svc   *usecase.Service
	ps    PubSub
	log   zerolog.Logger
	queue chan topoMsg
	now   func() time.Time
}

type topoMsg struct {
	gateway string
	env     envelope
}

// envelope is the common DJI Cloud API message frame.
type envelope struct {
	TID       string          `json:"tid"`
	BID       string          `json:"bid"`
	Timestamp int64           `json:"timestamp"`
	Method    string          `json:"method"`
	Gateway   string          `json:"gateway,omitempty"`
	Data      json.RawMessage `json:"data"`
}

func NewTopoListener(svc *usecase.Service, ps PubSub, log zerolog.Logger) *TopoListener {
	return &TopoListener{svc: svc, ps: ps, log: log, queue: make(chan topoMsg, 256), now: time.Now}
}

// Start subscribes and runs the worker until ctx ends.
func (l *TopoListener) Start(ctx context.Context) error {
	if err := l.ps.Subscribe(ctx, StatusTopic, 1, l.onMessage); err != nil {
		return err
	}
	go l.run(ctx)
	return nil
}

// gatewayFromTopic returns {sn} of sys/product/{sn}/status.
func gatewayFromTopic(topic string) (string, bool) {
	parts := strings.Split(topic, "/")
	if len(parts) != 4 || parts[0] != "sys" || parts[1] != "product" || parts[3] != "status" {
		return "", false
	}
	return parts[2], domain.SNPattern.MatchString(parts[2])
}

func (l *TopoListener) onMessage(topic string, payload []byte) {
	gw, ok := gatewayFromTopic(topic)
	if !ok {
		return
	}
	var env envelope
	if err := json.Unmarshal(payload, &env); err != nil {
		l.log.Warn().Err(err).Str("gateway_sn", gw).Msg("fleet.topo.bad_json")
		return
	}
	if env.Method != "update_topo" {
		return
	}
	select {
	case l.queue <- topoMsg{gateway: gw, env: env}:
	default:
		l.log.Error().Str("gateway_sn", gw).Msg("fleet.topo.queue_full")
	}
}

func (l *TopoListener) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-l.queue:
			l.handle(ctx, m)
		}
	}
}

func (l *TopoListener) handle(ctx context.Context, m topoMsg) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var t domain.Topo
	if err := json.Unmarshal(m.env.Data, &t); err != nil {
		l.log.Warn().Err(err).Str("gateway_sn", m.gateway).Msg("fleet.topo.bad_data")
		return
	}
	res, err := l.svc.HandleTopo(ctx, m.gateway, t)
	if err != nil {
		// No reply: Pilot 2 sends update_topo again on its next connect.
		l.log.Error().Err(err).Str("gateway_sn", m.gateway).Msg("fleet.topo.failed")
		return
	}
	if !res.Known {
		return
	}
	l.log.Info().Str("gateway_sn", m.gateway).Str("aircraft_sn", res.AircraftSN).
		Bool("link_changed", res.LinkChanged).Bool("new_aircraft", res.NewAircraft).Msg("fleet.topo.applied")

	reply, _ := json.Marshal(envelope{
		TID: m.env.TID, BID: m.env.BID, Timestamp: l.now().UnixMilli(), Method: "update_topo",
		Data: json.RawMessage(`{"result":0}`),
	})
	if err := l.ps.Publish(ctx, "sys/product/"+m.gateway+"/status_reply", 1, reply); err != nil {
		l.log.Warn().Err(err).Str("gateway_sn", m.gateway).Msg("fleet.topo.reply_failed")
	}
}
