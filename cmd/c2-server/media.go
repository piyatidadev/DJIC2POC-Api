package main

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	fleethandler "gitlab.com/djic2poc/djic2poc-api/internal/fleet/handler"
	fleetusecase "gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
	mediahandler "gitlab.com/djic2poc/djic2poc-api/internal/media/handler"
	mediarepo "gitlab.com/djic2poc/djic2poc-api/internal/media/repository"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/thumb"
	mediausecase "gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/config"
)

// startMedia builds the media module (photos page + Pilot 2 uploads) and
// starts its thumbnail worker and daily retention cleanup.
func startMedia(ctx context.Context, cfg config.Config, log zerolog.Logger, pool *pgxpool.Pool,
	fleetSvc *fleetusecase.Service,
) (*mediausecase.Service, error) {
	var objects mediausecase.Objects = mediarepo.NoStorage{}
	if cfg.MinIOURL == "" {
		log.Warn().Msg("MINIO_URL not set: Pilot 2 cannot upload photos")
	} else {
		m, err := mediarepo.NewMinIO(mediarepo.MinIOConfig{
			Endpoint: cfg.MinIOURL, PublicEndpoint: cfg.MinIOPublicURL, Region: cfg.MinIORegion,
			AccessKey: cfg.MinIOAccessKey, SecretKey: cfg.MinIOSecretKey,
			MediaBucket: cfg.MediaBucket, ThumbBucket: cfg.ThumbBucket,
		})
		if err != nil {
			return nil, err
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = m.EnsureBuckets(cctx)
		cancel()
		if err != nil {
			// Not fatal: the rest of the system works without photos.
			log.Error().Err(err).Msg("minio: buckets not ready; uploads will fail until it is reachable")
		}
		objects = m
	}
	svc := mediausecase.New(mediausecase.Deps{
		Store:       mediarepo.NewStore(pool),
		Objects:     objects,
		Devices:     fleetSvc,
		Thumb:       thumb.Make,
		Log:         log,
		WorkspaceID: cfg.WorkspaceID,
		STSTTL:      cfg.MediaSTSTTL,
		URLTTL:      cfg.MediaURLTTL,
		KeepDays:    cfg.MediaKeepDays,
		LocalTZ:     cfg.MediaLocalTZ,
	})
	if cfg.MinIOURL != "" {
		go svc.RunThumbs(ctx)
		go mediaCleanupLoop(ctx, log, svc)
	}
	return svc, nil
}

// registerMedia mounts the photos page API and the Pilot 2 media routes.
func registerMedia(app *fiber.App, api fiber.Router, svc *mediausecase.Service, iss *token.Issuer,
	fleetSvc *fleetusecase.Service,
) {
	h := mediahandler.New(svc, iss)
	h.Register(api)
	h.RegisterPilot(app, mediahandler.PilotAuth{Require: fleethandler.RequirePilot(fleetSvc), Get: fleethandler.Pilot})
}

// mediaCleanupLoop deletes photos older than MEDIA_KEEP_DAYS, daily.
func mediaCleanupLoop(ctx context.Context, log zerolog.Logger, svc *mediausecase.Service) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := svc.Cleanup(ctx); err != nil {
				log.Warn().Err(err).Msg("media cleanup")
			} else if n > 0 {
				log.Info().Int("deleted", n).Msg("media cleanup")
			}
		}
	}
}
