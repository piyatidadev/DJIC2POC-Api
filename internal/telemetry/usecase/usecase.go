// Package usecase turns DJI osd messages into live status, flight tracks and
// flights (doc: สถานะสด).
//
//	Pilot 2 osd → Mosquitto → mqttbridge → OnOSD:
//	  1. drop it unless the fleet says the SN is approved (cached 10 s)
//	  2. merge it into the device's live status
//	  3. aircraft: cut flights from mode_code, store 1 track point per second
//	  4. at most 5 times a second per device: write latest:{sn} to Redis
//	     (60 s TTL) and push it to the WebSocket hub
//
// Sweep (every few seconds) marks silent devices offline and closes the
// flight of an aircraft that went silent in the air.
//
// State per device lives in memory: one c2-server per deployment in the POC.
// An open flight survives a restart: the first osd after it reloads the open
// row from Postgres and carries on if the aircraft was heard recently.
package usecase

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

// DeviceInfo is what the fleet module tells us about an SN.
type DeviceInfo struct {
	Active      bool // approved; anything else is dropped
	Kind        domain.Kind
	WorkspaceID string
}

// Devices is the fleet module, seen from telemetry.
type Devices interface {
	DeviceInfo(ctx context.Context, sn string) (DeviceInfo, error) // unknown SN = zero value, nil
	// MarkSeen keeps the last osd time after latest:{sn} has expired.
	MarkSeen(ctx context.Context, sn string, at time.Time) error
}

// Latest is the Redis store of the newest status per device.
type Latest interface {
	Set(ctx context.Context, l domain.Live, ttl time.Duration) error
	// Snapshot returns the devices written since the given time.
	Snapshot(ctx context.Context, since time.Time) ([]domain.Live, error)
}

// Tracks is the Postgres store of flights and track points.
type Tracks interface {
	InsertPoint(ctx context.Context, p domain.Point) error
	// OpenFlight returns the aircraft's flight without ended_at, or nil.
	OpenFlight(ctx context.Context, aircraftSN string) (*domain.Flight, error)
	// CreateFlight inserts f; if another open flight exists for the aircraft
	// it returns that one instead.
	CreateFlight(ctx context.Context, f domain.Flight) (domain.Flight, error)
	UpdateFlight(ctx context.Context, f domain.Flight) error // distance_m, max_elevation, ended_at
}

// Publisher is the WebSocket hub.
type Publisher interface {
	Publish(e domain.Event)
}

// Alerts is the events module: it hears about flights, and once a second
// where a flying aircraft is and how it is doing.
type Alerts interface {
	OnTakeoff(ctx context.Context, sn string, at time.Time) error
	OnLanded(ctx context.Context, sn string, returnedHome bool, at time.Time) error
	OnFix(ctx context.Context, sn string, lat, lng float64, at time.Time) error
	OnVitals(ctx context.Context, sn string, battery *int, wind *float64, weakLink bool, at time.Time) error
}

type Deps struct {
	Devices Devices
	Latest  Latest
	Tracks  Tracks
	Hub     Publisher
	Alerts  Alerts // nil = nobody listens
	Log     zerolog.Logger
	Now     func() time.Time
}

// Timing rules. Variables so tests can shorten them.
var (
	deviceCacheTTL = 10 * time.Second
	emitEvery      = 200 * time.Millisecond // ≤ 5 updates/s/device to the web (doc)
	pointEvery     = time.Second            // telemetry_point: 1 per second
	latestTTL      = 60 * time.Second       // latest:{sn} (doc)
	offlineAfter   = 30 * time.Second
	landedAfter    = 30 * time.Second // on the ground this long = flight ended (doc)
	lostAfter      = 2 * time.Minute  // silent in the air this long = flight ended
	forgetAfter    = 10 * time.Minute
	flightSaveEach = 15 * time.Second
	maxStepM       = 1000.0 // ignore position jumps above this between two fixes
	weakLinkMax    = 1      // link quality 0 to 5, this or less = weak
)

type Service struct {
	Deps

	mu      sync.Mutex
	devices map[string]*devState
	cache   map[string]cachedInfo
	logged  map[string]time.Time
	weak    map[string]bool // controller SN → its link to the aircraft is weak
}

type cachedInfo struct {
	info DeviceInfo
	at   time.Time
}

type devState struct {
	mu   sync.Mutex
	live domain.Live
	info DeviceInfo

	lastSeen   time.Time
	savedSeen  time.Time // lastSeen as stored by MarkSeen
	lastEmit   time.Time
	lastPoint  time.Time
	lastVitals time.Time

	flightLoaded bool
	flight       *domain.Flight
	flightSaved  time.Time
	groundSince  time.Time
	returning    bool // the last flying modes were return to home, then landing
	hasTrackPos  bool
	trackLat     float64
	trackLng     float64
	groundLat    *float64
	groundLng    *float64
	groundEll    *float64
	retryFlight  time.Time
}

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{Deps: d, devices: map[string]*devState{}, cache: map[string]cachedInfo{}, logged: map[string]time.Time{}, weak: map[string]bool{}}
}

// warn logs at most once a minute per key, so a database outage does not
// flood the log at 10 Hz.
func (s *Service) warn(key string, err error, msg string) {
	s.mu.Lock()
	now := s.Now()
	if t, ok := s.logged[key]; ok && now.Sub(t) < time.Minute {
		s.mu.Unlock()
		return
	}
	s.logged[key] = now
	s.mu.Unlock()
	s.Log.Warn().Err(err).Str("key", key).Msg(msg)
}

func (s *Service) deviceInfo(ctx context.Context, sn string) (DeviceInfo, error) {
	now := s.Now()
	s.mu.Lock()
	c, ok := s.cache[sn]
	s.mu.Unlock()
	if ok && now.Sub(c.at) < deviceCacheTTL {
		return c.info, nil
	}
	info, err := s.Devices.DeviceInfo(ctx, sn)
	if err != nil {
		return DeviceInfo{}, err
	}
	s.mu.Lock()
	s.cache[sn] = cachedInfo{info: info, at: now}
	s.mu.Unlock()
	return info, nil
}

func (s *Service) state(sn string) *devState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.devices[sn]
	if !ok {
		st = &devState{}
		s.devices[sn] = st
	}
	return st
}

// OnOSD is the mqttbridge sink for thing/product/{sn}/osd.
func (s *Service) OnOSD(ctx context.Context, m mqttbridge.Message) {
	info, err := s.deviceInfo(ctx, m.SN)
	if err != nil {
		s.warn("device:"+m.SN, err, "telemetry.device_lookup")
		return
	}
	if !info.Active {
		return
	}
	osd, err := domain.ParseOSD(m.Data)
	if err != nil {
		s.warn("osd:"+m.SN, err, "telemetry.bad_osd")
		return
	}
	now := m.Received
	if now.IsZero() {
		now = s.Now()
	}
	if w := osd.WirelessLink; w != nil && w.SDRQuality != nil {
		s.mu.Lock()
		s.weak[m.SN] = max(*w.SDRQuality, w.LTEQuality) <= weakLinkMax
		s.mu.Unlock()
	}

	st := s.state(m.SN)
	st.mu.Lock()
	defer st.mu.Unlock()
	wasOnline := st.live.Online
	wasAirborne := st.live.Airborne
	st.info = info
	if st.live.SN == "" {
		st.live = domain.Live{SN: m.SN}
	}
	st.live.Kind = info.Kind
	st.live.GatewaySN = m.Gateway
	st.live.Merge(osd)
	st.live.TS = now
	st.live.Online = true
	st.lastSeen = now

	if info.Kind == domain.KindAircraft {
		s.track(ctx, st, now)
	}

	// 10 % slack so a 5 Hz osd with jitter is not cut to every other message.
	if !wasOnline || wasAirborne != st.live.Airborne || now.Sub(st.lastEmit) >= emitEvery*9/10 {
		st.lastEmit = now
		s.emit(ctx, st.live)
	}
}

func (s *Service) emit(ctx context.Context, l domain.Live) {
	if err := s.Latest.Set(ctx, l, latestTTL); err != nil {
		s.warn("latest", err, "telemetry.redis_write")
	}
	cp := l
	s.Hub.Publish(domain.Event{Type: "live", SN: l.SN, Live: &cp})
}

// track cuts flights and stores track points. st is locked.
func (s *Service) track(ctx context.Context, st *devState, now time.Time) {
	l := &st.live
	if !st.flightLoaded {
		s.loadOpenFlight(ctx, st, now)
	}
	airborne := l.IsAirborne()
	hasPos := l.HasPosition()

	if airborne {
		st.groundSince = time.Time{}
		if m := l.ModeCode; m != nil {
			landing := *m == domain.ModeAutoLanding || *m == domain.ModeForcedLanding
			st.returning = *m == domain.ModeAutoRTH || st.returning && landing
		}
		if st.flight == nil && !now.Before(st.retryFlight) {
			s.startFlight(ctx, st, now)
		}
	} else {
		if hasPos {
			lat, lng := *l.Lat, *l.Lng
			st.groundLat, st.groundLng = &lat, &lng
			if l.Height != nil {
				h := *l.Height
				st.groundEll = &h
			}
		}
		if st.flight != nil {
			if st.groundSince.IsZero() {
				st.groundSince = now
			} else if now.Sub(st.groundSince) >= landedAfter {
				s.landed(ctx, st)
			}
		}
	}

	if airborne && s.Alerts != nil && now.Sub(st.lastVitals) >= pointEvery {
		st.lastVitals = now
		s.mu.Lock()
		weak := s.weak[l.GatewaySN]
		s.mu.Unlock()
		if err := s.Alerts.OnVitals(ctx, l.SN, l.Battery, l.WindSpeed, weak, now); err != nil {
			s.warn("vitals", err, "telemetry.vitals_alert")
		}
	}

	if st.flight != nil && hasPos {
		if st.hasTrackPos {
			if d := domain.DistanceM(st.trackLat, st.trackLng, *l.Lat, *l.Lng); d >= 0.5 && d <= maxStepM {
				st.flight.DistanceM += d
			}
		}
		st.trackLat, st.trackLng, st.hasTrackPos = *l.Lat, *l.Lng, true
		if l.Elevation != nil && (st.flight.MaxElevation == nil || *l.Elevation > *st.flight.MaxElevation) {
			e := *l.Elevation
			st.flight.MaxElevation = &e
		}
		if now.Sub(st.flightSaved) >= flightSaveEach {
			s.saveFlight(ctx, st, now)
		}
	}

	l.Airborne = airborne
	l.FlightID = nil
	if st.flight != nil {
		id := st.flight.ID
		l.FlightID = &id
	}

	if hasPos && now.Sub(st.lastPoint) >= pointEvery {
		st.lastPoint = now
		p := domain.Point{
			AircraftSN: l.SN, TS: now.UTC().Truncate(time.Millisecond), Lat: *l.Lat, Lng: *l.Lng,
			Height: l.Height, Elevation: l.Elevation, HSpeed: l.HSpeed, VSpeed: l.VSpeed,
			Heading: l.Heading, Battery: l.Battery, ModeCode: l.ModeCode, FlightID: l.FlightID,
		}
		if err := s.Tracks.InsertPoint(ctx, p); err != nil {
			s.warn("point", err, "telemetry.point_insert")
		}
		if airborne && s.Alerts != nil {
			if err := s.Alerts.OnFix(ctx, l.SN, *l.Lat, *l.Lng, now); err != nil {
				s.warn("fix", err, "telemetry.zone_check")
			}
		}
	}
}

// loadOpenFlight resumes a flight left open by a restart, or closes it when
// the aircraft has been silent too long since.
func (s *Service) loadOpenFlight(ctx context.Context, st *devState, now time.Time) {
	f, err := s.Tracks.OpenFlight(ctx, st.live.SN)
	if err != nil {
		s.warn("flight", err, "telemetry.flight_load")
		return // try again on the next message
	}
	st.flightLoaded = true
	if f == nil {
		return
	}
	if now.Sub(f.LastActivity) <= lostAfter {
		st.flight = f
		st.flightSaved = now
		return
	}
	end := f.LastActivity
	f.EndedAt = &end
	if err := s.Tracks.UpdateFlight(ctx, *f); err != nil {
		s.warn("flight", err, "telemetry.flight_end")
	}
}

func (s *Service) startFlight(ctx context.Context, st *devState, now time.Time) {
	l := st.live
	f := domain.Flight{WorkspaceID: st.info.WorkspaceID, AircraftSN: l.SN, StartedAt: now}
	if l.GatewaySN != "" && l.GatewaySN != l.SN {
		f.RCSN = l.GatewaySN
	}
	// Takeoff point: the last fix on the ground, else the first one in the air.
	switch {
	case st.groundLat != nil:
		f.TakeoffLat, f.TakeoffLng, f.TakeoffEll = st.groundLat, st.groundLng, st.groundEll
	case l.HasPosition():
		lat, lng := *l.Lat, *l.Lng
		f.TakeoffLat, f.TakeoffLng = &lat, &lng
		if l.Height != nil && l.Elevation != nil {
			e := *l.Height - *l.Elevation
			f.TakeoffEll = &e
		}
	}
	created, err := s.Tracks.CreateFlight(ctx, f)
	if err != nil {
		st.retryFlight = now.Add(10 * time.Second)
		s.warn("flight", err, "telemetry.flight_create")
		return
	}
	st.flight = &created
	st.flightSaved = now
	st.hasTrackPos = false
	s.Log.Info().Str("aircraft_sn", l.SN).Str("flight_id", created.ID).Msg("telemetry.flight_started")
	if s.Alerts != nil {
		if err := s.Alerts.OnTakeoff(ctx, l.SN, now); err != nil {
			s.warn("takeoff", err, "telemetry.takeoff_alert")
		}
	}
}

func (s *Service) saveFlight(ctx context.Context, st *devState, now time.Time) {
	st.flightSaved = now
	if err := s.Tracks.UpdateFlight(ctx, *st.flight); err != nil {
		s.warn("flight", err, "telemetry.flight_update")
	}
}

func (s *Service) endFlight(ctx context.Context, st *devState, at time.Time) {
	f := *st.flight
	if at.Before(f.StartedAt) {
		at = f.StartedAt
	}
	f.EndedAt = &at
	if err := s.Tracks.UpdateFlight(ctx, f); err != nil {
		// Keep it open in memory; the next message or sweep tries again.
		s.warn("flight", err, "telemetry.flight_end")
		return
	}
	s.Log.Info().Str("aircraft_sn", f.AircraftSN).Str("flight_id", f.ID).
		Float64("distance_m", f.DistanceM).Dur("duration", at.Sub(f.StartedAt)).Msg("telemetry.flight_ended")
	st.flight = nil
	st.groundSince = time.Time{}
	st.hasTrackPos = false
	st.live.FlightID = nil
}

// landed ends the flight of an aircraft that has stayed on the ground. st is locked.
func (s *Service) landed(ctx context.Context, st *devState) {
	at := st.groundSince
	s.endFlight(ctx, st, at)
	if st.flight != nil || s.Alerts == nil { // not saved: tried again later
		return
	}
	if err := s.Alerts.OnLanded(ctx, st.live.SN, st.returning, at); err != nil {
		s.warn("landed", err, "telemetry.landed_alert")
	}
}

// Sweep marks silent devices offline, ends the flights of aircraft that went
// silent, and forgets devices not heard from for a long time.
func (s *Service) Sweep(ctx context.Context) {
	now := s.Now()
	s.mu.Lock()
	sns := make([]string, 0, len(s.devices))
	for sn := range s.devices {
		sns = append(sns, sn)
	}
	for sn, c := range s.cache {
		if now.Sub(c.at) > deviceCacheTTL {
			delete(s.cache, sn)
		}
	}
	s.mu.Unlock()

	for _, sn := range sns {
		st := s.state(sn)
		st.mu.Lock()
		silent := now.Sub(st.lastSeen)
		if st.live.Online && silent >= offlineAfter {
			st.live.Online = false
			if err := s.Latest.Set(ctx, st.live, latestTTL); err != nil {
				s.warn("latest", err, "telemetry.redis_write")
			}
			s.Hub.Publish(domain.Event{Type: "offline", SN: sn})
		}
		// shortcut: saved only once silent, so a server restart while a device
		// is online loses its last osd time; save periodically if that matters.
		if !st.lastSeen.Equal(st.savedSeen) && silent >= offlineAfter {
			if err := s.Devices.MarkSeen(ctx, sn, st.lastSeen); err != nil {
				s.warn("seen", err, "telemetry.mark_seen") // retried by the next sweep
			} else {
				st.savedSeen = st.lastSeen
			}
		}
		if st.flight != nil {
			switch {
			case silent >= lostAfter:
				s.endFlight(ctx, st, st.lastSeen)
			case !st.groundSince.IsZero() && now.Sub(st.groundSince) >= landedAfter:
				s.landed(ctx, st)
			}
		}
		forget := st.flight == nil && silent >= forgetAfter
		st.mu.Unlock()
		if forget {
			s.mu.Lock()
			delete(s.devices, sn)
			s.mu.Unlock()
		}
	}
}

// RunSweeper calls Sweep every interval until ctx ends.
func (s *Service) RunSweeper(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep(ctx)
		}
	}
}

// Snapshot returns the latest status of every approved device heard from in
// the last minute, for a WebSocket client that just connected.
func (s *Service) Snapshot(ctx context.Context) ([]domain.Live, error) {
	ls, err := s.Latest.Snapshot(ctx, s.Now().Add(-latestTTL))
	if err != nil {
		return nil, err
	}
	out := ls[:0]
	for _, l := range ls {
		info, err := s.deviceInfo(ctx, l.SN)
		if err != nil {
			return nil, err
		}
		if info.Active {
			out = append(out, l)
		}
	}
	return out, nil
}

// Current returns a device's live status and its takeoff point as [lat, lng]
// (where it stands, when on the ground), nil when unknown. The control module
// checks targets against it.
func (s *Service) Current(sn string) (domain.Live, *[2]float64) {
	s.mu.Lock()
	st, ok := s.devices[sn]
	s.mu.Unlock()
	if !ok {
		return domain.Live{}, nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	l := st.live
	switch f := st.flight; {
	case !l.Airborne && l.HasPosition():
		return l, &[2]float64{*l.Lat, *l.Lng}
	case l.Airborne && f != nil && f.TakeoffLat != nil && f.TakeoffLng != nil:
		return l, &[2]float64{*f.TakeoffLat, *f.TakeoffLng}
	}
	return l, nil
}
