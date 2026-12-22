package handler_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/authtest"
	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/fleettest"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/handler"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
)

const rcSN = "5YSZL260021E9E"

type env struct {
	*fleettest.Env
	app    *fiber.App
	issuer *token.Issuer
}

func newEnv() *env {
	e := &env{Env: fleettest.NewEnv(), issuer: token.NewIssuer([]byte(authtest.TestKey), time.Hour, nil)}
	e.app = fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	h := handler.New(e.Svc, e.issuer)
	h.Register(e.app.Group("/api/v1"))
	h.RegisterPilot(e.app.Group("/pilot-api/v1"))
	return e
}

func (e *env) bearer(t *testing.T, role authdomain.Role) string {
	t.Helper()
	tok, _, err := e.issuer.Issue(authdomain.User{ID: fleettest.AdminID, Username: "u-" + string(role), Role: role})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (e *env) do(t *testing.T, method, path, body string, hdr map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := e.app.Test(req, -1)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return res, m
}

func auth(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func TestFleetRoutesNeedLoginAndAdmin(t *testing.T) {
	e := newEnv()
	if r, _ := e.do(t, "GET", "/api/v1/fleet/devices", "", nil); r.StatusCode != 401 {
		t.Fatalf("no token: %d", r.StatusCode)
	}
	viewer := e.bearer(t, authdomain.RoleViewer)
	if r, _ := e.do(t, "GET", "/api/v1/fleet/devices", "", auth(viewer)); r.StatusCode != 200 {
		t.Fatalf("viewer list: %d", r.StatusCode)
	}
	if r, _ := e.do(t, "GET", "/api/v1/fleet/models", "", auth(viewer)); r.StatusCode != 200 {
		t.Fatalf("viewer models: %d", r.StatusCode)
	}
	for _, p := range []struct{ m, path string }{
		{"POST", "/api/v1/fleet/enrollments"},
		{"GET", "/api/v1/fleet/enrollments"},
		{"POST", "/api/v1/fleet/devices/" + rcSN + "/approve"},
		{"POST", "/api/v1/fleet/devices/" + rcSN + "/suspend"},
		{"PATCH", "/api/v1/fleet/devices/" + rcSN},
	} {
		op := e.bearer(t, authdomain.RoleOperator)
		if r, body := e.do(t, p.m, p.path, "", auth(op)); r.StatusCode != 403 {
			t.Errorf("operator %s %s: %d %v", p.m, p.path, r.StatusCode, body)
		}
	}
}

func TestEnrollBindApproveOverHTTP(t *testing.T) {
	e := newEnv()
	admin := auth(e.bearer(t, authdomain.RoleAdmin))

	r, body := e.do(t, "POST", "/api/v1/fleet/enrollments", `{"auto_approve":false}`, admin)
	if r.StatusCode != 201 || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %v", r.StatusCode, body)
	}
	code := body["code"].(string)

	r, body = e.do(t, "POST", "/pilot-api/v1/bind", `{"code":"`+code+`","rc_sn":"`+rcSN+`"}`, nil)
	if r.StatusCode != 200 {
		t.Fatalf("bind: %d %v", r.StatusCode, body)
	}
	tok := body["token"].(string)
	mq := body["mqtt"].(map[string]any)
	if mq["username"] != rcSN || mq["password"] == "" {
		t.Fatalf("mqtt %v", mq)
	}

	r, body = e.do(t, "GET", "/pilot-api/v1/session", "", map[string]string{handler.PilotTokenHeader: tok})
	if r.StatusCode != 200 || body["status"] != "pending" {
		t.Fatalf("session: %d %v", r.StatusCode, body)
	}
	if r, _ = e.do(t, "GET", "/pilot-api/v1/session", "", map[string]string{handler.PilotTokenHeader: "nope"}); r.StatusCode != 401 {
		t.Fatalf("bad token: %d", r.StatusCode)
	}

	r, body = e.do(t, "GET", "/api/v1/fleet/devices?status=pending", "", admin)
	items := body["items"].([]any)
	if r.StatusCode != 200 || len(items) != 1 {
		t.Fatalf("pending list: %d %v", r.StatusCode, body)
	}
	if m := items[0].(map[string]any)["model"].(map[string]any); m["key"] != "2-0-0" {
		t.Fatalf("model before topo: %v", m)
	}

	r, body = e.do(t, "POST", "/api/v1/fleet/devices/"+rcSN+"/approve", `{"callsign":"RC-1"}`, admin)
	if r.StatusCode != 200 || body["status"] != "active" || body["callsign"] != "RC-1" {
		t.Fatalf("approve: %d %v", r.StatusCode, body)
	}
	r, body = e.do(t, "POST", "/api/v1/fleet/devices/"+rcSN+"/approve", "", admin)
	if r.StatusCode != 409 {
		t.Fatalf("approve twice: %d %v", r.StatusCode, body)
	}
	r, body = e.do(t, "PATCH", "/api/v1/fleet/devices/"+rcSN, `{"capability":"fly"}`, admin)
	if r.StatusCode != 400 {
		t.Fatalf("rc fly: %d %v", r.StatusCode, body)
	}
	if r, _ = e.do(t, "GET", "/api/v1/fleet/devices/UNKNOWN123", "", admin); r.StatusCode != 404 {
		t.Fatalf("unknown: %d", r.StatusCode)
	}
}

func TestBindWrongCodeIs401(t *testing.T) {
	e := newEnv()
	r, body := e.do(t, "POST", "/pilot-api/v1/bind", `{"code":"12345","rc_sn":"`+rcSN+`"}`, nil)
	if r.StatusCode != 401 {
		t.Fatalf("%d %v", r.StatusCode, body)
	}
	if body["error"].(map[string]any)["code"] != "enrollment_code_invalid" {
		t.Fatalf("%v", body)
	}
}

// ---------- update_topo over MQTT ----------

type fakePubSub struct {
	mu        sync.Mutex
	h         func(string, []byte)
	published map[string][]byte
	got       chan struct{}
}

func (f *fakePubSub) Subscribe(_ context.Context, _ string, _ byte, h func(string, []byte)) error {
	f.h = h
	return nil
}

func (f *fakePubSub) Publish(_ context.Context, topic string, _ byte, p []byte) error {
	f.mu.Lock()
	f.published[topic] = p
	f.mu.Unlock()
	f.got <- struct{}{}
	return nil
}

func TestTopoListenerRepliesToKnownGateway(t *testing.T) {
	e := newEnv()
	code, _ := e.Svc.CreateEnrollment(context.Background(), fleettest.Admin, false)
	if r, body := e.do(t, "POST", "/pilot-api/v1/bind", `{"code":"`+code.Code+`","rc_sn":"`+rcSN+`"}`, nil); r.StatusCode != 200 {
		t.Fatalf("bind: %d %v", r.StatusCode, body)
	}
	ps := &fakePubSub{published: map[string][]byte{}, got: make(chan struct{}, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := handler.NewTopoListener(e.Svc, ps, zerolog.Nop()).Start(ctx); err != nil {
		t.Fatal(err)
	}

	msg := `{"tid":"t-1","bid":"b-1","timestamp":1,"method":"update_topo","data":{"domain":"2","type":174,"sub_type":0,
		"sub_devices":[{"sn":"1581F6Q8D243100A","domain":"0","type":99,"sub_type":1,"index":"A"}]}}`
	ps.h("sys/product/"+rcSN+"/status", []byte(msg))
	// Unknown gateways and other methods get no reply.
	ps.h("sys/product/UNKNOWN0001/status", []byte(msg))
	ps.h("sys/product/"+rcSN+"/status", []byte(`{"method":"something_else","data":{}}`))

	select {
	case <-ps.got:
	case <-time.After(5 * time.Second):
		t.Fatal("no reply")
	}
	time.Sleep(100 * time.Millisecond)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.published) != 1 {
		t.Fatalf("published %v", ps.published)
	}
	var reply map[string]any
	_ = json.Unmarshal(ps.published["sys/product/"+rcSN+"/status_reply"], &reply)
	if reply["tid"] != "t-1" || reply["bid"] != "b-1" || reply["method"] != "update_topo" ||
		reply["data"].(map[string]any)["result"] != float64(0) {
		t.Fatalf("reply %v", reply)
	}
	d, err := e.Store.GetDevice(context.Background(), "1581F6Q8D243100A", false)
	if err != nil || d.Status != domain.StatusPending {
		t.Fatalf("aircraft %+v %v", d, err)
	}
}
