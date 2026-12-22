// Package domain holds the fleet module's types and errors: pairing codes,
// devices (remote controllers and aircraft), controller–aircraft links and
// Pilot 2 sessions.
package domain

import (
	"regexp"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

type Kind string

const (
	KindAircraft Kind = "aircraft"
	KindRC       Kind = "rc"
)

type Status string

const (
	StatusPending  Status = "pending"
	StatusActive   Status = "active"
	StatusRejected Status = "rejected"
	StatusDisabled Status = "disabled" // ระงับ
)

func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusActive, StatusRejected, StatusDisabled:
		return true
	}
	return false
}

// Capability is what users may do with an aircraft, set by an admin and
// never above what its model supports. Controllers are always CapView.
type Capability string

const (
	CapView    Capability = "view"    // see status and live video
	CapPayload Capability = "payload" // also camera/gimbal control
	CapFly     Capability = "fly"     // also click-to-fly
)

var capRank = map[Capability]int{CapView: 1, CapPayload: 2, CapFly: 3}

func (c Capability) Valid() bool { return capRank[c] > 0 }

// AtMost returns c, lowered to max when it is higher.
func (c Capability) AtMost(maxCap Capability) Capability {
	if capRank[c] > capRank[maxCap] {
		return maxCap
	}
	return c
}

// SNPattern matches DJI serial numbers (same rule as the device_sn_format
// check in migration 0002).
var SNPattern = regexp.MustCompile(`^[A-Za-z0-9]{6,64}$`)

type Enrollment struct {
	ID          string     `json:"id"`
	WorkspaceID string     `json:"workspace_id"`
	CodeHash    []byte     `json:"-"`
	AutoApprove bool       `json:"auto_approve"`
	CreatedBy   string     `json:"created_by"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	UsedAt      *time.Time `json:"used_at"`
	UsedByRCSN  *string    `json:"used_by_rc_sn"`
}

// State is derived for the list screen: active, used or expired.
func (e Enrollment) State(now time.Time) string {
	switch {
	case e.UsedAt != nil:
		return "used"
	case !now.Before(e.ExpiresAt):
		return "expired"
	default:
		return "active"
	}
}

type Device struct {
	SN           string     `json:"sn"`
	WorkspaceID  string     `json:"workspace_id"`
	Kind         Kind       `json:"kind"`
	Domain       int        `json:"domain"`
	Type         int        `json:"type"`
	SubType      int        `json:"sub_type"`
	ModelName    *string    `json:"model_name"`
	Callsign     *string    `json:"callsign"`
	Status       Status     `json:"status"`
	Capability   Capability `json:"capability"`
	Firmware     *string    `json:"firmware"`
	ThingVersion *string    `json:"thing_version"`
	LastSeenAt   *time.Time `json:"last_seen_at"`
	ApprovedBy   *string    `json:"approved_by"`
	ApprovedAt   *time.Time `json:"approved_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`

	// LinkedSN is the other end of the device's open gateway_link: the
	// aircraft of a controller, or the controller of an aircraft.
	LinkedSN *string `json:"linked_sn"`
}

func (d Device) ModelKey() string { return ModelKeyOf(d.Domain, d.Type, d.SubType) }

type GatewayLink struct {
	ID         int64      `json:"id"`
	RCSN       string     `json:"rc_sn"`
	AircraftSN string     `json:"aircraft_sn"`
	LinkedAt   time.Time  `json:"linked_at"`
	UnlinkedAt *time.Time `json:"unlinked_at"`
}

type PilotSession struct {
	ID           string
	RCSN         string
	TokenHash    []byte
	MQTTUsername string
	CreatedAt    time.Time
	ExpiresAt    time.Time
	RevokedAt    *time.Time
}

// PilotPrincipal is the controller behind a verified X-Auth-Token.
type PilotPrincipal struct {
	SessionID   string
	RCSN        string
	WorkspaceID string
	Status      Status
}

// DeviceFilter narrows ListDevices. Empty fields match everything.
type DeviceFilter struct {
	WorkspaceID string
	Kind        Kind
	Status      Status
}

var (
	ErrDeviceNotFound     = apperr.New(apperr.NotFound, "device_not_found", "ไม่พบอุปกรณ์")
	ErrEnrollmentNotFound = apperr.New(apperr.NotFound, "enrollment_not_found", "ไม่พบรหัสเชื่อมรีโมต หรือรหัสถูกใช้ไปแล้ว")
	ErrCodeInvalid        = apperr.New(apperr.Unauthorized, "enrollment_code_invalid", "รหัสเชื่อมรีโมตไม่ถูกต้องหรือหมดอายุ")
	ErrPilotToken         = apperr.New(apperr.Unauthorized, "pilot_token_invalid", "token ของรีโมตไม่ถูกต้องหรือหมดอายุ กรุณาเชื่อมรีโมตใหม่")
	ErrDeviceDisabled     = apperr.New(apperr.Forbidden, "device_disabled", "อุปกรณ์นี้ถูกระงับ ติดต่อผู้ดูแลระบบ")
	ErrCallsignTaken      = apperr.New(apperr.Conflict, "callsign_taken", "ชื่อเรียกนี้มีอุปกรณ์อื่นใช้แล้ว")
	ErrBadTransition      = apperr.New(apperr.Conflict, "device_status_conflict", "สถานะปัจจุบันของอุปกรณ์ทำรายการนี้ไม่ได้")
	ErrMQTTUnavailable    = apperr.New(apperr.Unavailable, "mqtt_unavailable", "เชื่อมต่อ MQTT broker ไม่ได้ กรุณาลองใหม่")
)

// ErrBindLocked is returned while an IP is blocked for too many wrong codes.
func ErrBindLocked(retry time.Duration) error {
	e := apperr.New(apperr.TooMany, "enrollment_locked", "ใส่รหัสผิดหลายครั้ง กรุณารอแล้วลองใหม่")
	e.RetryAfter = retry
	return e
}

func ErrInvalid(msg string) error { return apperr.New(apperr.Invalid, "invalid_input", msg) }
