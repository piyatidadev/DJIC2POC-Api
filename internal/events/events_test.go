package events

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	fleet "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
)

type fakeFleet map[string]fleet.Device

func (f fakeFleet) Device(_ context.Context, sn string) (fleet.Device, error) {
	d, ok := f[sn]
	if !ok {
		return d, fleet.ErrDeviceNotFound
	}
	return d, nil
}

type fakeStore struct {
	got  []Event
	fail bool
}

func (f *fakeStore) Insert(_ context.Context, e Event) error {
	if f.fail {
		return errors.New("db down")
	}
	f.got = append(f.got, e)
	return nil
}

func TestOnEvent(t *testing.T) {
	ac := "AIRCRAFT1"
	devices := fakeFleet{
		"REMOTE1": {SN: "REMOTE1", Status: fleet.StatusActive, LinkedSN: &ac},
		ac:        {SN: ac, Status: fleet.StatusActive},
	}
	store := &fakeStore{}
	svc := New(devices, nil, store, zerolog.Nop())
	at := time.Now()
	send := func(sn, method, data string) []Event {
		t.Helper()
		store.got = nil
		svc.OnEvent(context.Background(), mqttbridge.Message{SN: sn, Method: method, Received: at, Data: json.RawMessage(data)})
		return store.got
	}
	const a = `{"code":"0x16100083","device_type":"0-99-1","level":2,"module":3,"in_the_sky":1}`
	const b = `{"code":"0x1B","device_type":"2-174-0","level":9}`

	got := send("REMOTE1", "hms", `{"list":[`+a+`,`+a+`]}`)
	if len(got) != 1 || got[0].SN != ac || got[0].Level != 2 || *got[0].Module != 3 || !strings.Contains(got[0].Message, "HMS 0x16100083") {
		t.Fatalf("first alarm: %+v", got)
	}
	if got = send("REMOTE1", "hms", `{"list":[`+a+`,`+b+`]}`); len(got) != 1 || got[0].SN != "REMOTE1" || got[0].Level != LevelWarning {
		t.Fatalf("only the new alarm, on the controller: %+v", got)
	}
	send("REMOTE1", "hms", `{"list":[]}`)
	store.fail = true
	send("REMOTE1", "hms", `{"list":[`+a+`]}`)
	store.fail = false
	if got = send("REMOTE1", "hms", `{"list":[`+a+`]}`); len(got) != 1 {
		t.Fatalf("back again, after a failed write: %+v", got)
	}

	if got = send("REMOTE1", "joystick_invalid_notify", `{"reason":4}`); len(got) != 1 || got[0].SN != ac || got[0].Level != LevelCaution {
		t.Fatalf("joystick: %+v", got)
	}
	if got = send("REMOTE1", "return_home_info", `{}`); len(got) != 1 {
		t.Fatalf("return home: %+v", got)
	}
	at = at.Add(repeatWithin - time.Second)
	if got = send("REMOTE1", "return_home_info", `{}`); len(got) != 0 {
		t.Fatalf("repeated: %+v", got)
	}
	at = at.Add(repeatWithin)
	if got = send("REMOTE1", "return_home_info", `{}`); len(got) != 1 {
		t.Fatalf("next return: %+v", got)
	}

	devices[ac] = fleet.Device{SN: ac, Status: fleet.StatusPending}
	send("REMOTE1", "hms", `{"list":[]}`)
	if got = send("REMOTE1", "hms", `{"list":[`+a+`]}`); len(got) != 0 {
		t.Fatalf("aircraft not approved: %+v", got)
	}
	for _, m := range [][3]string{{"UNKNOWN1", "hms", `{"list":[` + a + `]}`}, {"REMOTE1", "hms", `[]`}, {"REMOTE1", "other", `{}`}} {
		if got = send(m[0], m[1], m[2]); len(got) != 0 {
			t.Fatalf("%v: %+v", m, got)
		}
	}
}

type fakeZones struct {
	noFly   string
	outside bool
	err     error
}

func (f *fakeZones) Breach(context.Context, float64, float64) (string, bool, error) {
	return f.noFly, f.outside, f.err
}

func TestOnFix(t *testing.T) {
	zones, store := &fakeZones{}, &fakeStore{}
	svc := New(fakeFleet{}, zones, store, zerolog.Nop())
	at := time.Now()
	fix := func(z fakeZones, after time.Duration) []Event {
		t.Helper()
		*zones, store.got, at = z, nil, at.Add(after)
		if err := svc.OnFix(context.Background(), "AIRCRAFT1", 14, 100, at); (err != nil) != (z.err != nil || store.fail) {
			t.Fatal(err)
		}
		return store.got
	}
	in := fakeZones{noFly: "โรงเรียน", outside: true}

	if got := fix(fakeZones{}, 0); len(got) != 0 {
		t.Fatalf("allowed: %+v", got)
	}
	fix(fakeZones{err: errors.New("db down")}, time.Second)
	store.fail = true
	fix(in, time.Second)
	store.fail = false
	got := fix(in, time.Second)
	if len(got) != 1 || got[0].SN != "AIRCRAFT1" || got[0].Code != codeNoFly || got[0].Level != LevelWarning || !strings.Contains(got[0].Message, "โรงเรียน") {
		t.Fatalf("no-fly, after a failed write: %+v", got)
	}
	for range 5 { // staying inside is one event, however long
		if got = fix(in, repeatWithin-time.Second); len(got) != 0 {
			t.Fatalf("still inside: %+v", got)
		}
	}
	if got = fix(fakeZones{outside: true}, time.Second); len(got) != 1 || got[0].Code != codeOutsideZone {
		t.Fatalf("outside: %+v", got)
	}
	if got = fix(in, repeatWithin); len(got) != 1 {
		t.Fatalf("back inside later: %+v", got)
	}
}

func TestOnVitals(t *testing.T) {
	store := &fakeStore{}
	svc := New(fakeFleet{}, nil, store, zerolog.Nop())
	at := time.Now()
	codes := func(battery int, wind float64, weak bool, after time.Duration) string {
		t.Helper()
		store.got, at = nil, at.Add(after)
		if err := svc.OnVitals(context.Background(), "AIRCRAFT1", &battery, &wind, weak, at); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range store.got {
			out = append(out, e.Code)
		}
		return strings.Join(out, " ")
	}
	if err := svc.OnVitals(context.Background(), "AIRCRAFT1", nil, nil, false, at); err != nil || len(store.got) != 0 {
		t.Fatalf("nothing reported: %v %+v", err, store.got)
	}
	if got := codes(batteryLow, windHigh-1, false, 0); got != "" {
		t.Fatalf("at the limits: %s", got)
	}
	if got := codes(batteryLow-1, windHigh, true, time.Second); got != "battery_low wind_high link_weak" {
		t.Fatalf("all: %s", got)
	}
	for b := batteryLow - 2; b > batteryLow-10; b-- { // still low is one event, whatever the reading
		if got := codes(b, 0, false, time.Minute); got != "" {
			t.Fatalf("repeated at %d: %s", b, got)
		}
	}
	if got := codes(20, 0, false, repeatWithin); got != "battery_low" {
		t.Fatalf("next flight: %s", got)
	}
}
