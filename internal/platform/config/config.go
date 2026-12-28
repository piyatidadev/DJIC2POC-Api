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
	"regexp"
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

	LoginMaxFail         int
	LoginLockout         time.Duration
	LoginIPMaxFail       int           // failed logins per IP over all usernames
	LoginIPWindow        time.Duration // window and lock time of that counter
	LoginHashConcurrency int           // argon2id hashes running at once (64 MiB each)

	TrustedProxies []string

	TelemetryKeepDays int // telemetry_point retention (doc: 180 days)

	BootstrapAdminUser     string
	BootstrapAdminPassword string

	// MQTT (Mosquitto). MQTTURL empty turns the broker off: binding a
	// remote controller then fails with mqtt_unavailable.
	MQTTURL       string // how c2-server reaches the broker, e.g. tcp://mosquitto:1883
	MQTTUsername  string // dynamic security admin user
	MQTTPassword  string
	MQTTPublicURL string // what Pilot 2 connects to, e.g. ssl://host:8883
	PublicURL     string // https://host that Pilot 2 calls (X-Auth-Token)

	EnrollmentTTL time.Duration // 6-digit pairing code lifetime (doc: 15 min)
	PilotTokenTTL time.Duration // X-Auth-Token lifetime (doc: 24 h)
	BindMaxFail   int           // wrong pairing codes per IP before a lockout
	BindLockout   time.Duration

	// Pilot 2 H5 page (doc: หน้า Pilot H5). The DJI developer app the page
	// verifies with platformVerifyLicense; from developer.dji.com. Served to
	// the page by GET /pilot-api/v1/platform, so they are not build-time
	// settings of the web image.
	DJIAppID      string
	DJIAppKey     string
	DJIAppLicense string
	PlatformName  string // shown in Pilot 2's cloud service screen
	WorkspaceName string

	RTMPPublicURL string // where Pilot 2 pushes live video (SRS), e.g. rtmp://host:1935/live

	MapFile string // offline map (PMTiles) for the web console; may be missing

	// ControlTakeoff lets the console send takeoff_to_point (see README).
	ControlTakeoff bool

	// Media (MinIO). MinIOURL empty turns uploads off: the photos page
	// still lists what is stored, without images.
	MinIOURL       string // how c2-server reaches MinIO, e.g. http://minio:9000
	MinIOPublicURL string // what Pilot 2 and browsers use (STS endpoint, presigned URLs)
	MinIORegion    string
	MinIOAccessKey string // c2-server's own MinIO user (made by minio-init), not root
	MinIOSecretKey string
	MediaBucket    string
	ThumbBucket    string
	MediaKeepDays  int            // media_file retention (doc: 365 days)
	MediaSTSTTL    time.Duration  // Pilot 2 upload keys
	MediaURLTTL    time.Duration  // presigned thumbnail / file links
	MediaLocalTZ   *time.Location // zone of Pilot times that carry none
}

// Load reads the configuration and validates it.
func Load() (Config, error) {
	c := Config{
		Env:            env("C2_ENV", "prod"),
		HTTPAddr:       env("C2_HTTP_ADDR", ":8080"),
		PublicHost:     env("C2_PUBLIC_HOST", "localhost"),
		WorkspaceID:    env("C2_WORKSPACE_ID", "00000000-0000-0000-0000-000000000000"),
		LogLevel:       env("LOG_LEVEL", "info"),
		RedisURL:       env("REDIS_URL", "redis://localhost:6379/0"),
		MigrateOnStart: envBool("MIGRATE_ON_START", true),
		CookieSecure:   envBool("COOKIE_SECURE", true),
		LoginMaxFail:   envInt("LOGIN_MAX_FAIL", 5),
		LoginIPMaxFail: envInt("LOGIN_IP_MAX_FAIL", 30),

		LoginHashConcurrency: envInt("LOGIN_HASH_CONCURRENCY", 4),
		TrustedProxies:       envList("TRUSTED_PROXIES", nil),

		TelemetryKeepDays: envInt("TELEMETRY_KEEP_DAYS", 180),

		BootstrapAdminUser: env("BOOTSTRAP_ADMIN_USER", "admin"),

		MQTTURL:      env("MQTT_URL", ""),
		MQTTUsername: env("MQTT_USERNAME", "admin"),
		BindMaxFail:  envInt("BIND_MAX_FAIL", 10),

		MapFile: env("MAP_FILE", ""),

		ControlTakeoff: envBool("CONTROL_TAKEOFF_ENABLED", false),

		MinIOURL:       strings.TrimRight(env("MINIO_URL", ""), "/"),
		MinIORegion:    env("MINIO_REGION", "us-east-1"),
		MinIOAccessKey: env("MINIO_ACCESS_KEY", "c2-server"),
		MediaBucket:    env("MEDIA_BUCKET", "c2-media"),
		ThumbBucket:    env("THUMB_BUCKET", "c2-thumbs"),
		MediaKeepDays:  envInt("MEDIA_KEEP_DAYS", 365),
	}
	c.MQTTPublicURL = env("MQTT_PUBLIC_URL", "ssl://"+c.PublicHost+":8883")
	c.PublicURL = strings.TrimRight(env("C2_PUBLIC_URL", "https://"+c.PublicHost), "/")
	c.RTMPPublicURL = strings.TrimRight(env("SRS_RTMP_PUBLIC", "rtmp://"+c.PublicHost+":1935/live"), "/")
	c.MinIOPublicURL = strings.TrimRight(env("MINIO_PUBLIC_URL", "https://"+c.PublicHost+":9000"), "/")
	var errs []error
	var err error

	if c.AccessTTL, err = envDuration("ACCESS_TTL", 15*time.Minute); err != nil {
		errs = append(errs, err)
	}
	if c.RefreshTTL, err = envDuration("REFRESH_TTL", 7*24*time.Hour); err != nil {
		errs = append(errs, err)
	}
	if c.LoginLockout, err = envDuration("LOGIN_LOCKOUT", 1*time.Minute); err != nil {
		errs = append(errs, err)
	}
	if c.LoginIPWindow, err = envDuration("LOGIN_IP_WINDOW", 15*time.Minute); err != nil {
		errs = append(errs, err)
	}

	if c.EnrollmentTTL, err = envDuration("ENROLLMENT_TTL", 15*time.Minute); err != nil {
		errs = append(errs, err)
	}
	if c.PilotTokenTTL, err = envDuration("PILOT_TOKEN_TTL", 24*time.Hour); err != nil {
		errs = append(errs, err)
	}
	if c.BindLockout, err = envDuration("BIND_LOCKOUT", 15*time.Minute); err != nil {
		errs = append(errs, err)
	}
	if c.MQTTPassword, err = secret("MQTT_PASSWORD"); err != nil {
		errs = append(errs, err)
	}

	c.DJIAppID = env("DJI_APP_ID", "")
	c.PlatformName = env("C2_PLATFORM_NAME", "DJI C2 POC")
	c.WorkspaceName = env("C2_WORKSPACE_NAME", "C2 Workspace")
	if c.DJIAppKey, err = secret("DJI_APP_KEY"); err != nil {
		errs = append(errs, err)
	}
	if c.DJIAppLicense, err = secret("DJI_APP_LICENSE"); err != nil {
		errs = append(errs, err)
	}
	if c.MinIOSecretKey, err = secret("MINIO_SECRET_KEY"); err != nil {
		errs = append(errs, err)
	}
	if c.MediaSTSTTL, err = envDuration("MEDIA_STS_TTL", time.Hour); err != nil {
		errs = append(errs, err)
	}
	if c.MediaURLTTL, err = envDuration("MEDIA_URL_TTL", 30*time.Minute); err != nil {
		errs = append(errs, err)
	}
	if c.MediaLocalTZ, err = time.LoadLocation(env("MEDIA_LOCAL_TZ", "Asia/Bangkok")); err != nil {
		errs = append(errs, fmt.Errorf("MEDIA_LOCAL_TZ: %w", err))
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
	if !uuidRe.MatchString(c.WorkspaceID) {
		errs = append(errs, fmt.Errorf("C2_WORKSPACE_ID must be a UUID, got %q", c.WorkspaceID))
	}
	if c.MQTTURL != "" && c.MQTTPassword == "" {
		errs = append(errs, errors.New("MQTT_PASSWORD (or MQTT_PASSWORD_FILE) is required when MQTT_URL is set"))
	}
	if c.EnrollmentTTL <= 0 || c.PilotTokenTTL <= 0 || c.BindLockout <= 0 || c.BindMaxFail < 1 {
		errs = append(errs, errors.New("ENROLLMENT_TTL, PILOT_TOKEN_TTL, BIND_LOCKOUT and BIND_MAX_FAIL must be positive"))
	}
	if c.MinIOURL != "" && c.MinIOSecretKey == "" {
		errs = append(errs, errors.New("MINIO_SECRET_KEY (or MINIO_SECRET_KEY_FILE) is required when MINIO_URL is set"))
	}
	if c.MediaKeepDays < 1 {
		errs = append(errs, errors.New("MEDIA_KEEP_DAYS must be >= 1"))
	}
	if c.MediaSTSTTL < 15*time.Minute || c.MediaSTSTTL > 12*time.Hour {
		errs = append(errs, errors.New("MEDIA_STS_TTL must be between 15m and 12h (MinIO's STS limits)"))
	}
	if c.MediaURLTTL <= 0 || c.MediaURLTTL > 7*24*time.Hour {
		errs = append(errs, errors.New("MEDIA_URL_TTL must be > 0 and <= 168h"))
	}
	if c.LoginMaxFail < 1 {
		errs = append(errs, errors.New("LOGIN_MAX_FAIL must be >= 1"))
	}
	if c.LoginIPMaxFail < c.LoginMaxFail {
		errs = append(errs, errors.New("LOGIN_IP_MAX_FAIL must be >= LOGIN_MAX_FAIL"))
	}
	if c.LoginIPWindow <= 0 {
		errs = append(errs, errors.New("LOGIN_IP_WINDOW must be > 0"))
	}
	if c.LoginHashConcurrency < 1 {
		errs = append(errs, errors.New("LOGIN_HASH_CONCURRENCY must be >= 1"))
	}
	return errs
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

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
