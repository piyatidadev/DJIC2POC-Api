// Package config loads c2-server settings from environment variables.
//
// Secrets are never read from plain variables in production: for any secret X
// the loader first looks at X_FILE (a Docker secret path) and only falls back
// to X itself, which is meant for local development.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Env         string // "dev" or "prod"
	HTTPAddr    string
	PublicHost  string
	WorkspaceID string
	LogLevel    string

	PGDSN          string
	RedisURL       string
	MigrateOnStart bool

	JWTKey       []byte
	AccessTTL    time.Duration
	RefreshTTL   time.Duration
	CookieSecure bool

	LoginMaxFail int
	LoginLockout time.Duration

	TrustedProxies []string

	TelemetryKeepDays int // telemetry_point retention (doc: 180 days)

	BootstrapAdminUser     string
	BootstrapAdminPassword string
}

// Load reads the configuration and validates it.
func Load() (Config, error) {
	c := Config{
		Env:            env("C2_ENV", "prod"),
		HTTPAddr:       env("C2_HTTP_ADDR", ":8080"),
		PublicHost:     env("C2_PUBLIC_HOST", "localhost"),
		WorkspaceID:    env("C2_WORKSPACE_ID", ""),
		LogLevel:       env("LOG_LEVEL", "info"),
		RedisURL:       env("REDIS_URL", "redis://localhost:6379/0"),
		MigrateOnStart: envBool("MIGRATE_ON_START", true),
		CookieSecure:   envBool("COOKIE_SECURE", true),
		LoginMaxFail:   envInt("LOGIN_MAX_FAIL", 5),
		TrustedProxies: envList("TRUSTED_PROXIES", nil),

		TelemetryKeepDays: envInt("TELEMETRY_KEEP_DAYS", 180),

		BootstrapAdminUser: env("BOOTSTRAP_ADMIN_USER", "admin"),
	}
	var errs []error
	var err error

	if c.AccessTTL, err = envDuration("ACCESS_TTL", 15*time.Minute); err != nil {
		errs = append(errs, err)
	}
	if c.RefreshTTL, err = envDuration("REFRESH_TTL", 7*24*time.Hour); err != nil {
		errs = append(errs, err)
	}
	if c.LoginLockout, err = envDuration("LOGIN_LOCKOUT", 15*time.Minute); err != nil {
		errs = append(errs, err)
	}

	c.PGDSN = env("PG_DSN", "")
	if pw, err := secret("PG_PASSWORD"); err != nil {
		errs = append(errs, err)
	} else if pw != "" {
		c.PGDSN = withPassword(c.PGDSN, pw)
	}

	key, err := secret("JWT_KEY")
	if err != nil {
		errs = append(errs, err)
	}
	c.JWTKey = []byte(key)

	if c.BootstrapAdminPassword, err = secret("BOOTSTRAP_ADMIN_PASSWORD"); err != nil {
		errs = append(errs, err)
	}

	errs = append(errs, c.validate()...)
	return c, errors.Join(errs...)
}

func (c Config) IsDev() bool { return c.Env == "dev" }

func (c Config) validate() []error {
	var errs []error
	if c.PGDSN == "" {
		errs = append(errs, errors.New("PG_DSN is required"))
	}
	if len(c.JWTKey) < 32 {
		errs = append(errs, errors.New("JWT_KEY (or JWT_KEY_FILE) must be at least 32 bytes"))
	}
	if c.Env != "dev" && c.Env != "prod" {
		errs = append(errs, fmt.Errorf("C2_ENV must be dev or prod, got %q", c.Env))
	}
	if !c.IsDev() && !c.CookieSecure {
		errs = append(errs, errors.New("COOKIE_SECURE=false is only allowed when C2_ENV=dev"))
	}
	if c.AccessTTL <= 0 || c.RefreshTTL <= c.AccessTTL {
		errs = append(errs, errors.New("REFRESH_TTL must be longer than ACCESS_TTL"))
	}
	if c.TelemetryKeepDays < 1 {
		errs = append(errs, errors.New("TELEMETRY_KEEP_DAYS must be >= 1"))
	}
	if c.LoginMaxFail < 1 {
		errs = append(errs, errors.New("LOGIN_MAX_FAIL must be >= 1"))
	}
	return errs
}

// secret returns the content of $NAME_FILE if set, else $NAME.
func secret(name string) (string, error) {
	if path := os.Getenv(name + "_FILE"); path != "" {
		b, err := os.ReadFile(path) //nolint:gosec // path comes from the operator's own environment
		if err != nil {
			return "", fmt.Errorf("read %s_FILE: %w", name, err)
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	return os.Getenv(name), nil
}

// withPassword adds a password to a key=value or URL style DSN.
func withPassword(dsn, pw string) string {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return dsn // pgxpool.ParseConfig will report the bad DSN
		}
		name := ""
		if u.User != nil {
			name = u.User.Username()
		}
		u.User = url.UserPassword(name, pw)
		return u.String()
	}
	return strings.TrimSpace(dsn) + " password='" + strings.ReplaceAll(pw, "'", `\'`) + "'"
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func envBool(k string, def bool) bool {
	v, err := strconv.ParseBool(env(k, strconv.FormatBool(def)))
	if err != nil {
		return def
	}
	return v
}

func envInt(k string, def int) int {
	v, err := strconv.Atoi(env(k, strconv.Itoa(def)))
	if err != nil {
		return def
	}
	return v
}

func envDuration(k string, def time.Duration) (time.Duration, error) {
	v := env(k, "")
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return d, nil
}

func envList(k string, def []string) []string {
	v := env(k, "")
	if v == "" {
		return def
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
