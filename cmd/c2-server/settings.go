package main

import (
	"github.com/gofiber/fiber/v2"

	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/control"
	"gitlab.com/djic2poc/djic2poc-api/internal/live"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/config"
	teleusecase "gitlab.com/djic2poc/djic2poc-api/internal/telemetry/usecase"
)

// registerSettings mounts GET /settings (admin): what the server runs with,
// read-only. Of the secrets it only tells whether they are set.
func registerSettings(api fiber.Router, iss *token.Issuer, cfg config.Config) {
	// An address is only shown when the service behind it is on.
	mqtt, s3 := "", ""
	if cfg.MQTTURL != "" {
		mqtt = cfg.MQTTPublicURL
	}
	if cfg.MinIOURL != "" {
		s3 = cfg.MinIOPublicURL
	}
	settings := fiber.Map{
		"dji": fiber.Map{
			"app_id":         cfg.DJIAppID,
			"app_key_set":    cfg.DJIAppKey != "",
			"license_set":    cfg.DJIAppLicense != "",
			"platform_name":  cfg.PlatformName,
			"workspace_name": cfg.WorkspaceName,
			"workspace_id":   cfg.WorkspaceID,
		},
		"endpoints": fiber.Map{
			"pilot": cfg.PublicURL + "/pilot",
			"mqtt":  mqtt,
			"s3":    s3,
			"rtmp":  cfg.RTMPPublicURL,
		},
		"limits": fiber.Map{
			"flight":                control.FlightLimits(),
			"takeoff_enabled":       cfg.ControlTakeoff,
			"live_quality_default":  live.QualityDefault,
			"offline_after_seconds": int(teleusecase.OfflineAfter.Seconds()),
		},
	}
	api.Get("/settings", middleware.RequireAuth(iss), middleware.RequireRole(authdomain.RoleAdmin),
		func(c *fiber.Ctx) error { return c.JSON(settings) })
}
