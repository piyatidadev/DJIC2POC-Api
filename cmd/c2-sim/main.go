// Command c2-sim plays a DJI Pilot 2 remote controller with its aircraft, so
// the whole chain (bind → MQTT → update_topo → osd → live map) can be tested
// without hardware (doc: c2-sim จำลองรีโมต).
//
// It does what the H5 page and Pilot 2 do:
//  1. POST /pilot-api/v1/bind with a 6-digit code and the SNs
//  2. connects to Mosquitto with the MQTT login from the answer
//  3. publishes update_topo on sys/product/{rc}/status and waits for status_reply
//  4. flies a loop again and again: ground → takeoff → circle → RTH → landing,
//     publishing osd for the aircraft (and the controller) on thing/product/{sn}/osd,
//     an HMS alarm at takeoff and return_home_info on the way back
//  5. answers live_start_push / live_stop_push by sending a test picture with
//     FFmpeg to the RTMP address it was given (-ffmpeg)
//  6. plays the pilot for click-to-fly: accepts the request (-pilot,
//     -revoke-after), opens the DRC link and flies to the points it is given
//
// Quick start against the dev stack (creates its own auto-approve code):
//
//	go run ./cmd/c2-sim -api http://localhost -mqtt tcp://localhost:1883 -admin admin:admindev1234
//
// With a code made on the Fleet screen instead (an admin approves the devices):
//
//	go run ./cmd/c2-sim -api http://localhost -mqtt tcp://localhost:1883 -code 123456
//
// The login is saved in -state, so later runs need neither -code nor -admin
// until the 24 h token is replaced by a new bind.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	var o options
	flag.StringVar(&o.API, "api", "http://localhost", "C2 base URL (web origin, which routes /api and /pilot-api)")
	flag.StringVar(&o.MQTT, "mqtt", "", "broker URL, e.g. tcp://localhost:1883 (default: mqtt.host from bind)")
	flag.StringVar(&o.Code, "code", "", "6-digit pairing code from the Fleet screen")
	flag.StringVar(&o.Admin, "admin", "", "user:password of an admin; c2-sim then creates an auto-approve code itself")
	flag.StringVar(&o.State, "state", "c2-sim.json", "file that keeps the SNs and logins between runs")
	flag.IntVar(&o.Count, "count", 1, "number of controller+aircraft pairs (more than 1 needs -admin)")
	flag.StringVar(&o.RCSN, "rc-sn", "", "controller SN (default: random, kept in -state)")
	flag.StringVar(&o.AircraftSN, "aircraft-sn", "", "aircraft SN (default: random, kept in -state)")
	flag.StringVar(&o.Model, "model", "0-99-1", "aircraft domain-type-sub_type (0-99-1 Matrice 4T, 0-91-0 Matrice 3D, 0-77-0 Mavic 3E)")
	flag.StringVar(&o.RCModel, "rc-model", "2-174-0", "controller domain-type-sub_type (2-174-0 RC Plus 2)")
	flag.Float64Var(&o.Lat, "lat", 13.7563, "home latitude")
	flag.Float64Var(&o.Lng, "lng", 100.5018, "home longitude")
	flag.Float64Var(&o.Radius, "radius", 250, "circle radius (m)")
	flag.Float64Var(&o.Alt, "alt", 60, "cruise height above takeoff (m)")
	flag.Float64Var(&o.Speed, "speed", 10, "cruise speed (m/s)")
	flag.Float64Var(&o.Hz, "hz", 2, "aircraft osd messages per second")
	flag.DurationVar(&o.Ground, "ground", 40*time.Second, "time on the ground between flights (≥30 s closes the flight)")
	flag.IntVar(&o.Loops, "loops", 0, "flights per pair, 0 = until stopped")
	flag.StringVar(&o.FFmpeg, "ffmpeg", "ffmpeg", "FFmpeg command that sends the live test picture, e.g. \"docker exec -i dji-c2-srs-1 ./objs/ffmpeg/bin/ffmpeg\"")
	flag.StringVar(&o.Pilot, "pilot", "accept", "answer to a control request: accept, deny or ignore")
	flag.DurationVar(&o.RevokeAfter, "revoke-after", 0, "take control back this long after accepting, 0 = never")
	flag.BoolVar(&o.Debug, "v", false, "log every message")
	flag.Parse()

	lvl := slog.LevelInfo
	if o.Debug {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	if err := run(o, log); err != nil {
		log.Error(err.Error())
		os.Exit(1)
	}
}

type options struct {
	API, MQTT, Code, Admin, State string
	Count                         int
	RCSN, AircraftSN              string
	Model, RCModel                string
	Lat, Lng, Radius, Alt, Speed  float64
	Hz                            float64
	Ground                        time.Duration
	Loops                         int
	FFmpeg                        string
	Pilot                         string
	RevokeAfter                   time.Duration
	Debug                         bool
}

func run(o options, log *slog.Logger) error {
	if o.Count < 1 {
		return fmt.Errorf("-count must be ≥ 1")
	}
	if o.Count > 1 && o.Admin == "" {
		return fmt.Errorf("-count > 1 needs -admin (one code per controller)")
	}
	if o.Count > 1 && (o.RCSN != "" || o.AircraftSN != "") {
		return fmt.Errorf("-rc-sn/-aircraft-sn only work with -count 1")
	}
	if o.Hz <= 0 || o.Hz > 10 {
		return fmt.Errorf("-hz must be in (0, 10]")
	}
	if o.Pilot != "accept" && o.Pilot != "deny" && o.Pilot != "ignore" {
		return fmt.Errorf("-pilot must be accept, deny or ignore")
	}
	o.API = strings.TrimRight(o.API, "/")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := loadState(o.State)
	if err != nil {
		return err
	}
	api := newClient(o.API)
	if o.Admin != "" {
		user, pass, ok := strings.Cut(o.Admin, ":")
		if !ok {
			return fmt.Errorf("-admin must be user:password")
		}
		if err := api.login(ctx, user, pass); err != nil {
			return err
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, o.Count)
	for i := range o.Count {
		pair := st.pair(i, o)
		wg.Add(1)
		go func() {
			defer wg.Done()
			l := log.With("pair", i+1, "rc", pair.RCSN, "aircraft", pair.AircraftSN)
			if err := runPair(ctx, o, i, pair, st, api, l); err != nil && ctx.Err() == nil {
				errs <- fmt.Errorf("pair %d: %w", i+1, err)
				stop()
			}
		}()
	}
	wg.Wait()
	close(errs)
	return <-errs
}

// runPair binds (if needed), connects and flies one controller+aircraft.
func runPair(ctx context.Context, o options, idx int, p *pairState, st *state, api *client, log *slog.Logger) error {
	needBind := p.Token == "" || o.Code != "" || p.MQTTPassword == "" || time.Now().After(p.ExpiresAt)
	if needBind {
		code := o.Code
		if api.access != "" {
			c, err := api.createCode(ctx)
			if err != nil {
				return err
			}
			code = c
			log.Info("created auto-approve pairing code")
		}
		if code == "" {
			return fmt.Errorf("no saved login: pass -code (Fleet screen) or -admin user:password")
		}
		res, err := api.bind(ctx, code, p.RCSN, p.AircraftSN)
		if err != nil {
			return err
		}
		p.Token, p.ExpiresAt = res.Token, res.ExpiresAt
		p.MQTTHost, p.MQTTUsername, p.MQTTPassword = res.MQTT.Host, res.MQTT.Username, res.MQTT.Password
		if err := st.save(); err != nil {
			return err
		}
		log.Info("bound", "status", res.Device.Status, "mqtt", res.MQTT.Host)
	}
	broker := o.MQTT
	if broker == "" {
		broker = p.MQTTHost
	}

	g, err := connectGateway(ctx, broker, p, o, log)
	if err != nil {
		return err
	}
	defer g.close()
	if err := g.sendTopo(ctx, true); err != nil {
		return err
	}
	if err := g.sendLiveCapacity(ctx); err != nil {
		log.Warn("publish live_capacity", "err", err)
	}
	g.pilot.state(ctx, map[string]any{"cloud_control_auth": []string{}}) // a restart loses the right
	if api.access != "" {
		// An auto-approve code activates both devices; this only matters
		// when the controller was bound before with a normal code.
		for _, sn := range []string{p.RCSN, p.AircraftSN} {
			if err := api.approveIfPending(ctx, sn); err != nil {
				log.Warn("approve failed", "sn", sn, "err", err)
			}
		}
	}

	// Spread the pairs around the home point so they do not overlap.
	home := offset(o.Lat, o.Lng, float64(idx)*(2*o.Radius+150), 0)
	f := newFlight(o, home, idx)
	tick := time.NewTicker(time.Duration(float64(time.Second) / o.Hz))
	defer tick.Stop()
	rcEvery := max(1, int(o.Hz))
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			// Aircraft off: Pilot 2 sends update_topo without sub devices.
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = g.sendTopo(sctx, false)
			cancel()
			return nil
		case do := <-g.pilot.do:
			do(f)
			n-- // not a tick
			continue
		case <-tick.C:
		}
		f.step(1 / o.Hz)
		if err := g.publishOSD(ctx, p.AircraftSN, f.aircraftOSD()); err != nil {
			log.Warn("publish osd", "err", err)
		}
		if n%rcEvery == 0 {
			g.pilot.checkHeartbeat(ctx)
			if method, data := f.progress(); method != "" {
				if err := g.publishEvent(ctx, method, data); err != nil {
					log.Warn("publish progress", "err", err)
				}
			}
			if err := g.publishOSD(ctx, p.RCSN, f.rcOSD()); err != nil {
				log.Warn("publish rc osd", "err", err)
			}
		}
		if f.phaseChanged {
			log.Info("phase", "phase", f.phase.String(), "flight", f.flights)
			if err := g.phaseEvents(ctx, f.phase); err != nil {
				log.Warn("publish event", "err", err)
			}
			if f.phase == phaseGround && o.Loops > 0 && f.flights >= o.Loops {
				return nil
			}
		}
	}
}
