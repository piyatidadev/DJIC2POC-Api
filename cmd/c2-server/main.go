// Command c2-server is the DJI C2 POC backend: config → modules → HTTP.
// MQTT and the other modules are added in later sprints.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/gofiber/fiber/v2/middleware/requestid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	authhandler "gitlab.com/djic2poc/djic2poc-api/internal/auth/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/password"
	authrepo "gitlab.com/djic2poc/djic2poc-api/internal/auth/repository"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/config"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/logger"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/redisx"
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
		Audit:      auditRec,
		Hasher:     password.Hasher{P: password.Default},
		Issuer:     issuer,
		RefreshTTL: cfg.RefreshTTL,
		Log:        log,
	})
	if err != nil {
		return err
	}
	created, err := authSvc.EnsureBootstrapAdmin(ctx, cfg.BootstrapAdminUser, cfg.BootstrapAdminPassword)
	if err != nil {
		return err
	}
	if created {
		log.Warn().Str("username", cfg.BootstrapAdminUser).Msg("created first admin user; change its password after login")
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
