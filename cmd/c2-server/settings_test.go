package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/config"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

func TestSettings(t *testing.T) {
	iss := token.NewIssuer([]byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, nil)
	app := fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	registerSettings(app.Group("/api/v1"), iss, config.Config{
		PublicURL: "https://c2.test", MQTTPublicURL: "ssl://c2.test:8883", // MQTTURL empty: broker off
		DJIAppID: "12345", DJIAppKey: "SECRET-key", MQTTPassword: "SECRET-mqtt", MinIOSecretKey: "SECRET-minio",
		JWTKey: []byte("SECRET-jwt"),
	})
	var body string
	for role, want := range map[domain.Role]int{"": 401, domain.RoleViewer: 403, domain.RoleOperator: 403, domain.RoleAdmin: 200} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil)
		if role != "" {
			tok, _, err := iss.Issue(domain.User{ID: "u1", Username: "someone", Role: role})
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Errorf("role %q: %d, want %d: %s", role, res.StatusCode, want, b)
		}
		if role == domain.RoleAdmin {
			body = string(b)
		}
	}
	if strings.Contains(body, "SECRET") {
		t.Errorf("secret in the answer: %s", body)
	}
	for _, want := range []string{
		`"app_id":"12345"`, `"app_key_set":true`, `"license_set":false`, `"pilot":"https://c2.test/pilot"`,
		`"mqtt":""`, `"height_max_m":120`, `"offline_after_seconds":30`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s in %s", want, body)
		}
	}
}
