// Package mqttbridge receives the DJI Cloud API device messages that Pilot 2
// publishes on thing/product/{sn}/{kind} and hands them to the modules that
// registered for that kind (telemetry for osd/state, later events,
// services_reply, …).
//
// It only parses the common frame. The topic SN is authentic: the Mosquitto
// ACLs (fleet module) let a controller publish only on its own topics and on
// those of the aircraft paired with it. Whether a device is approved is for
// the receiving module to check (fleet ActiveDevice).
//
// Messages of one SN are handled in arrival order by one worker; different
// SNs are spread over several workers so a slow sink for one aircraft does
// not hold up the others. When a worker's queue is full new messages are
// dropped (osd comes again a moment later) and counted in the log.
package mqttbridge

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// Kind is the rest of thing/product/{sn}/{kind}.
type Kind string

const (
	KindOSD           Kind = "osd"
	KindState         Kind = "state"
	KindEvents        Kind = "events"
	KindRequests      Kind = "requests"
	KindServicesReply Kind = "services_reply"
	KindDRCUp         Kind = "drc/up"
)

// Message is one device message.
type Message struct {
	SN      string // device the message is about (topic)
	Kind    Kind
	Gateway string // controller that sent it; equals SN for the controller's own data
	TID     string
	BID     string
	Method  string
	Seq     int64 // drc/up only: number of the drc/down message it answers
	// NeedReply: the controller expects an events_reply.
	NeedReply bool
	DeviceTS  time.Time // envelope timestamp (device clock), zero if missing
	Received  time.Time // server time
	Data      json.RawMessage
}

// Sink handles one message. It runs on a bridge worker: keep it short.
type Sink func(ctx context.Context, m Message)

// PubSub is the part of the MQTT client the bridge needs (mqttx.Client).
type PubSub interface {
	Subscribe(ctx context.Context, topic string, qos byte, h func(topic string, payload []byte)) error
}

type Options struct {
	Workers   int // default 4
	QueueSize int // per worker, default 1024
}

type Bridge struct {
	ps    PubSub
	log   zerolog.Logger
	sinks map[Kind][]Sink
	qs    []chan Message
	now   func() time.Time

	dropped atomic.Int64
	bad     atomic.Int64
}

func New(ps PubSub, log zerolog.Logger, o Options) *Bridge {
	if o.Workers <= 0 {
		o.Workers = 4
	}
	if o.QueueSize <= 0 {
		o.QueueSize = 1024
	}
	b := &Bridge{ps: ps, log: log, sinks: map[Kind][]Sink{}, now: time.Now}
	for range o.Workers {
		b.qs = append(b.qs, make(chan Message, o.QueueSize))
	}
	return b
}

// Handle registers a sink for a kind. Call it before Start.
func (b *Bridge) Handle(k Kind, s Sink) { b.sinks[k] = append(b.sinks[k], s) }

// Start subscribes to every kind that has a sink and runs the workers until
// ctx ends.
func (b *Bridge) Start(ctx context.Context) error {
	for k := range b.sinks {
		if err := b.ps.Subscribe(ctx, "thing/product/+/"+string(k), 0, b.onMessage); err != nil {
			return err
		}
	}
	for _, q := range b.qs {
		go b.work(ctx, q)
	}
	go b.report(ctx)
	return nil
}

// envelope is the common DJI Cloud API frame.
type envelope struct {
	TID       string          `json:"tid"`
	BID       string          `json:"bid"`
	Timestamp int64           `json:"timestamp"`
	Method    string          `json:"method"`
	Gateway   string          `json:"gateway"`
	Seq       int64           `json:"seq"`
	NeedReply int             `json:"need_reply"`
	Data      json.RawMessage `json:"data"`
}

// ParseTopic returns {sn} and {kind} of thing/product/{sn}/{kind}.
func ParseTopic(topic string) (sn string, k Kind, ok bool) {
	p := strings.SplitN(topic, "/", 4)
	if len(p) != 4 || (strings.Contains(p[3], "/") && Kind(p[3]) != KindDRCUp) || p[0] != "thing" || p[1] != "product" || !validSN(p[2]) {
		return "", "", false
	}
	return p[2], Kind(p[3]), true
}

// validSN is the fleet's SN rule (^[A-Za-z0-9]{6,64}$), without a regexp on
// this hot path.
func validSN(s string) bool {
	if len(s) < 6 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// Decode builds a Message from a topic and payload.
func Decode(topic string, payload []byte, received time.Time) (Message, bool) {
	sn, k, ok := ParseTopic(topic)
	if !ok {
		return Message{}, false
	}
	var env envelope
	if err := json.Unmarshal(payload, &env); err != nil || len(env.Data) == 0 {
		return Message{}, false
	}
	gw := env.Gateway
	if gw == "" || !validSN(gw) {
		gw = sn
	}
	m := Message{
		SN: sn, Kind: k, Gateway: gw, TID: env.TID, BID: env.BID, Method: env.Method, Seq: env.Seq, NeedReply: env.NeedReply == 1,
		Received: received, Data: env.Data,
	}
	if env.Timestamp > 0 {
		m.DeviceTS = time.UnixMilli(env.Timestamp)
	}
	return m, true
}

func (b *Bridge) onMessage(topic string, payload []byte) {
	m, ok := Decode(topic, payload, b.now())
	if !ok {
		b.bad.Add(1)
		return
	}
	if len(b.sinks[m.Kind]) == 0 {
		return
	}
	select {
	case b.qs[shard(m.SN, len(b.qs))] <- m:
	default:
		b.dropped.Add(1)
	}
}

func shard(sn string, n int) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sn))
	return int(h.Sum32() % uint32(n)) //nolint:gosec // n is the small, positive worker count
}

func (b *Bridge) work(ctx context.Context, q chan Message) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-q:
			for _, s := range b.sinks[m.Kind] {
				b.safe(ctx, s, m)
			}
		}
	}
}

// safe keeps one bad message from stopping the worker.
func (b *Bridge) safe(ctx context.Context, s Sink, m Message) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Error().Interface("panic", r).Str("sn", m.SN).Str("kind", string(m.Kind)).Msg("mqttbridge.sink_panic")
		}
	}()
	s(ctx, m)
}

// report logs dropped and malformed messages once a minute, if any.
func (b *Bridge) report(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d, bad := b.dropped.Swap(0), b.bad.Swap(0)
			if d > 0 || bad > 0 {
				b.log.Warn().Int64("dropped", d).Int64("malformed", bad).Msg("mqttbridge.lost_messages")
			}
		}
	}
}
