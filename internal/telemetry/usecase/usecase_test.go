package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

type fakeDevices struct {
	m       map[string]DeviceInfo
	seen    []time.Time
	seenErr error
}

func (f *fakeDevices) MarkSeen(_ context.Context, _ string, at time.Time) error {
	if f.seenErr != nil {
		return f.seenErr
	}
	f.seen = append(f.seen, at)
	return nil
}

func (f *fakeDevices) DeviceInfo(_ context.Context, sn string) (DeviceInfo, error) {
	return f.m[sn], nil
}

type fakeLatest struct {
	mu  sync.Mutex
	m   map[string]domain.Live
	set int
}

func (f *fakeLatest) Set(_ context.Context, l domain.Live, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[l.SN] = l
	f.set++
	return nil
}

func (f *fakeLatest) Snapshot(context.Context, time.Time) ([]domain.Live, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.Live
	for _, l := range f.m {
		out = append(out, l)
	}
	return out, nil
}

type fakeTracks struct {
	points  []domain.Point
	flights map[string]*domain.Flight
	n       int
}

func (f *fakeTracks) InsertPoint(_ context.Context, p domain.Point) error {
	f.points = append(f.points, p)
	return nil
}

func (f *fakeTracks) OpenFlight(_ context.Context, sn string) (*domain.Flight, error) {
	for _, fl := range f.flights {
		if fl.AircraftSN == sn && fl.EndedAt == nil {
			cp := *fl
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeTracks) CreateFlight(_ context.Context, fl domain.Flight) (domain.Flight, error) {
	f.n++
	fl.ID = fmt.Sprintf("f%d", f.n)
	f.flights[fl.ID] = &fl
	return fl, nil
}

func (f *fakeTracks) UpdateFlight(_ context.Context, fl domain.Flight) error {
	cp := fl
	f.flights[fl.ID] = &cp
	return nil
}

type fakeHub struct{ events []domain.Event }

func (f *fakeHub) Publish(e domain.Event) { f.events = append(f.events, e) }

type env struct {
	svc    *Service
	now    time.Time
	dev    *fakeDevices
	latest *fakeLatest
	tracks *fakeTracks
	hub    *fakeHub
}

const (
	acSN = "AIRCRAFT0001"
	rcSN = "RCSN00000001"
	ws   = "f307e8fb-6498-4ec8-a119-90bb831ce5fd"
)

func newEnv() *env {
	e := &env{
		now: time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC),
		dev: &fakeDevices{m: map[string]DeviceInfo{
			acSN: {Active: true, Kind: domain.KindAircraft, WorkspaceID: ws},
			rcSN: {Active: true, Kind: domain.KindRC, WorkspaceID: ws},
		}},
		latest: &fakeLatest{m: map[string]domain.Live{}},
		tracks: &fakeTracks{flights: map[string]*domain.Flight{}},
		hub:    &fakeHub{},
	}
	e.svc = New(Deps{Devices: e.dev, Latest: e.latest, Tracks: e.tracks, Hub: e.hub,
		Log: zerolog.Nop(), Now: func() time.Time { return e.now }})
	return e
}

func (e *env) osd(sn string, data map[string]any) {
	b, _ := json.Marshal(data)
	e.svc.OnOSD(context.Background(), mqttbridge.Message{SN: sn, Kind: mqttbridge.KindOSD, Gateway: rcSN, Received: e.now, Data: b})
}

func acOSD(lat, lng, elev float64, mode int) map[string]any {
	return map[string]any{"latitude": lat, "longitude": lng, "height": 20 + elev, "elevation": elev,
		"horizontal_speed": 5, "attitude_head": 90, "mode_code": mode, "battery": map[string]any{"capacity_percent": 80}}
}

func TestInactiveDeviceDropped(t *testing.T) {
	e := newEnv()
	e.dev.m[acSN] = DeviceInfo{Active: false, Kind: domain.KindAircraft}
	e.osd(acSN, acOSD(13.7, 100.5, 0, 0))
	if len(e.hub.events) != 0 || len(e.tracks.points) != 0 || e.latest.set != 0 {
		t.Fatal("data from a pending device was used")
	}
	// Unknown SN too.
	e.osd("UNKNOWN0001", acOSD(13.7, 100.5, 0, 0))
	if len(e.hub.events) != 0 {
		t.Fatal("data from an unknown device was used")
	}
}

func TestLiveMergeAndThrottle(t *testing.T) {
	e := newEnv()
	e.osd(acSN, acOSD(13.7, 100.5, 0, 0))
	if len(e.hub.events) != 1 {
		t.Fatalf("events %d", len(e.hub.events))
	}
	l := e.hub.events[0].Live
	if !l.Online || l.Kind != domain.KindAircraft || *l.Battery != 80 || *l.Lat != 13.7 || l.GatewaySN != rcSN {
		t.Fatalf("live %+v", l)
	}
	// 10 Hz for one second → at most 5 more emits, 1 point (first) + 1 at t=1s.
	for i := 1; i <= 10; i++ {
		e.now = e.now.Add(100 * time.Millisecond)
		e.osd(acSN, map[string]any{"latitude": 13.7 + float64(i)*1e-5}) // partial message
	}
	if n := len(e.hub.events); n > 6 || n < 5 {
		t.Fatalf("emits after 10 Hz second: %d", n)
	}
	last := e.latest.m[acSN]
	if last.Battery == nil || *last.Battery != 80 || last.Heading == nil {
		t.Fatal("partial osd erased earlier fields")
	}
	if len(e.tracks.points) != 2 {
		t.Fatalf("points %d, want 2 (1 Hz)", len(e.tracks.points))
	}
}

func TestRCHasNoFlight(t *testing.T) {
	e := newEnv()
	e.osd(rcSN, map[string]any{"latitude": 13.7, "longitude": 100.5, "capacity_percent": 55})
	l := e.latest.m[rcSN]
	if l.Kind != domain.KindRC || *l.Battery != 55 || l.Airborne {
		t.Fatalf("rc live %+v", l)
	}
	if len(e.tracks.points) != 0 {
		t.Fatal("rc stored track points")
	}
}

func TestFlightCut(t *testing.T) {
	e := newEnv()
	step := func(d time.Duration, lat float64, elev float64, mode int) {
		e.now = e.now.Add(d)
		e.osd(acSN, acOSD(lat, 100.5, elev, mode))
	}
	step(0, 13.7000, 0, 0) // on the ground
	if len(e.tracks.flights) != 0 {
		t.Fatal("flight on the ground")
	}
	step(time.Second, 13.7000, 2, 4) // auto takeoff
	if len(e.tracks.flights) != 1 {
		t.Fatalf("flights %d", len(e.tracks.flights))
	}
	f := e.tracks.flights["f1"]
	if f.RCSN != rcSN || f.TakeoffLat == nil || *f.TakeoffLat != 13.7 || f.TakeoffEll == nil || *f.TakeoffEll != 20 {
		t.Fatalf("flight start %+v", f)
	}
	if !e.latest.m[acSN].Airborne || e.latest.m[acSN].FlightID == nil {
		t.Fatal("live not airborne")
	}
	for i := 1; i <= 20; i++ { // ~111 m north per 0.001°
		step(time.Second, 13.7000+float64(i)*0.0001, 30, 3)
	}
	step(time.Second, 13.7020, 0, 0) // landed
	step(20*time.Second, 13.7020, 0, 0)
	if e.tracks.flights["f1"].EndedAt != nil {
		t.Fatal("ended before 30 s on the ground")
	}
	landedAt := e.now.Add(-20 * time.Second)
	step(11*time.Second, 13.7020, 0, 0)
	f = e.tracks.flights["f1"]
	if f.EndedAt == nil || !f.EndedAt.Equal(landedAt) {
		t.Fatalf("ended at %v, want %v", f.EndedAt, landedAt)
	}
	if f.DistanceM < 200 || f.DistanceM > 250 {
		t.Fatalf("distance %.1f", f.DistanceM)
	}
	if f.MaxElevation == nil || *f.MaxElevation != 30 {
		t.Fatalf("max elevation %v", f.MaxElevation)
	}
	if e.latest.m[acSN].FlightID != nil {
		t.Fatal("flight id kept after landing")
	}
	// Points of the flight carry its id.
	withID := 0
	for _, p := range e.tracks.points {
		if p.FlightID != nil && *p.FlightID == "f1" {
			withID++
		}
	}
	if withID < 20 {
		t.Fatalf("points with flight id: %d", withID)
	}
}

func TestSweepOfflineAndLostFlight(t *testing.T) {
	e := newEnv()
	e.osd(acSN, acOSD(13.7, 100.5, 50, 3))
	start := e.now
	e.now = e.now.Add(31 * time.Second)
	e.svc.Sweep(context.Background())
	last := e.hub.events[len(e.hub.events)-1]
	if last.Type != "offline" || last.SN != acSN || e.latest.m[acSN].Online {
		t.Fatalf("not offline: %+v", last)
	}
	if e.tracks.flights["f1"].EndedAt != nil {
		t.Fatal("flight ended too early")
	}
	e.now = start.Add(2*time.Minute + time.Second)
	e.svc.Sweep(context.Background())
	if f := e.tracks.flights["f1"]; f.EndedAt == nil || !f.EndedAt.Equal(start) {
		t.Fatalf("lost flight end %v", f.EndedAt)
	}
}

func TestSweepSavesLastSeen(t *testing.T) {
	e := newEnv()
	ctx := context.Background()
	e.osd(rcSN, map[string]any{"capacity_percent": 55})
	heard := e.now
	e.svc.Sweep(ctx)
	if len(e.dev.seen) != 0 {
		t.Fatal("saved while online")
	}
	e.now = heard.Add(31 * time.Second)
	e.dev.seenErr = errors.New("db down")
	e.svc.Sweep(ctx)
	e.dev.seenErr = nil
	e.svc.Sweep(ctx) // retries
	e.svc.Sweep(ctx) // nothing new to save
	if len(e.dev.seen) != 1 || !e.dev.seen[0].Equal(heard) {
		t.Fatalf("saved %v, want once %v", e.dev.seen, heard)
	}
}

func TestResumeOpenFlightAfterRestart(t *testing.T) {
	e := newEnv()
	open := &domain.Flight{ID: "old", AircraftSN: acSN, StartedAt: e.now.Add(-10 * time.Minute),
		LastActivity: e.now.Add(-30 * time.Second)}
	e.tracks.flights["old"] = open
	e.osd(acSN, acOSD(13.7, 100.5, 40, 3))
	if id := e.latest.m[acSN].FlightID; id == nil || *id != "old" {
		t.Fatalf("not resumed: %v", id)
	}

	// A stale open flight is closed and a new one starts.
	e2 := newEnv()
	e2.tracks.flights["stale"] = &domain.Flight{ID: "stale", AircraftSN: acSN, StartedAt: e2.now.Add(-time.Hour),
		LastActivity: e2.now.Add(-50 * time.Minute)}
	e2.osd(acSN, acOSD(13.7, 100.5, 40, 3))
	if f := e2.tracks.flights["stale"]; f.EndedAt == nil || !f.EndedAt.Equal(e2.now.Add(-50*time.Minute)) {
		t.Fatalf("stale flight end %v", f.EndedAt)
	}
	if id := e2.latest.m[acSN].FlightID; id == nil || *id == "stale" {
		t.Fatalf("new flight not started: %v", id)
	}
}

func TestSnapshotFiltersSuspended(t *testing.T) {
	e := newEnv()
	e.osd(acSN, acOSD(13.7, 100.5, 0, 0))
	e.osd(rcSN, map[string]any{"latitude": 13.7, "longitude": 100.5})
	e.dev.m[rcSN] = DeviceInfo{Active: false, Kind: domain.KindRC}
	e.now = e.now.Add(11 * time.Second) // device cache expired
	got, err := e.svc.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SN != acSN {
		t.Fatalf("snapshot %+v", got)
	}
}

type fakeAlerts struct{ got, flights, vitals []string }

func (f *fakeAlerts) OnFix(_ context.Context, sn string, lat, lng float64, _ time.Time) error {
	f.got = append(f.got, fmt.Sprint(sn, lat, lng))
	return errors.New("only logged")
}

func (f *fakeAlerts) OnVitals(_ context.Context, sn string, battery *int, wind *float64, weak bool, _ time.Time) error {
	f.vitals = append(f.vitals, fmt.Sprint(sn, " ", *battery, " ", wind != nil && *wind == 120, " ", weak))
	return nil
}

func (f *fakeAlerts) OnTakeoff(_ context.Context, sn string, _ time.Time) error {
	f.flights = append(f.flights, "up")
	return nil
}

func (f *fakeAlerts) OnLanded(_ context.Context, sn string, home bool, _ time.Time) error {
	f.flights = append(f.flights, fmt.Sprint("down ", home))
	return nil
}

func TestFlightAlerts(t *testing.T) {
	e, f := newEnv(), &fakeAlerts{}
	e.svc.Alerts = f
	fly := func(modes ...int) {
		for _, m := range modes {
			e.osd(acSN, acOSD(14, 100, 10, m))
			e.now = e.now.Add(time.Second)
		}
		e.osd(acSN, acOSD(14, 100, 0, domain.ModeStandby))
		e.now = e.now.Add(landedAfter)
	}
	fly(domain.ModeManual, domain.ModeAutoRTH, domain.ModeAutoLanding)
	e.osd(acSN, acOSD(14, 100, 0, domain.ModeStandby))
	fly(domain.ModeAutoRTH, domain.ModeManual, domain.ModeAutoLanding) // the pilot took over
	e.svc.Sweep(context.Background())
	fly(domain.ModeAutoRTH)
	e.osd(acSN, acOSD(14, 100, 10, domain.ModeManual)) // up again before the flight was cut
	e.now = e.now.Add(lostAfter)
	e.svc.Sweep(context.Background()) // lost in the air is no landing
	if got := strings.Join(f.flights, ","); got != "up,down true,up,down false,up" {
		t.Fatal(got)
	}
}

func TestVitals(t *testing.T) {
	e, f := newEnv(), &fakeAlerts{}
	e.svc.Alerts = f
	link := func(sdr, lte int) {
		e.osd(rcSN, map[string]any{"wireless_link": map[string]any{"sdr_quality": sdr, "4g_quality": lte}})
	}
	send := func(mode int) {
		o := acOSD(0, 0, 10, mode) // needs no GPS
		o["wind_speed"] = 120
		for range 5 { // 5 Hz for a second
			e.osd(acSN, o)
			e.now = e.now.Add(200 * time.Millisecond)
		}
	}
	send(domain.ModeStandby)
	link(1, 0)
	send(domain.ModeManual)
	link(1, 4)
	send(domain.ModeManual)
	want := acSN + " 80 true true," + acSN + " 80 true false"
	if got := strings.Join(f.vitals, ","); got != want {
		t.Fatal(got)
	}
}

func TestFixesOnlyWhileFlying(t *testing.T) {
	e, f := newEnv(), &fakeAlerts{}
	e.svc.Alerts = f
	e.osd(acSN, acOSD(14, 100, 0, domain.ModeStandby))
	e.osd(rcSN, acOSD(14, 100, 50, domain.ModeManual))
	e.now = e.now.Add(time.Second)
	e.osd(acSN, acOSD(0, 0, 50, domain.ModeManual)) // no GPS yet
	if len(f.got) != 0 {
		t.Fatalf("%v", f.got)
	}
	for range 10 { // 5 Hz for 2 seconds
		e.osd(acSN, acOSD(14, 100, 50, domain.ModeManual))
		e.now = e.now.Add(200 * time.Millisecond)
	}
	if len(f.got) != 2 || f.got[0] != fmt.Sprint(acSN, 14.0, 100.0) {
		t.Fatalf("%v", f.got)
	}
}
