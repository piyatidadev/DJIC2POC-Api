package audit

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

// Filter selects rows for the audit screen. Zero values mean "any".
type Filter struct {
	From, To *time.Time // From <= ts < To
	Username string     // exact, lower case
	Type     string     // see ValidType
	After    int64      // keyset: rows older than this id
	Limit    int
}

// TypeDenied groups refused attempts of every module. The other types are the
// part of the action before the dot.
const TypeDenied = "denied"

var deniedActions = []string{ActionLoginFailed, ActionLoginLocked, ActionRefreshReuse, ActionBindFailed, ActionControlBlocked}

func ValidType(t string) bool {
	switch t {
	case "", "auth", "user", "fleet", "alert", "zone", "live", "control", TypeDenied:
		return true
	}
	return false
}

// Row is one stored entry as the audit screen shows it.
type Row struct {
	ID       int64           `json:"id"`
	TS       time.Time       `json:"ts"`
	Username *string         `json:"username"` // null = system or a remote controller
	Action   string          `json:"action"`
	Target   *string         `json:"target"`
	Detail   json.RawMessage `json:"detail"`
	IP       *string         `json:"ip"`
}

// Search lists entries newest first. Logout and refresh reuse are stored with
// only a user id, so the name falls back to the users table.
func (r *PGRecorder) Search(ctx context.Context, f Filter) ([]Row, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT a.id, a.ts, coalesce(a.username, u.username), a.action, a.target, a.detail, host(a.ip)
		FROM audit_log a LEFT JOIN users u ON u.id = a.user_id
		WHERE ($1::timestamptz IS NULL OR a.ts >= $1)
		  AND ($2::timestamptz IS NULL OR a.ts < $2)
		  AND ($3 = '' OR coalesce(a.username, u.username) = $3)
		  AND ($4 = '' OR ($4 = 'denied' AND a.action = ANY($5)) OR split_part(a.action, '.', 1) = $4)
		  AND ($6::bigint = 0 OR (a.ts, a.id) < (SELECT c.ts, c.id FROM audit_log c WHERE c.id = $6))
		ORDER BY a.ts DESC, a.id DESC LIMIT $7`,
		f.From, f.To, f.Username, f.Type, deniedActions, f.After, f.Limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Row])
}
