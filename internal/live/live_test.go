package live

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	fleet "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
)

const (
	rcSN = "RC000001"
	acSN = "AC000001"
)

type row struct {
	Stream
	key string
}

// fake is the database, Redis, the fleet and a controller that answers with
// result (nil = silent).
type fake struct {
	svc      *Service
	rows     []*row
	capacity []byte
	devices  map[string]fleet.Device
	result   *int
	sent     []string // methods
	pushURL  string
	lens     map[string]string
}

func (f *fake) Active(context.Context) ([]Stream, error) {
	var out []Stream
	for _, r := range f.rows {
		if r.Status == StatusStarting || r.Status == StatusLive {
			out = append(out, r.Stream)
		}
	}
	return out, nil
}

func (f *fake) Create(_ context.Context, s Stream, _ string, keyHash []byte) error {
	f.rows = append(f.rows, &row{s, string(keyHash)})
	return nil
}

func (f *fake) find(id string) *row {
	for _, r := range f.rows {
		if r.ID == id && (r.Status == StatusStarting || r.Status == StatusLive) {
			return r
		}
	}
	return nil
}

func (f *fake) SetStatus(_ context.Context, id, status string) error {
	if r := f.find(id); r != nil {
		r.Status = status
	}
	return nil
}

func (f *fake) Publish(_ context.Context, id string, keyHash []byte) (bool, error) {
	r := f.find(id)
	if r == nil || r.key != string(keyHash) {
		return false, nil
	}
	r.Status = StatusLive
	return true, nil
}

func (f *fake) Unpublish(_ context.Context, id string) error {
	return f.SetStatus(context.Background(), id, StatusStarting)
}

func (f *fake) Watchable(_ context.Context, id string) (bool, error) {
	r := f.find(id)
	return r != nil && r.Status == StatusLive, nil
}

func (f *fake) Set(_ context.Context, _ string, raw []byte) error { f.capacity = raw; return nil }
func (f *fake) Get(context.Context, string) ([]byte, error)       { return f.capacity, nil }

func (f *fake) All(context.Context) ([][]byte, error)             { return [][]byte{f.capacity}, nil }
func (f *fake) SetLens(_ context.Context, id, lens string) error  { f.lens[id] = lens; return nil }
func (f *fake) Lenses(context.Context) (map[string]string, error) { return f.lens, nil }

func (f *fake) Device(_ context.Context, sn string) (fleet.Device, error) {
	d, ok := f.devices[sn]
	if !ok {
		return d, fleet.ErrDeviceNotFound
	}
	return d, nil
}

func (f *fake) MQTTPublish(topic string, payload []byte) {
	var m struct {
		TID    string `json:"tid"`
		Method string `json:"method"`
		Data   struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	_ = json.Unmarshal(payload, &m)
	f.sent = append(f.sent, m.Method)
	if m.Method == methodStart {
		f.pushURL = m.Data.URL
	}
	if f.result == nil || topic != "thing/product/"+rcSN+"/services" {
		return
	}
	// Another controller must not be able to answer.
	f.svc.OnReply(context.Background(), mqttbridge.Message{SN: "RC000002", TID: m.TID, Data: []byte(`{"result":99}`)})
	b, _ := json.Marshal(map[string]int{"result": *f.result})
	f.svc.OnReply(context.Background(), mqttbridge.Message{SN: rcSN, TID: m.TID, Data: b})
}

type pub struct{ f *fake }

func (p pub) Publish(_ context.Context, topic string, _ byte, payload []byte) error {
	p.f.MQTTPublish(topic, payload)
	return nil
}

func setup() (*fake, *Service) {
	rc, zero := rcSN, 0
	f := &fake{result: &zero, lens: map[string]string{}, devices: map[string]fleet.Device{
		acSN: {SN: acSN, Kind: fleet.KindAircraft, Status: fleet.StatusActive, LinkedSN: &rc},
		rcSN: {SN: rcSN, Kind: fleet.KindRC, Status: fleet.StatusActive},
	}}
	f.svc = New(Deps{Rows: f, Capacities: f, Devices: f, MQTT: pub{f}, RTMPURL: "rtmp://h:1935/live", Key: []byte("k"), Log: zerolog.Nop()})
	f.svc.reply = 20 * time.Millisecond
	f.svc.OnState(context.Background(), mqttbridge.Message{SN: rcSN, Data: []byte(`{"live_capacity":{"device_list":[{"sn":"AC000001","camera_list":[
		{"camera_index":"39-0-7","video_list":[{"video_index":"normal-0"}]},
		{"camera_index":"99-0-0","video_list":[{"video_index":"normal-0","switchable_video_types":["wide","zoom","thermal"]}]}]}]}}`)})
	return f, f.svc
}

func TestStreamLifecycle(t *testing.T) {
	ctx := context.Background()
	f, s := setup()
	st, err := s.Start(ctx, acSN, 3, "u", "op")
	if err != nil || st.VideoID != acSN+"/99-0-0/normal-0" || st.Status != StatusStarting {
		t.Fatalf("%+v %v", st, err)
	}
	u, err := url.Parse(f.pushURL)
	if err != nil || u.Path != "/live/"+st.ID || len(u.Query().Get("key")) != 48 {
		t.Fatalf("push url %q %v", f.pushURL, err)
	}
	allow := func(action, stream, param string) bool {
		t.Helper()
		ok, err := s.Allow(ctx, Hook{Action: action, App: "live", Stream: stream, Param: param})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if _, err := s.Play(ctx, st.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("play before the picture: %v", err)
	}
	if allow("on_publish", st.ID, "?key=wrong") || allow("on_publish", st.ID, "") || allow("on_publish", "abc", "?"+u.RawQuery) {
		t.Fatal("published without the key")
	}
	if !allow("on_publish", st.ID, "?"+u.RawQuery) {
		t.Fatal("right key refused")
	}

	p, err := s.Play(ctx, st.ID)
	if err != nil {
		t.Fatal(err)
	}
	param := p.HLS[strings.Index(p.HLS, "?"):]
	if !allow("on_play", st.ID, param) || !allow("on_play", st.ID+".m3u8", param) {
		t.Fatal("right token refused")
	}
	for _, bad := range []string{"", "?token=", "?token=9999999999.x", param + "x", strings.Replace(param, "token=", "token=9", 1)} {
		if allow("on_play", st.ID, bad) {
			t.Errorf("token %q accepted", bad)
		}
	}
	s.now = func() time.Time { return time.Now().Add(playTTL + time.Second) }
	if allow("on_play", st.ID, param) {
		t.Error("expired token accepted")
	}
	s.now = time.Now

	// A link drop: the same key works again.
	if allow("on_unpublish", st.ID, ""); f.rows[0].Status != StatusStarting || !allow("on_publish", st.ID, "?"+u.RawQuery) {
		t.Fatalf("after a drop: %+v", f.rows[0])
	}

	// Starting again replaces it; the old key and token are dead.
	if _, err := s.Start(ctx, acSN, 1, "u", "op"); err != nil || f.rows[0].Status != StatusStopped {
		t.Fatalf("%+v %v", f.rows[0], err)
	}
	if strings.Join(f.sent, " ") != "live_start_push live_stop_push live_start_push" {
		t.Fatalf("sent %v", f.sent)
	}
	if allow("on_play", st.ID, param) || allow("on_publish", st.ID, "?"+u.RawQuery) {
		t.Fatal("stopped stream still open")
	}
}

func TestLens(t *testing.T) {
	ctx := context.Background()
	f, s := setup()
	if err := s.SetLens(ctx, acSN, "zoom"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no stream: %v", err)
	}
	if _, err := s.Start(ctx, acSN, 3, "u", "op"); err != nil {
		t.Fatal(err)
	}
	lens := func() string {
		t.Helper()
		l, err := s.List(ctx)
		if err != nil || len(l) != 1 || strings.Join(l[0].Lenses, " ") != "wide zoom thermal" {
			t.Fatalf("%+v %v", l, err)
		}
		return l[0].Lens
	}
	if lens() != "" {
		t.Fatal("lens known before the controller said so")
	}
	if err := s.SetLens(ctx, acSN, "normal"); !errors.Is(err, ErrLens) || len(f.sent) != 1 {
		t.Fatalf("lens the camera lacks: %v %v", err, f.sent)
	}
	if err := s.SetLens(ctx, acSN, "zoom"); err != nil || lens() != "zoom" || f.sent[1] != methodLens {
		t.Fatalf("%v %v", err, f.sent)
	}
	// The pilot changes it; another controller cannot speak for this camera.
	status := []byte(`{"live_status":[{"video_id":"AC000001/99-0-0/normal-0","video_type":"thermal"},{"video_id":"X/1/1","video_type":"wide"}]}`)
	s.OnState(ctx, mqttbridge.Message{SN: rcSN, Data: status})
	if lens() != "thermal" || len(f.lens) != 1 {
		t.Fatalf("%v", f.lens)
	}
	f.result = nil
	if err := s.SetLens(ctx, acSN, "wide"); !errors.Is(err, ErrNoReply) || lens() != "thermal" {
		t.Fatalf("silent controller: %v %v", err, f.lens)
	}
}

func TestStartErrors(t *testing.T) {
	ctx := context.Background()
	refused := 513003
	for name, c := range map[string]struct {
		change func(*fake)
		sn     string
		q      int
		want   string
	}{
		"quality":    {func(*fake) {}, acSN, 5, "invalid_quality"},
		"unknown":    {func(*fake) {}, "NOPE0001", 3, "device_not_found"},
		"controller": {func(*fake) {}, rcSN, 3, "not_an_aircraft"},
		"pending rc": {func(f *fake) { f.devices[rcSN] = fleet.Device{SN: rcSN, Status: fleet.StatusPending} }, acSN, 3, "device_not_active"},
		"unlinked": {func(f *fake) {
			f.devices[acSN] = fleet.Device{SN: acSN, Kind: fleet.KindAircraft, Status: fleet.StatusActive}
		}, acSN, 3, "no_controller"},
		"no camera": {func(f *fake) { f.capacity = nil }, acSN, 3, "no_camera"},
		"silent":    {func(f *fake) { f.result = nil }, acSN, 3, "controller_no_reply"},
		"refused":   {func(f *fake) { f.result = &refused }, acSN, 3, "controller_refused"},
	} {
		t.Run(name, func(t *testing.T) {
			f, s := setup()
			c.change(f)
			if _, err := s.Start(ctx, c.sn, c.q, "u", "op"); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v", err)
			}
			if left, _ := f.Active(ctx); len(left) != 0 {
				t.Fatalf("left open: %+v", left)
			}
		})
	}
}

// A silent controller that still sends the picture must not look stopped.
func TestStopSilentController(t *testing.T) {
	ctx := context.Background()
	f, s := setup()
	if err := s.Stop(ctx, acSN); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.Start(ctx, acSN, 3, "u", "op"); err != nil {
		t.Fatal(err)
	}
	f.result, f.rows[0].Status = nil, StatusLive
	if err := s.Stop(ctx, acSN); !errors.Is(err, ErrNoReply) || f.rows[0].Status != StatusLive {
		t.Fatalf("live: %v %s", err, f.rows[0].Status)
	}
	f.rows[0].Status = StatusStarting
	if err := s.Stop(ctx, acSN); err != nil || f.rows[0].Status != StatusStopped {
		t.Fatalf("starting: %v %s", err, f.rows[0].Status)
	}
}

type alertLog []string

func (a *alertLog) OnLiveStart(_ context.Context, sn string, _ time.Time) error {
	*a = append(*a, sn)
	return errors.New("only logged")
}

func TestStartAlert(t *testing.T) {
	f, s := setup()
	var got alertLog
	s.Alerts = &got
	if _, err := s.Start(context.Background(), acSN, 3, "u", "op"); err != nil || len(got) != 1 || got[0] != acSN {
		t.Fatalf("%v %v", got, err)
	}
	refused := 1
	f.result = &refused
	if _, err := s.Start(context.Background(), acSN, 3, "u", "op"); err == nil || len(got) != 1 {
		t.Fatalf("refused: %v %v", got, err)
	}
}
