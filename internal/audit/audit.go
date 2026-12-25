// Package audit records admin and user actions in the append-only audit_log.
// Recorder writes; Search and the handler package serve GET /api/v1/audit.
package audit

import (
	"context"
	"encoding/json"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Actions written by the auth module. Other modules add their own.
const (
	ActionLogin        = "auth.login"
	ActionLoginFailed  = "auth.login_failed"
	ActionLoginLocked  = "auth.login_locked"
	ActionLogout       = "auth.logout"
	ActionRefreshReuse = "auth.refresh_reuse"
	ActionUserCreate   = "user.create"
	ActionUserUpdate   = "user.update"
	ActionBootstrap    = "user.bootstrap_admin"
)

// Actions written by the fleet module.
const (
	ActionEnrollmentCreate = "fleet.enrollment_create"
	ActionEnrollmentRevoke = "fleet.enrollment_revoke"
	ActionBind             = "fleet.bind"
	ActionBindFailed       = "fleet.bind_failed"
	ActionDeviceDiscovered = "fleet.device_discovered"
	ActionDeviceApprove    = "fleet.device_approve"
	ActionDeviceReject     = "fleet.device_reject"
	ActionDeviceSuspend    = "fleet.device_suspend"
	ActionDeviceUpdate     = "fleet.device_update"
)

// Actions written by the events module.
const ActionAlertAck = "alert.ack"

// Actions written by the live module.
const (
	ActionLiveStart = "live.start"
	ActionLiveStop  = "live.stop"
	ActionLiveLens  = "live.lens"
)

// Actions written by the control module.
const (
	ActionControlRequest = "control.request"
	ActionControlEnd     = "control.end"
	ActionControlFly     = "control.fly"
	ActionControlCommand = "control.command" // stop, return home, camera
	ActionControlBlocked = "control.blocked" // a target that failed the checks; nothing was sent
)

// Actions written by the geo module.
const (
	ActionZoneCreate = "zone.create"
	ActionZoneUpdate = "zone.update"
	ActionZoneDelete = "zone.delete"
)

type Entry struct {
	UserID   string // empty when unknown (e.g. failed login)
	Username string
	Action   string
	Target   string
	Detail   map[string]any
	IP       string
	TS       time.Time
}

// Recorder is what other modules depend on.
type Recorder interface {
	Record(ctx context.Context, e Entry) error
}

type PGRecorder struct{ pool *pgxpool.Pool }

func NewPGRecorder(pool *pgxpool.Pool) *PGRecorder { return &PGRecorder{pool: pool} }

func (r *PGRecorder) Record(ctx context.Context, e Entry) error {
	detail := e.Detail
	if detail == nil {
		detail = map[string]any{}
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	var ip *string
	if a, err := netip.ParseAddr(e.IP); err == nil {
		s := a.String()
		ip = &s
	}
	ts := e.TS
	if ts.IsZero() {
		ts = time.Now()
	}
	_, err = r.pool.Exec(ctx,
		`INSERT INTO audit_log (user_id, username, action, target, detail, ip, ts)
		 VALUES (NULLIF($1, '')::uuid, NULLIF($2, ''), $3, NULLIF($4, ''), $5, $6::inet, $7)`,
		e.UserID, e.Username, e.Action, e.Target, b, ip, ts)
	return err
}
