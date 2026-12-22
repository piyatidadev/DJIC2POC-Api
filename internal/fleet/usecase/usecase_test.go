package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"testing"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/fleettest"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
)

const (
	rcSN  = "5YSZL260021E9E"
	rc2SN = "5YSZL260021F00"
	acSN  = "1581F6Q8D243100A"
)

var ctx = context.Background()

func newCode(t *testing.T, e *fleettest.Env, auto bool) string {
	t.Helper()
	c, err := e.Svc.CreateEnrollment(ctx, fleettest.Admin, auto)
	if err != nil {
		t.Fatal(err)
	}
	return c.Code
}

func bind(t *testing.T, e *fleettest.Env, sn string, auto bool) usecase.BindResult {
	t.Helper()
	res, err := e.Svc.Bind(ctx, usecase.BindInput{Code: newCode(t, e, auto), RCSN: sn}, usecase.ClientInfo{IP: "10.0.0.9"})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// topo builds an update_topo from a RC Plus 2 with an optional Matrice 4T.
func topo(t *testing.T, aircraft string) domain.Topo {
	t.Helper()
	subs := "[]"
	if aircraft != "" {
		subs = `[{"sn":"` + aircraft + `","domain":"0","type":99,"sub_type":1,"index":"A","thing_version":"1.2.0"}]`
	}
	var tp domain.Topo
	raw := `{"domain":"2","type":174,"sub_type":0,"thing_version":"1.2.0","sub_devices":` + subs + `}`
	if err := json.Unmarshal([]byte(raw), &tp); err != nil {
		t.Fatal(err)
	}
	return tp
}

func device(t *testing.T, e *fleettest.Env, sn string) domain.Device {
	t.Helper()
	d, err := e.Store.GetDevice(ctx, sn, false)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("want %v, got %v", want, err)
	}
}

func TestCreateEnrollment(t *testing.T) {
	e := fleettest.NewEnv()
	c, err := e.Svc.CreateEnrollment(ctx, fleettest.Admin, false)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9]{6}$`).MatchString(c.Code) {
		t.Fatalf("code %q", c.Code)
	}
	if got := c.ExpiresAt.Sub(e.Now); got != 15*time.Minute {
		t.Fatalf("ttl %v", got)
	}
	if string(c.CodeHash) == c.Code || len(c.CodeHash) != 32 {
		t.Fatal("code must be stored as sha256 only")
	}
	_, err = e.Svc.CreateEnrollment(ctx, usecase.Actor{UserID: "x"}, false)
	wantErr(t, err, usecase.ErrForbidden)

	list, _ := e.Svc.ListEnrollments(ctx, fleettest.Admin)
	if len(list) != 1 || list[0].State != "active" {
		t.Fatalf("list %+v", list)
	}
	e.Advance(16 * time.Minute)
	list, _ = e.Svc.ListEnrollments(ctx, fleettest.Admin)
	if list[0].State != "expired" {
		t.Fatalf("state %s", list[0].State)
	}
}

func TestRevokeEnrollment(t *testing.T) {
	e := fleettest.NewEnv()
	c, _ := e.Svc.CreateEnrollment(ctx, fleettest.Admin, false)
	if err := e.Svc.RevokeEnrollment(ctx, fleettest.Admin, c.ID); err != nil {
		t.Fatal(err)
	}
	wantErr(t, e.Svc.RevokeEnrollment(ctx, fleettest.Admin, c.ID), domain.ErrEnrollmentNotFound)
	_, err := e.Svc.Bind(ctx, usecase.BindInput{Code: c.Code, RCSN: rcSN}, usecase.ClientInfo{IP: "1.1.1.1"})
	wantErr(t, err, domain.ErrCodeInvalid)
}

func TestBind(t *testing.T) {
	e := fleettest.NewEnv()
	code := newCode(t, e, false)
	res, err := e.Svc.Bind(ctx, usecase.BindInput{Code: code, RCSN: rcSN, AircraftSN: acSN}, usecase.ClientInfo{IP: "10.0.0.9"})
	if err != nil {
		t.Fatal(err)
	}
	if !e.MQTT.Aircraft[rcSN][acSN] {
		t.Fatal("aircraft from the H5 page must be allowed at bind")
	}
	if res.Device.Status != domain.StatusPending || res.Device.Kind != domain.KindRC {
		t.Fatalf("device %+v", res.Device)
	}
	if res.MQTT.Username != rcSN || res.MQTT.Password == "" || res.MQTT.Host != "ssl://c2.test:8883" {
		t.Fatalf("mqtt %+v", res.MQTT)
	}
	if e.MQTT.Users[rcSN].Password != res.MQTT.Password {
		t.Fatal("broker password differs from the one returned")
	}
	if res.WorkspaceID != fleettest.WorkspaceID || res.APIHost != "https://c2.test" {
		t.Fatalf("res %+v", res)
	}
	if !res.ExpiresAt.Equal(e.Now.Add(24 * time.Hour)) {
		t.Fatalf("expires %v", res.ExpiresAt)
	}

	p, err := e.Svc.AuthenticatePilot(ctx, res.Token)
	if err != nil || p.RCSN != rcSN || p.Status != domain.StatusPending {
		t.Fatalf("pilot %+v %v", p, err)
	}

	// The code is single use.
	_, err = e.Svc.Bind(ctx, usecase.BindInput{Code: code, RCSN: rcSN}, usecase.ClientInfo{IP: "10.0.0.9"})
	wantErr(t, err, domain.ErrCodeInvalid)

	// Binding again with a new code replaces the token.
	res2 := bind(t, e, rcSN, false)
	_, err = e.Svc.AuthenticatePilot(ctx, res.Token)
	wantErr(t, err, domain.ErrPilotToken)
	if _, err := e.Svc.AuthenticatePilot(ctx, res2.Token); err != nil {
		t.Fatal(err)
	}

	e.Advance(24 * time.Hour)
	_, err = e.Svc.AuthenticatePilot(ctx, res2.Token)
	wantErr(t, err, domain.ErrPilotToken)

	if !slices.Contains(e.Audit.Actions(), audit.ActionBind) {
		t.Fatalf("audit %v", e.Audit.Actions())
	}
}

func TestBindValidation(t *testing.T) {
	e := fleettest.NewEnv()
	_, err := e.Svc.Bind(ctx, usecase.BindInput{Code: "123456", RCSN: "bad sn!"}, usecase.ClientInfo{IP: "1.1.1.1"})
	wantErr(t, err, domain.ErrInvalid(""))
}

func TestBindWrongCodeLocksIP(t *testing.T) {
	e := fleettest.NewEnv()
	code := newCode(t, e, false)
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	ci := usecase.ClientInfo{IP: "10.9.9.9"}
	for range 3 {
		_, err := e.Svc.Bind(ctx, usecase.BindInput{Code: wrong, RCSN: rcSN}, ci)
		wantErr(t, err, domain.ErrCodeInvalid)
	}
	_, err := e.Svc.Bind(ctx, usecase.BindInput{Code: code, RCSN: rcSN}, ci)
	wantErr(t, err, domain.ErrBindLocked(0))
	// Another IP is not blocked.
	if _, err := e.Svc.Bind(ctx, usecase.BindInput{Code: code, RCSN: rcSN}, usecase.ClientInfo{IP: "10.1.1.1"}); err != nil {
		t.Fatal(err)
	}
	if n := countActions(e, audit.ActionBindFailed); n != 3 {
		t.Fatalf("bind_failed audits = %d", n)
	}
}

func countActions(e *fleettest.Env, action string) int {
	n := 0
	for _, a := range e.Audit.Actions() {
		if a == action {
			n++
		}
	}
	return n
}

func TestBindExpiredCode(t *testing.T) {
	e := fleettest.NewEnv()
	code := newCode(t, e, false)
	e.Advance(15 * time.Minute)
	_, err := e.Svc.Bind(ctx, usecase.BindInput{Code: code, RCSN: rcSN}, usecase.ClientInfo{IP: "1.1.1.1"})
	wantErr(t, err, domain.ErrCodeInvalid)
}

func TestBindBrokerFailureKeepsCode(t *testing.T) {
	e := fleettest.NewEnv()
	code := newCode(t, e, false)
	e.MQTT.Fail = errors.New("broker down")
	_, err := e.Svc.Bind(ctx, usecase.BindInput{Code: code, RCSN: rcSN}, usecase.ClientInfo{IP: "1.1.1.1"})
	wantErr(t, err, domain.ErrMQTTUnavailable)
	if _, err := e.Store.GetDevice(ctx, rcSN, false); !errors.Is(err, domain.ErrDeviceNotFound) {
		t.Fatal("device must be rolled back")
	}
	e.MQTT.Fail = nil
	if _, err := e.Svc.Bind(ctx, usecase.BindInput{Code: code, RCSN: rcSN}, usecase.ClientInfo{IP: "1.1.1.1"}); err != nil {
		t.Fatalf("same code must still work: %v", err)
	}
}

func TestTopoUnknownGatewayIgnored(t *testing.T) {
	e := fleettest.NewEnv()
	res, err := e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN))
	if err != nil || res.Known {
		t.Fatalf("res %+v err %v", res, err)
	}
	if _, err := e.Store.GetDevice(ctx, acSN, false); !errors.Is(err, domain.ErrDeviceNotFound) {
		t.Fatal("aircraft of an unknown gateway must not be stored")
	}
}

func TestTopoRegistersAndLinks(t *testing.T) {
	e := fleettest.NewEnv()
	bind(t, e, rcSN, false)

	res, err := e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Known || !res.NewAircraft || !res.LinkChanged || res.AircraftSN != acSN {
		t.Fatalf("res %+v", res)
	}
	rc := device(t, e, rcSN)
	if rc.ModelKey() != "2-174-0" || rc.ModelName == nil || *rc.ModelName != "DJI RC Plus 2 Enterprise" || rc.LastSeenAt == nil {
		t.Fatalf("rc %+v", rc)
	}
	ac := device(t, e, acSN)
	if ac.Status != domain.StatusPending || ac.Kind != domain.KindAircraft || *ac.ModelName != "Matrice 4T" ||
		ac.LinkedSN == nil || *ac.LinkedSN != rcSN {
		t.Fatalf("aircraft %+v", ac)
	}
	if !e.MQTT.Aircraft[rcSN][acSN] {
		t.Fatalf("acl %v", e.MQTT.Aircraft)
	}

	// Same topology again: nothing changes, and the broker is not touched
	// (a broker change would disconnect the controller).
	calls := len(e.MQTT.Calls)
	res, _ = e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN))
	if len(e.MQTT.Calls) != calls {
		t.Fatalf("unexpected broker calls %v", e.MQTT.Calls[calls:])
	}
	if res.LinkChanged || res.NewAircraft {
		t.Fatalf("res %+v", res)
	}

	// Aircraft disconnects.
	e.Advance(time.Minute)
	res, _ = e.Svc.HandleTopo(ctx, rcSN, topo(t, ""))
	if !res.LinkChanged || res.AircraftSN != "" {
		t.Fatalf("res %+v", res)
	}
	if !e.MQTT.Aircraft[rcSN][acSN] {
		t.Fatal("permission is kept for the next power-on")
	}
	// Power on again: link reopens, still no broker change.
	calls = len(e.MQTT.Calls)
	if res, _ = e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN)); !res.LinkChanged {
		t.Fatalf("res %+v", res)
	}
	if len(e.MQTT.Calls) != calls {
		t.Fatalf("unexpected broker calls %v", e.MQTT.Calls[calls:])
	}
	_, _ = e.Svc.HandleTopo(ctx, rcSN, topo(t, ""))
	links := e.Store.Links()
	if len(links) != 2 || links[0].UnlinkedAt == nil || links[1].UnlinkedAt == nil {
		t.Fatalf("links %+v", links)
	}
	if n := countActions(e, audit.ActionDeviceDiscovered); n != 1 {
		t.Fatalf("discovered audits %d", n)
	}
}

func TestTopoAircraftMovesToAnotherRC(t *testing.T) {
	e := fleettest.NewEnv()
	bind(t, e, rcSN, false)
	bind(t, e, rc2SN, false)
	_, _ = e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN))
	res, err := e.Svc.HandleTopo(ctx, rc2SN, topo(t, acSN))
	if err != nil {
		t.Fatal(err)
	}
	if res.UnlinkedFrom != rcSN {
		t.Fatalf("res %+v", res)
	}
	if !e.MQTT.Aircraft[rc2SN][acSN] || e.MQTT.Aircraft[rcSN][acSN] {
		t.Fatalf("acl %v", e.MQTT.Aircraft)
	}
	if l := device(t, e, acSN).LinkedSN; l == nil || *l != rc2SN {
		t.Fatalf("linked %v", l)
	}
	if device(t, e, rcSN).LinkedSN != nil {
		t.Fatal("old rc must have no aircraft")
	}
}

func TestAutoApprove(t *testing.T) {
	e := fleettest.NewEnv()
	res := bind(t, e, rcSN, true)
	if res.Device.Status != domain.StatusActive || res.Device.ApprovedBy == nil || *res.Device.ApprovedBy != fleettest.AdminID {
		t.Fatalf("device %+v", res.Device)
	}
	_, _ = e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN))
	ac := device(t, e, acSN)
	if ac.Status != domain.StatusActive || ac.Capability != domain.CapView {
		t.Fatalf("aircraft %+v", ac)
	}
}

func ptr[T any](v T) *T { return &v }

func TestApproveSetsNameAndCapability(t *testing.T) {
	e := fleettest.NewEnv()
	bind(t, e, rcSN, false)
	_, _ = e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN))

	d, err := e.Svc.Approve(ctx, fleettest.Admin, acSN, usecase.DeviceEdit{
		Callsign: ptr(" Hawk-1 "), Capability: ptr(domain.CapFly),
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != domain.StatusActive || *d.Callsign != "Hawk-1" || d.Capability != domain.CapFly ||
		d.ApprovedAt == nil || !d.Model.Features.FlyTo {
		t.Fatalf("device %+v", d)
	}
	if ok, _ := e.Svc.ActiveDevice(ctx, acSN); !ok {
		t.Fatal("approved aircraft must be active")
	}

	// Already active: approve again is a conflict; edits go through PATCH.
	_, err = e.Svc.Approve(ctx, fleettest.Admin, acSN, usecase.DeviceEdit{})
	wantErr(t, err, domain.ErrBadTransition)

	// Callsigns are unique, case-insensitive.
	_, err = e.Svc.Approve(ctx, fleettest.Admin, rcSN, usecase.DeviceEdit{Callsign: ptr("hawk-1")})
	wantErr(t, err, domain.ErrCallsignTaken)

	// A controller can only be view.
	_, err = e.Svc.Approve(ctx, fleettest.Admin, rcSN, usecase.DeviceEdit{Capability: ptr(domain.CapPayload)})
	wantErr(t, err, domain.ErrInvalid(""))

	if _, err := e.Svc.Approve(ctx, usecase.Actor{}, rcSN, usecase.DeviceEdit{}); !errors.Is(err, usecase.ErrForbidden) {
		t.Fatalf("want forbidden, got %v", err)
	}
}

func TestCapabilityCappedByModel(t *testing.T) {
	e := fleettest.NewEnv()
	bind(t, e, rcSN, false)
	tp := topo(t, acSN)
	tp.SubDevices[0].Type, tp.SubDevices[0].SubType = 250, 9 // not in the table
	_, _ = e.Svc.HandleTopo(ctx, rcSN, tp)

	_, err := e.Svc.Approve(ctx, fleettest.Admin, acSN, usecase.DeviceEdit{Capability: ptr(domain.CapFly)})
	wantErr(t, err, domain.ErrInvalid(""))
	d, err := e.Svc.Approve(ctx, fleettest.Admin, acSN, usecase.DeviceEdit{Capability: ptr(domain.CapView), ModelName: ptr("M999 prototype")})
	if err != nil {
		t.Fatal(err)
	}
	if d.Model.Known || d.Model.MaxCapability != domain.CapView || *d.ModelName != "M999 prototype" {
		t.Fatalf("device %+v", d)
	}
}

func TestSuspendAndReactivateRC(t *testing.T) {
	e := fleettest.NewEnv()
	res := bind(t, e, rcSN, false)
	if _, err := e.Svc.Approve(ctx, fleettest.Admin, rcSN, usecase.DeviceEdit{}); err != nil {
		t.Fatal(err)
	}
	d, err := e.Svc.Suspend(ctx, fleettest.Admin, rcSN)
	if err != nil || d.Status != domain.StatusDisabled {
		t.Fatalf("%+v %v", d, err)
	}
	if !e.MQTT.Users[rcSN].Disabled {
		t.Fatal("mqtt user must be disabled")
	}
	_, err = e.Svc.AuthenticatePilot(ctx, res.Token)
	wantErr(t, err, domain.ErrDeviceDisabled)
	_, err = e.Svc.Bind(ctx, usecase.BindInput{Code: newCode(t, e, false), RCSN: rcSN}, usecase.ClientInfo{IP: "1.1.1.1"})
	wantErr(t, err, domain.ErrDeviceDisabled)

	if _, err := e.Svc.Approve(ctx, fleettest.Admin, rcSN, usecase.DeviceEdit{}); err != nil {
		t.Fatal(err)
	}
	if e.MQTT.Users[rcSN].Disabled {
		t.Fatal("mqtt user must be enabled again")
	}
	if _, err := e.Svc.AuthenticatePilot(ctx, res.Token); err != nil {
		t.Fatalf("token works again after reactivation: %v", err)
	}
}

func TestSuspendBrokerFailureRollsBack(t *testing.T) {
	e := fleettest.NewEnv()
	bind(t, e, rcSN, false)
	e.MQTT.Fail = errors.New("down")
	_, err := e.Svc.Suspend(ctx, fleettest.Admin, rcSN)
	wantErr(t, err, domain.ErrMQTTUnavailable)
	if device(t, e, rcSN).Status != domain.StatusPending {
		t.Fatal("status must be rolled back")
	}
}

func TestRejectRC(t *testing.T) {
	e := fleettest.NewEnv()
	res := bind(t, e, rcSN, false)
	if _, err := e.Svc.Reject(ctx, fleettest.Admin, rcSN); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.MQTT.Users[rcSN]; ok {
		t.Fatal("mqtt user must be deleted")
	}
	_, err := e.Svc.AuthenticatePilot(ctx, res.Token)
	wantErr(t, err, domain.ErrPilotToken)
	if r, _ := e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN)); r.Known {
		t.Fatal("topo from a rejected rc must be ignored")
	}
	_, err = e.Svc.Reject(ctx, fleettest.Admin, rcSN)
	wantErr(t, err, domain.ErrBadTransition)

	// A new code puts it back in the queue.
	res = bind(t, e, rcSN, false)
	if res.Device.Status != domain.StatusPending {
		t.Fatalf("status %s", res.Device.Status)
	}
}

func TestListDevicesFilters(t *testing.T) {
	e := fleettest.NewEnv()
	bind(t, e, rcSN, false)
	_, _ = e.Svc.HandleTopo(ctx, rcSN, topo(t, acSN))
	all, _ := e.Svc.ListDevices(ctx, "", "")
	ac, _ := e.Svc.ListDevices(ctx, domain.KindAircraft, "")
	if len(all) != 2 || len(ac) != 1 || ac[0].Model.Name != "Matrice 4T" {
		t.Fatalf("all %d aircraft %+v", len(all), ac)
	}
	if _, err := e.Svc.ListDevices(ctx, "drone", ""); err == nil {
		t.Fatal("bad kind must fail")
	}
	if _, err := e.Svc.GetDevice(ctx, "nope"); !errors.Is(err, domain.ErrDeviceNotFound) {
		t.Fatal(err)
	}
	links, err := e.Svc.DeviceLinks(ctx, acSN)
	if err != nil || len(links) != 1 {
		t.Fatalf("links %+v %v", links, err)
	}
}

func TestCleanup(t *testing.T) {
	e := fleettest.NewEnv()
	bind(t, e, rcSN, false)
	e.Advance(91 * 24 * time.Hour)
	n, err := e.Svc.Cleanup(ctx)
	if err != nil || n != 2 { // one code, one pilot session
		t.Fatalf("n=%d err=%v", n, err)
	}
}
