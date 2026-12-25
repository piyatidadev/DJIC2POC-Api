package main

import (
	"context"
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	fleetdomain "gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	fleetusecase "gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/mqttbridge"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/mqttx"
	teledomain "gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
	telehandler "gitlab.com/djic2poc/djic2poc-api/internal/telemetry/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/hub"
	telerepo "gitlab.com/djic2poc/djic2poc-api/internal/telemetry/repository"
	teleusecase "gitlab.com/djic2poc/djic2poc-api/internal/telemetry/usecase"
)

// telemetryModule is the live status pipeline: mqttbridge → telemetry
// usecase → Redis/Postgres and the WebSocket hub.
type telemetryModule struct {
	svc     *teleusecase.Service
	history *telerepo.History
	hub     *hub.Hub
	tickets *telerepo.Tickets
	log     zerolog.Logger
}

// startTelemetry wires the module. Without a broker (MQTT_URL empty) the
// WebSocket still works but nothing arrives on it. sinks are the other
// modules that listen on the same bridge.
func startTelemetry(ctx context.Context, log zerolog.Logger, pool *pgxpool.Pool, rdb *redis.Client,
	mq *mqttx.Client, fleet *fleetusecase.Service, workspaceID string, alerts teleusecase.Alerts, sinks map[mqttbridge.Kind]mqttbridge.Sink,
) (*telemetryModule, error) {
	h := hub.New(256)
	svc := teleusecase.New(teleusecase.Deps{
		Devices: fleetDevices{fleet},
		Latest:  telerepo.NewLatest(rdb),
		Tracks:  telerepo.NewTracks(pool),
		Hub:     h,
		Alerts:  alerts,
		Log:     log,
	})
	if mq != nil {
		br := mqttbridge.New(mq, log, mqttbridge.Options{})
		br.Handle(mqttbridge.KindOSD, svc.OnOSD)
		for k, s := range sinks {
			br.Handle(k, s)
		}
		if err := br.Start(ctx); err != nil {
			return nil, err
		}
	}
	go svc.RunSweeper(ctx, 5*time.Second)
	return &telemetryModule{
		svc: svc, history: telerepo.NewHistory(pool, workspaceID), hub: h,
		tickets: telerepo.NewTickets(rdb, 30*time.Second), log: log,
	}, nil
}

func (m *telemetryModule) Register(api fiber.Router, iss *token.Issuer, check token.RevocationCheck) {
	telehandler.New(m.svc, m.history, m.hub, m.tickets, iss, check, m.log).Register(api)
}

// fleetDevices answers telemetry's "is this SN approved?" from the fleet
// module (doc: ActiveDevice before using a device's data).
type fleetDevices struct{ svc *fleetusecase.Service }

func (f fleetDevices) MarkSeen(ctx context.Context, sn string, at time.Time) error {
	return f.svc.MarkSeen(ctx, sn, at)
}

// Device is what the events module asks.
func (f fleetDevices) Device(ctx context.Context, sn string) (fleetdomain.Device, error) {
	d, err := f.svc.GetDevice(ctx, sn)
	return d.Device, err
}

func (f fleetDevices) DeviceInfo(ctx context.Context, sn string) (teleusecase.DeviceInfo, error) {
	d, err := f.svc.GetDevice(ctx, sn)
	if errors.Is(err, fleetdomain.ErrDeviceNotFound) {
		return teleusecase.DeviceInfo{}, nil
	}
	if err != nil {
		return teleusecase.DeviceInfo{}, err
	}
	return teleusecase.DeviceInfo{
		Active:      d.Status == fleetdomain.StatusActive,
		Kind:        teledomain.Kind(d.Kind),
		WorkspaceID: d.WorkspaceID,
	}, nil
}
