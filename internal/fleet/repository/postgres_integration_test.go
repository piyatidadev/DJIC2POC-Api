//go:build integration

// Runs the fleet Store against PostgreSQL with PostGIS:
//
//	TEST_PG_DSN=postgres://postgres:develop@localhost:3434/c2_test?sslmode=disable \
//	  go test -tags integration ./internal/fleet/repository/
//
// It drives the real usecase.Service over the Store, so the SQL and the
// schema checks of migration 0002 are exercised together.
package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/authtest"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/fleettest"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/repository"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
)

type pgEnv struct {
	svc   *usecase.Service
	store *repository.Store
	pool  *pgxpool.Pool
	mqtt  *fleettest.MQTT
	admin usecase.Actor
	ws    string
}

func newPG(t *testing.T) *pgEnv {
	t.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Each test gets its own workspace and admin, so tests do not see each
	// other's rows and nothing needs deleting.
	var adminID string
	name := "fleet-" + strings.ToLower(uuid.NewString()[:8])
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (username, display_name, password_hash, role) VALUES ($1, 'Fleet test', 'x', 'admin') RETURNING id::text`,
		name).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	e := &pgEnv{store: repository.NewStore(pool), pool: pool, mqtt: fleettest.NewMQTT(), ws: uuid.NewString()}
	e.admin = usecase.Actor{UserID: adminID, Username: name, Admin: true}
	e.svc = usecase.New(usecase.Deps{
		Store: e.store, MQTT: e.mqtt, Limiter: fleettest.NewLimiter(100), Audit: &authtest.Audit{},
		Log: zerolog.Nop(), WorkspaceID: e.ws, APIHost: "https://c2.test", MQTTHost: "ssl://c2.test:8883",
	})
	return e
}

// sn makes a unique serial number so reruns never collide.
func sn(prefix string) string {
	return prefix + strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "")[:12])
}

func (e *pgEnv) bind(t *testing.T, rc string, auto bool) usecase.BindResult {
	t.Helper()
	c, err := e.svc.CreateEnrollment(context.Background(), e.admin, auto)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.Bind(context.Background(), usecase.BindInput{Code: c.Code, RCSN: rc}, usecase.ClientInfo{IP: "10.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func topoMsg(t *testing.T, aircraft string) domain.Topo {
	t.Helper()
	subs := "[]"
	if aircraft != "" {
		subs = `[{"sn":"` + aircraft + `","domain":"0","type":99,"sub_type":1,"index":"A","thing_version":"1.2.0"}]`
	}
	var tp domain.Topo
	if err := json.Unmarshal([]byte(`{"domain":"2","type":174,"sub_type":0,"sub_devices":`+subs+`}`), &tp); err != nil {
		t.Fatal(err)
	}
	return tp
}

func TestStoreFullFlow(t *testing.T) {
	e := newPG(t)
	ctx := context.Background()
	rc, rc2, ac := sn("RC"), sn("RC"), sn("AC")

	res := e.bind(t, rc, false)
	if res.Device.Status != domain.StatusPending || res.Device.Domain != domain.DomainRC {
		t.Fatalf("bound rc %+v", res.Device)
	}
	if p, err := e.svc.AuthenticatePilot(ctx, res.Token); err != nil || p.RCSN != rc {
		t.Fatalf("pilot %+v %v", p, err)
	}

	tr, err := e.svc.HandleTopo(ctx, rc, topoMsg(t, ac))
	if err != nil || !tr.Known || !tr.NewAircraft {
		t.Fatalf("topo %+v %v", tr, err)
	}
	d, err := e.svc.GetDevice(ctx, ac)
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != domain.StatusPending || d.LinkedSN == nil || *d.LinkedSN != rc || d.Model.Name != "Matrice 4T" {
		t.Fatalf("aircraft %+v", d)
	}
	rcDev, _ := e.svc.GetDevice(ctx, rc)
	if rcDev.ModelKey() != "2-174-0" || rcDev.LinkedSN == nil || *rcDev.LinkedSN != ac {
		t.Fatalf("rc %+v", rcDev)
	}

	pending, err := e.svc.ListDevices(ctx, "", domain.StatusPending)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending %d %v", len(pending), err)
	}

	cs := "Hawk " + rc[2:6]
	fly := domain.CapFly
	a, err := e.svc.Approve(ctx, e.admin, ac, usecase.DeviceEdit{Callsign: &cs, Capability: &fly})
	if err != nil || a.Status != domain.StatusActive || a.ApprovedBy == nil || *a.ApprovedBy != e.admin.UserID {
		t.Fatalf("approve %+v %v", a, err)
	}
	upper := strings.ToUpper(cs)
	if _, err := e.svc.Approve(ctx, e.admin, rc, usecase.DeviceEdit{Callsign: &upper}); !errors.Is(err, domain.ErrCallsignTaken) {
		t.Fatalf("want callsign_taken, got %v", err)
	}
	if ok, _ := e.svc.ActiveDevice(ctx, ac); !ok {
		t.Fatal("aircraft must be active")
	}

	// Last seen moves forward only.
	seen := time.Now().Add(time.Minute).UTC().Truncate(time.Second)
	for _, at := range []time.Time{seen, seen.Add(-time.Hour)} {
		if err := e.svc.MarkSeen(ctx, ac, at); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := e.svc.GetDevice(ctx, ac); err != nil || d.LastSeenAt == nil || !d.LastSeenAt.Equal(seen) {
		t.Fatalf("last seen %v %v, want %v", d.LastSeenAt, err, seen)
	}

	// The aircraft moves to a second controller, then disconnects.
	e.bind(t, rc2, false)
	tr, err = e.svc.HandleTopo(ctx, rc2, topoMsg(t, ac))
	if err != nil || tr.UnlinkedFrom != rc {
		t.Fatalf("move %+v %v", tr, err)
	}
	if _, err := e.svc.HandleTopo(ctx, rc2, topoMsg(t, "")); err != nil {
		t.Fatal(err)
	}
	links, err := e.svc.DeviceLinks(ctx, ac)
	if err != nil || len(links) != 2 || links[0].RCSN != rc2 || links[0].UnlinkedAt == nil || links[1].UnlinkedAt == nil {
		t.Fatalf("links %+v %v", links, err)
	}

	// Suspend, reject and rebind the first controller.
	if _, err := e.svc.Suspend(ctx, e.admin, rc); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AuthenticatePilot(ctx, res.Token); !errors.Is(err, domain.ErrDeviceDisabled) {
		t.Fatalf("want device_disabled, got %v", err)
	}
	if _, err := e.svc.Reject(ctx, e.admin, rc2); err != nil {
		t.Fatal(err)
	}
	if r := e.bind(t, rc2, false); r.Device.Status != domain.StatusPending {
		t.Fatalf("rebind after reject %+v", r.Device)
	}

	// Another workspace does not see these devices.
	other := usecase.New(usecase.Deps{Store: e.store, MQTT: e.mqtt, Limiter: fleettest.NewLimiter(1),
		Audit: &authtest.Audit{}, Log: zerolog.Nop(), WorkspaceID: uuid.NewString()})
	if _, err := other.GetDevice(ctx, ac); !errors.Is(err, domain.ErrDeviceNotFound) {
		t.Fatalf("cross-workspace read: %v", err)
	}
}

func TestStoreEnrollmentRules(t *testing.T) {
	e := newPG(t)
	ctx := context.Background()
	c, err := e.svc.CreateEnrollment(ctx, e.admin, true)
	if err != nil {
		t.Fatal(err)
	}
	list, err := e.svc.ListEnrollments(ctx, e.admin)
	if err != nil || len(list) != 1 || list[0].State != "active" || !list[0].AutoApprove {
		t.Fatalf("list %+v %v", list, err)
	}
	if err := e.svc.RevokeEnrollment(ctx, e.admin, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.RevokeEnrollment(ctx, e.admin, "not-a-uuid"); !errors.Is(err, domain.ErrEnrollmentNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	_, err = e.svc.Bind(ctx, usecase.BindInput{Code: c.Code, RCSN: sn("RC")}, usecase.ClientInfo{IP: "1.1.1.1"})
	if !errors.Is(err, domain.ErrCodeInvalid) {
		t.Fatalf("revoked code: %v", err)
	}

	// Auto-approve: controller and its aircraft come up active.
	rc, ac := sn("RC"), sn("AC")
	if r := e.bind(t, rc, true); r.Device.Status != domain.StatusActive {
		t.Fatalf("auto rc %+v", r.Device)
	}
	if _, err := e.svc.HandleTopo(ctx, rc, topoMsg(t, ac)); err != nil {
		t.Fatal(err)
	}
	if d, _ := e.svc.GetDevice(ctx, ac); d.Status != domain.StatusActive {
		t.Fatalf("auto aircraft %+v", d)
	}

	// Broker failure rolls the whole bind back, including the used code.
	c2, _ := e.svc.CreateEnrollment(ctx, e.admin, false)
	e.mqtt.Fail = errors.New("down")
	rc3 := sn("RC")
	if _, err := e.svc.Bind(ctx, usecase.BindInput{Code: c2.Code, RCSN: rc3}, usecase.ClientInfo{IP: "1.1.1.1"}); !errors.Is(err, domain.ErrMQTTUnavailable) {
		t.Fatalf("want mqtt_unavailable, got %v", err)
	}
	e.mqtt.Fail = nil
	if _, err := e.svc.Bind(ctx, usecase.BindInput{Code: c2.Code, RCSN: rc3}, usecase.ClientInfo{IP: "1.1.1.1"}); err != nil {
		t.Fatalf("code must still work after rollback: %v", err)
	}
}

func TestStoreCleanup(t *testing.T) {
	e := newPG(t)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO enrollment (workspace_id, code_hash, created_by, created_at, expires_at)
		 VALUES ($1, gen_random_bytes(32), $2, now() - interval '100 days', now() - interval '100 days')`,
		e.ws, e.admin.UserID); err != nil {
		t.Fatal(err)
	}
	n, err := e.store.DeleteOld(ctx, time.Now().Add(-90*24*time.Hour))
	if err != nil || n < 1 {
		t.Fatalf("deleted %d %v", n, err)
	}
}
