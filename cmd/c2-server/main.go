// Command c2-server is the DJI C2 POC backend: config → modules → HTTP.
// Modules: auth, audit, fleet (with MQTT), telemetry, events, live, media, geo, control.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // MEDIA_LOCAL_TZ in the distroless image, which has no zoneinfo

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/gofiber/fiber/v2/middleware/requestid"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	audithandler "gitlab.com/djic2poc/djic2poc-api/internal/audit/handler"
	authhandler "gitlab.com/djic2poc/djic2poc-api/internal/auth/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/password"
	authrepo "gitlab.com/djic2poc/djic2poc-api/internal/auth/repository"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/control"
	controlhandler "gitlab.com/djic2poc/djic2poc-api/internal/control/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/events"
	eventshandler "gitlab.com/djic2poc/djic2poc-api/internal/events/handler"
	fleethandler "gitlab.com/djic2poc/djic2poc-api/internal/fleet/handler"
	fleetrepo "gitlab.com/djic2poc/djic2poc-api/internal/fleet/repository"
	fleetusecase "gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/geo"
	geohandler "gitlab.com/djic2poc/djic2poc-api/internal/geo/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/live"
	livehandler "gitlab.com/djic2poc/djic2poc-api/internal/live/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/config"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/logger"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/mqttx"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/redisx"
	teledomain "gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

var version = "dev" // set with -ldflags "-X main.version=<commit>"

func main() {
	cfg, err := config.Load()
	log := logger.New(cfg.LogLevel, cfg.IsDev())
	if err != nil {
		log.Fatal().Err(err).Msg("config")
	}
	if err := run(cfg, log); err != nil {
		log.Fatal().Err(err).Msg("c2-server stopped")
	}
}

func run(cfg config.Config, log zerolog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.PGDSN)
	if err != nil {
		return err
	}
	defer pool.Close()
	if cfg.MigrateOnStart {
		v, err := db.Migrate(pool)
		if err != nil {
			return err
		}
		log.Info().Uint("version", v).Msg("migrations applied")
	}

	rdb, err := redisx.Open(ctx, cfg.RedisURL)
	if err != nil {
		return err
	}
	defer rdb.Close()

	// ---- modules ----
	auditRec := audit.NewPGRecorder(pool)
	issuer := token.NewIssuer(cfg.JWTKey, cfg.AccessTTL, nil)
	tokens := authrepo.NewTokens(pool)
	authSvc, err := usecase.New(usecase.Deps{
		Users:      authrepo.NewUsers(pool),
		Tokens:     tokens,
		Limiter:    authrepo.NewLoginLimiter(rdb, cfg.LoginMaxFail, cfg.LoginLockout),
		IPLimiter:  authrepo.NewIPLoginLimiter(rdb, cfg.LoginIPMaxFail, cfg.LoginIPWindow),
		Cutoffs:    authrepo.NewSessionCutoffs(rdb, cfg.AccessTTL),
		Audit:      auditRec,
		Hasher:     password.NewBounded(password.Hasher{P: password.Default}, cfg.LoginHashConcurrency, 5*time.Second),
		Issuer:     issuer,
		RefreshTTL: cfg.RefreshTTL,
		Log:        log,
	})
	if err != nil {
		return err
	}
	// Every RequireAuth (any module) now also rejects tokens of users whose
	// sessions were ended: disabled, role or password changed.
	issuer.SetRevocationCheck(authSvc.CheckSession)
	created, err := authSvc.EnsureBootstrapAdmin(ctx, cfg.BootstrapAdminUser, cfg.BootstrapAdminPassword)
	if err != nil {
		return err
	}
	if created {
		log.Warn().Str("username", cfg.BootstrapAdminUser).Msg("created first admin user; change its password after login")
	}
	fleetSvc, mq, drc, err := startFleet(ctx, cfg, log, pool, rdb, auditRec)
	if err != nil {
		return err
	}
	if mq != nil {
		defer mq.Close()
	}
	go fleetCleanupLoop(ctx, log, fleetSvc)
	alerts := events.NewStore(pool, cfg.WorkspaceID)
	zones := geo.NewStore(pool, cfg.WorkspaceID)
	eventSvc := events.New(fleetDevices{fleetSvc}, zones, alerts, log)
	liveDeps := live.Deps{
		Rows: live.NewStore(pool, cfg.WorkspaceID), Capacities: live.NewRedisCapacities(rdb),
		Devices: fleetDevices{fleetSvc}, RTMPURL: cfg.RTMPPublicURL, Key: cfg.JWTKey, Alerts: eventSvc, Log: log,
	}
	if mq != nil { // a nil *Client in the interface would not compare equal to nil
		liveDeps.MQTT = mq
	}
	liveSvc := live.New(liveDeps)
	tele := startTelemetry(ctx, log, pool, rdb, fleetSvc, cfg.WorkspaceID, eventSvc)
	controlRows := control.NewStore(pool, cfg.WorkspaceID)
	controlDeps := control.Deps{
		Rows: controlRows, Devices: fleetDevices{fleetSvc}, DRC: drc, BrokerURL: cfg.MQTTPublicURL,
		Telemetry: tele.svc, Zones: zones, Cameras: liveSvc, Audit: auditRec,
		Publish: func(s control.Session) {
			tele.hub.Publish(teledomain.Event{Type: "control", SN: s.AircraftSN, Control: s})
		},
		TakeoffEnabled: cfg.ControlTakeoff, Log: log,
	}
	if mq != nil {
		controlDeps.MQTT = mq
	}
	controlSvc := control.New(controlDeps)
	if err := controlRows.ExpireSent(ctx); err != nil {
		return err
	}
	if err := controlSvc.Resume(ctx); err != nil {
		return err
	}
	go controlSvc.Run(ctx)
	if mq != nil {
		if err := tele.listen(ctx, mq, map[mqttbridge.Kind][]mqttbridge.Sink{
			mqttbridge.KindEvents:        {eventSvc.OnEvent, controlSvc.OnEvent},
			mqttbridge.KindState:         {liveSvc.OnState, controlSvc.OnState},
			mqttbridge.KindServicesReply: {liveSvc.OnReply, controlSvc.OnReply},
			mqttbridge.KindDRCUp:         {controlSvc.OnDRC},
		}); err != nil {
			return err
		}
	}
	mediaSvc, err := startMedia(ctx, cfg, log, pool, fleetSvc)
	if err != nil {
		return err
	}

	maintainPartitions(ctx, log, pool, cfg.TelemetryKeepDays)
	go cleanupLoop(ctx, log, pool, tokens, cfg.TelemetryKeepDays)

	// ---- HTTP ----
	app := fiber.New(fiber.Config{
		AppName:                 "c2-server " + version,
		ErrorHandler:            httpx.ErrorHandler(log),
		BodyLimit:               1 << 20,
		ReadTimeout:             15 * time.Second,
		WriteTimeout:            30 * time.Second,
		IdleTimeout:             120 * time.Second,
		ProxyHeader:             fiber.HeaderXForwardedFor,
		EnableTrustedProxyCheck: true,
		TrustedProxies:          cfg.TrustedProxies,
		EnableIPValidation:      true,
		DisableStartupMessage:   true,
	})
	app.Use(recover.New())
	app.Use(requestid.New())
	app.Use(accessLog(log))

	app.Get("/healthz", func(c *fiber.Ctx) error { return c.SendString("ok") })
	app.Get("/readyz", readyz(pool, rdb))

	api := app.Group("/api/v1")
	authhandler.New(authSvc, issuer, cfg.CookieSecure).Register(api)
	audithandler.New(auditRec, issuer).Register(api)
	registerSettings(api, issuer, cfg)
	eventshandler.New(alerts, auditRec, issuer, log).Register(api)
	geohandler.New(zones, auditRec, issuer, log).Register(api)
	if _, err := os.Stat(cfg.MapFile); err != nil {
		log.Warn().Str("file", cfg.MapFile).Msg("no offline map (MAP_FILE): browsers use OpenStreetMap, which needs internet")
	}
	api.Get("/map/basemap.pmtiles", geohandler.Basemap(cfg.MapFile))
	liveHTTP := livehandler.New(liveSvc, auditRec, issuer, log)
	liveHTTP.Register(api)
	liveHTTP.RegisterHook(app)
	fleetHTTP := fleethandler.New(fleetSvc, issuer)
	fleetHTTP.Register(api)
	// Pilot 2 paths follow the DJI documentation, outside /api/v1.
	fleetHTTP.SetPlatform(fleethandler.Platform{
		AppID: cfg.DJIAppID, AppKey: cfg.DJIAppKey, License: cfg.DJIAppLicense,
		PlatformName: cfg.PlatformName, WorkspaceName: cfg.WorkspaceName,
	})
	fleetHTTP.RegisterPilot(app.Group("/pilot-api/v1"))
	tele.Register(api, issuer, authSvc.CheckSession, func() any { return controlSvc.Sessions() })
	controlhandler.New(controlSvc, issuer).Register(api)
	// Pilot 2 media paths (/storage/api/v1, /media/api/v1) follow the DJI documentation too.
	registerMedia(app, api, mediaSvc, issuer, fleetSvc)

	errCh := make(chan error, 1)
	go func() {
		log.Info().Str("addr", cfg.HTTPAddr).Str("version", version).Msg("http listening")
		errCh <- app.Listen(cfg.HTTPAddr)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info().Msg("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return app.ShutdownWithContext(sctx)
}

// startFleet connects to Mosquitto (when MQTT_URL is set), makes sure the
// dynamic security roles exist, and starts the update_topo listener.
func startFleet(ctx context.Context, cfg config.Config, log zerolog.Logger, pool *pgxpool.Pool,
	rdb *redis.Client, rec audit.Recorder,
) (*fleetusecase.Service, *mqttx.Client, control.DRCUsers, error) {
	var users interface {
		fleetusecase.MQTTUsers
		control.DRCUsers
	} = fleetrepo.NoBroker{}
	var mq *mqttx.Client
	if cfg.MQTTURL == "" {
		log.Warn().Msg("MQTT_URL not set: remote controllers cannot be bound")
	} else {
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var err error
		mq, err = mqttx.Connect(cctx, mqttx.Options{
			URL: cfg.MQTTURL, Username: cfg.MQTTUsername, Password: cfg.MQTTPassword,
			ClientID: "c2-server-" + uuid.NewString()[:8],
		}, log)
		if err != nil {
			return nil, nil, nil, err
		}
		ds, err := fleetrepo.NewDynSec(cctx, mq)
		granted, connects := false, mq.Connects()
		if err == nil {
			granted, err = ds.EnsureSetup(cctx, cfg.MQTTUsername)
		}
		if err == nil && granted {
			// First start on this broker: Mosquitto drops our connection
			// after the role change; wait until it is back.
			log.Info().Msg("mqtt: c2-backend role granted, waiting for reconnect")
			err = mq.WaitReconnect(cctx, connects)
		}
		if err != nil {
			mq.Close()
			return nil, nil, nil, fmt.Errorf("mqtt dynamic security setup: %w", err)
		}
		users = ds
	}
	svc := fleetusecase.New(fleetusecase.Deps{
		Store:       fleetrepo.NewStore(pool),
		MQTT:        users,
		Limiter:     authrepo.NewLoginLimiter(rdb, cfg.BindMaxFail, cfg.BindLockout),
		Audit:       rec,
		Log:         log,
		WorkspaceID: cfg.WorkspaceID,
		APIHost:     cfg.PublicURL,
		MQTTHost:    cfg.MQTTPublicURL,
		CodeTTL:     cfg.EnrollmentTTL,
		PilotTTL:    cfg.PilotTokenTTL,
	})
	if mq != nil {
		if err := fleethandler.NewTopoListener(svc, mq, log).Start(ctx); err != nil {
			mq.Close()
			return nil, nil, nil, err
		}
	}
	return svc, mq, users, nil
}

// fleetCleanupLoop deletes pairing codes and Pilot sessions older than 90
// days, daily.
func fleetCleanupLoop(ctx context.Context, log zerolog.Logger, svc *fleetusecase.Service) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := svc.Cleanup(ctx); err != nil {
				log.Warn().Err(err).Msg("fleet cleanup")
			} else if n > 0 {
				log.Info().Int64("deleted", n).Msg("fleet cleanup")
			}
		}
	}
}

func readyz(pool *pgxpool.Pool, rdb *redis.Client) fiber.Handler {
	return func(c *fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.UserContext(), 2*time.Second)
		defer cancel()
		if err := pool.Ping(ctx); err != nil {
			return c.Status(fiber.StatusServiceUnavailable).SendString("postgres: down")
		}
		if err := rdb.Ping(ctx).Err(); err != nil {
			return c.Status(fiber.StatusServiceUnavailable).SendString("redis: down")
		}
		return c.SendString("ready")
	}
}

func accessLog(log zerolog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		start := time.Now()
		err := c.Next()
		if err != nil {
			// Render the error now so the logged status is the real one.
			if herr := c.App().ErrorHandler(c, err); herr != nil {
				return herr
			}
		}
		status := c.Response().StatusCode()
		if c.Path() == "/healthz" || c.Path() == "/readyz" {
			return nil
		}
		log.Info().
			Str("rid", c.GetRespHeader(fiber.HeaderXRequestID)).
			Str("method", c.Method()).Str("path", c.Path()).
			Int("status", status).Dur("took", time.Since(start)).
			Str("ip", c.IP()).Msg("http")
		return nil
	}
}

// cleanupLoop runs hourly housekeeping: expired refresh tokens and telemetry
// partitions.
func cleanupLoop(ctx context.Context, log zerolog.Logger, pool *pgxpool.Pool, tokens *authrepo.Tokens, keepDays int) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := tokens.DeleteExpired(ctx, time.Now().Add(-24*time.Hour))
			if err != nil {
				log.Warn().Err(err).Msg("refresh token cleanup")
			} else if n > 0 {
				log.Info().Int64("deleted", n).Msg("refresh token cleanup")
			}
			maintainPartitions(ctx, log, pool, keepDays)
		}
	}
}

// maintainPartitions keeps daily telemetry partitions ready. A failure is
// logged, not fatal: rows still land in the default partition.
func maintainPartitions(ctx context.Context, log zerolog.Logger, pool *pgxpool.Pool, keepDays int) {
	created, dropped, err := db.MaintainTelemetryPartitions(ctx, pool, keepDays)
	if err != nil {
		log.Error().Err(err).Msg("telemetry partition maintenance")
		return
	}
	if created > 0 || dropped > 0 {
		log.Info().Int("created", created).Int("dropped", dropped).Msg("telemetry partitions")
	}
}
