// Package live opens and closes the live video of an aircraft. Pilot 2 pushes
// RTMP to SRS with a key made for that start; browsers watch from SRS (WebRTC,
// HTTP-FLV or HLS) with a short play token. SRS asks c2-server about both
// through its http_hooks (doc: ภาพสด).
package live

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	fleet "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

const (
	StatusStarting = "starting" // waiting for the picture to reach SRS
	StatusLive     = "live"
	StatusStopped  = "stopped"
	StatusFailed   = "failed"

	// Qualities as DJI numbers them: 0 adaptive, 1 540p, 2 SD, 3 HD, 4 1080p.
	QualityDefault = 3
	QualityMax     = 4

	urlTypeRTMP = 1

	methodStart = "live_start_push"
	methodStop  = "live_stop_push"

	replyTimeout = 10 * time.Second
	playTTL      = 5 * time.Minute // checked when playback starts, not while it runs
	maxCapacity  = 64 << 10
)

var (
	ErrNotFound    = apperr.New(apperr.NotFound, "live_not_found", "ไม่พบภาพสดนี้ หรือปิดไปแล้ว")
	ErrQuality     = apperr.New(apperr.Invalid, "invalid_quality", "quality ต้องเป็น 0 ถึง 4")
	ErrNotAircraft = apperr.New(apperr.Invalid, "not_an_aircraft", "เปิดภาพสดได้เฉพาะโดรน")
	ErrNotActive   = apperr.New(apperr.Conflict, "device_not_active", "โดรนหรือรีโมตยังไม่ได้รับอนุมัติ")
	ErrNoGateway   = apperr.New(apperr.Conflict, "no_controller", "โดรนไม่ได้เชื่อมกับรีโมตอยู่")
	ErrNoCamera    = apperr.New(apperr.Conflict, "no_camera", "รีโมตยังไม่ได้แจ้งว่ามีกล้องใดส่งภาพสดได้ ให้เชื่อมต่อ Pilot 2 ใหม่แล้วลองอีกครั้ง")
	ErrNoReply     = apperr.New(apperr.Unavailable, "controller_no_reply", "รีโมตไม่ตอบคำสั่ง ตรวจว่า Pilot 2 เปิดและออนไลน์อยู่")
	ErrNoBroker    = apperr.New(apperr.Unavailable, "mqtt_unavailable", "ยังไม่ได้เชื่อมต่อ MQTT")
)

// Stream is one running live_stream row as the console shows it.
type Stream struct {
	ID         string    `json:"id"` // also the stream name in SRS
	AircraftSN string    `json:"aircraft_sn"`
	VideoID    string    `json:"video_id"`
	Quality    int       `json:"quality"`
	Status     string    `json:"status"`
	StartedBy  string    `json:"started_by"` // username
	StartedAt  time.Time `json:"started_at"`
}

// PlayURLs are paths on the web origin; the token lasts playTTL.
type PlayURLs struct {
	WHEP string `json:"whep"`
	FLV  string `json:"flv"`
	HLS  string `json:"hls"`
}

// Rows is the database side (Store).
type Rows interface {
	Active(ctx context.Context) ([]Stream, error)
	Create(ctx context.Context, s Stream, userID string, keyHash []byte) error
	SetStatus(ctx context.Context, id, status string) error
	Publish(ctx context.Context, id string, keyHash []byte) (bool, error)
	Unpublish(ctx context.Context, id string) error
	Watchable(ctx context.Context, id string) (bool, error)
}

// Capacities keeps the last live_capacity of each controller, which Pilot 2
// sends only when it changes.
type Capacities interface {
	Set(ctx context.Context, gatewaySN string, raw []byte) error
	Get(ctx context.Context, gatewaySN string) ([]byte, error) // nil when unknown
}

type Devices interface {
	Device(ctx context.Context, sn string) (fleet.Device, error)
}

type Publisher interface {
	Publish(ctx context.Context, topic string, qos byte, payload []byte) error
}

type Deps struct {
	Rows       Rows
	Capacities Capacities
	Devices    Devices
	MQTT       Publisher // nil without a broker
	RTMPURL    string    // what Pilot 2 pushes to: rtmp://host:1935/live
	Key        []byte    // signs play tokens
	Log        zerolog.Logger
}

type Service struct {
	Deps
	now   func() time.Time
	reply time.Duration

	mu      sync.Mutex
	waiting map[string]waiter // tid → the command waiting for its services_reply
}

type waiter struct {
	gateway string
	result  chan int
}

func New(d Deps) *Service {
	return &Service{Deps: d, now: time.Now, reply: replyTimeout, waiting: map[string]waiter{}}
}

// OnState is the mqttbridge sink for thing/product/{gateway_sn}/state.
func (s *Service) OnState(ctx context.Context, m mqttbridge.Message) {
	var d struct {
		Capacity json.RawMessage `json:"live_capacity"`
	}
	if json.Unmarshal(m.Data, &d) != nil || len(d.Capacity) == 0 || len(d.Capacity) > maxCapacity {
		return
	}
	if err := s.Capacities.Set(ctx, m.SN, d.Capacity); err != nil {
		s.Log.Warn().Err(err).Str("sn", m.SN).Msg("live.capacity")
	}
}

// OnReply is the mqttbridge sink for thing/product/{gateway_sn}/services_reply.
func (s *Service) OnReply(_ context.Context, m mqttbridge.Message) {
	var d struct {
		Result *int `json:"result"`
	}
	if json.Unmarshal(m.Data, &d) != nil || d.Result == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w, ok := s.waiting[m.TID]; ok && w.gateway == m.SN {
		delete(s.waiting, m.TID)
		w.result <- *d.Result // buffered
	}
}

// command sends a DJI service call and waits for the controller's answer.
func (s *Service) command(ctx context.Context, gateway, method string, data any) error {
	if s.MQTT == nil {
		return ErrNoBroker
	}
	ctx, cancel := context.WithTimeout(ctx, s.reply)
	defer cancel()
	tid := uuid.NewString()
	b, err := json.Marshal(map[string]any{
		"tid": tid, "bid": uuid.NewString(), "timestamp": s.now().UnixMilli(), "method": method, "data": data,
	})
	if err != nil {
		return err
	}
	w := waiter{gateway: gateway, result: make(chan int, 1)}
	s.mu.Lock()
	s.waiting[tid] = w
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.waiting, tid)
		s.mu.Unlock()
	}()
	if err := s.MQTT.Publish(ctx, "thing/product/"+gateway+"/services", 1, b); err != nil {
		s.Log.Warn().Err(err).Str("gateway", gateway).Str("method", method).Msg("live.command")
		return ErrNoReply
	}
	select {
	case code := <-w.result:
		if code != 0 {
			return apperr.New(apperr.Conflict, "controller_refused", fmt.Sprintf("รีโมตปฏิเสธคำสั่ง (รหัส DJI %d)", code))
		}
		return nil
	case <-ctx.Done():
		return ErrNoReply
	}
}

// gateway returns the approved controller of an approved aircraft.
func (s *Service) gateway(ctx context.Context, sn string) (string, error) {
	d, err := s.Devices.Device(ctx, sn)
	if err != nil {
		return "", err
	}
	if d.Kind != fleet.KindAircraft {
		return "", ErrNotAircraft
	}
	if d.Status != fleet.StatusActive {
		return "", ErrNotActive
	}
	if d.LinkedSN == nil {
		return "", ErrNoGateway
	}
	g, err := s.Devices.Device(ctx, *d.LinkedSN)
	if err != nil {
		return "", err
	}
	if g.Status != fleet.StatusActive {
		return "", ErrNotActive
	}
	return g.SN, nil
}

// List returns the running streams of approved aircraft.
func (s *Service) List(ctx context.Context) ([]Stream, error) { return s.Rows.Active(ctx) }

func (s *Service) running(ctx context.Context, sn string) ([]Stream, error) {
	all, err := s.Rows.Active(ctx)
	if err != nil {
		return nil, err
	}
	var out []Stream
	for _, r := range all {
		if r.AircraftSN == sn {
			out = append(out, r)
		}
	}
	return out, nil
}

// Start asks the controller to push the aircraft's main camera to SRS. The
// answer means the command was accepted; the row turns live when SRS gets the
// picture. A stream already running for that aircraft is replaced.
func (s *Service) Start(ctx context.Context, sn string, quality int, userID, username string) (Stream, error) {
	if quality < 0 || quality > QualityMax {
		return Stream{}, ErrQuality
	}
	gw, err := s.gateway(ctx, sn)
	if err != nil {
		return Stream{}, err
	}
	raw, err := s.Capacities.Get(ctx, gw)
	if err != nil {
		return Stream{}, err
	}
	videoID := mainVideo(raw, sn)
	if videoID == "" {
		return Stream{}, ErrNoCamera
	}
	old, err := s.running(ctx, sn)
	if err != nil {
		return Stream{}, err
	}
	for _, r := range old {
		// A refusal means it was not streaming any more.
		if err := s.command(ctx, gw, methodStop, map[string]any{"video_id": r.VideoID}); errors.Is(err, ErrNoReply) {
			return Stream{}, err
		}
		if err := s.Rows.SetStatus(ctx, r.ID, StatusStopped); err != nil {
			return Stream{}, err
		}
	}

	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return Stream{}, err
	}
	key := hex.EncodeToString(b)
	st := Stream{
		ID: uuid.NewString(), AircraftSN: sn, VideoID: videoID, Quality: quality,
		Status: StatusStarting, StartedBy: username, StartedAt: s.now(),
	}
	if err := s.Rows.Create(ctx, st, userID, hash(key)); err != nil {
		return Stream{}, err
	}
	err = s.command(ctx, gw, methodStart, map[string]any{
		"url_type": urlTypeRTMP, "url": s.RTMPURL + "/" + st.ID + "?key=" + key,
		"video_id": videoID, "video_quality": quality,
	})
	if err != nil {
		// Closes the key too, so a late push is refused by SRS.
		return Stream{}, errors.Join(err, s.Rows.SetStatus(ctx, st.ID, StatusFailed))
	}
	return st, nil
}

// Stop ends the aircraft's stream. While SRS still receives it, the stream
// only counts as stopped once the controller has answered.
func (s *Service) Stop(ctx context.Context, sn string) error {
	rows, err := s.running(ctx, sn)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return ErrNotFound
	}
	gw, gwErr := s.gateway(ctx, sn)
	for _, r := range rows {
		err := gwErr
		if err == nil {
			err = s.command(ctx, gw, methodStop, map[string]any{"video_id": r.VideoID})
		}
		if err != nil && r.Status == StatusLive {
			return err
		}
		if err := s.Rows.SetStatus(ctx, r.ID, StatusStopped); err != nil {
			return err
		}
	}
	return nil
}

// Play returns the three addresses of a running stream.
func (s *Service) Play(ctx context.Context, id string) (PlayURLs, error) {
	if ok, err := s.watchable(ctx, id); err != nil {
		return PlayURLs{}, err
	} else if !ok {
		return PlayURLs{}, ErrNotFound
	}
	tok := s.token(id, s.now().Add(playTTL).Unix())
	return PlayURLs{
		WHEP: "/rtc/v1/whep/?app=live&stream=" + id + "&token=" + tok,
		FLV:  "/live/" + id + ".flv?token=" + tok,
		HLS:  "/live/" + id + ".m3u8?token=" + tok,
	}, nil
}

func (s *Service) watchable(ctx context.Context, id string) (bool, error) {
	if _, err := uuid.Parse(id); err != nil {
		return false, nil
	}
	return s.Rows.Watchable(ctx, id)
}

// token is "{unix expiry}.{HMAC}", so on_play needs no lookup for it.
func (s *Service) token(id string, exp int64) string {
	e := strconv.FormatInt(exp, 10)
	m := hmac.New(sha256.New, s.Key)
	m.Write([]byte("live-play|" + id + "|" + e))
	return e + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Service) tokenOK(id, tok string) bool {
	e, _, _ := strings.Cut(tok, ".")
	exp, err := strconv.ParseInt(e, 10, 64)
	return err == nil && hmac.Equal([]byte(tok), []byte(s.token(id, exp))) && s.now().Unix() < exp
}

// Hook is the part of an SRS http_hooks call that c2-server reads.
type Hook struct {
	Action string `json:"action"`
	App    string `json:"app"`
	Stream string `json:"stream"`
	Param  string `json:"param"` // query string with its leading "?"
}

// Allow answers an SRS hook: false makes SRS drop the client.
func (s *Service) Allow(ctx context.Context, h Hook) (bool, error) {
	id := strings.TrimSuffix(h.Stream, ".m3u8") // SRS keeps it for HLS
	if _, err := uuid.Parse(id); err != nil || h.App != "live" {
		return false, nil
	}
	q, err := url.ParseQuery(strings.TrimPrefix(h.Param, "?"))
	if err != nil {
		return false, nil
	}
	switch h.Action {
	case "on_publish":
		return s.Rows.Publish(ctx, id, hash(q.Get("key")))
	case "on_unpublish":
		return true, s.Rows.Unpublish(ctx, id)
	case "on_play":
		if !s.tokenOK(id, q.Get("token")) {
			return false, nil
		}
		return s.Rows.Watchable(ctx, id)
	}
	return false, nil
}

func hash(key string) []byte {
	h := sha256.Sum256([]byte(key))
	return h[:]
}

// mainVideo picks the aircraft's first camera from live_capacity and returns
// its video_id, {sn}/{camera_index}/{video_index}. The FPV camera (DJI payload
// type 39) is used only when there is no other. Empty when there is none.
func mainVideo(raw []byte, sn string) string {
	var c struct {
		Devices []struct {
			SN      string `json:"sn"`
			Cameras []struct {
				Index  string `json:"camera_index"`
				Videos []struct {
					Index string `json:"video_index"`
				} `json:"video_list"`
			} `json:"camera_list"`
		} `json:"device_list"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return ""
	}
	fpv := ""
	for _, d := range c.Devices {
		if d.SN != sn {
			continue
		}
		for _, cam := range d.Cameras {
			if cam.Index == "" || len(cam.Videos) == 0 || cam.Videos[0].Index == "" {
				continue
			}
			id := sn + "/" + cam.Index + "/" + cam.Videos[0].Index
			if !strings.HasPrefix(cam.Index, "39-") {
				return id
			}
			if fpv == "" {
				fpv = id
			}
		}
	}
	return fpv
}
