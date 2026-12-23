package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	fws "github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/httpx"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/hub"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/repository"
)

type snap struct{ items []domain.Live }

func (s snap) Snapshot(context.Context) ([]domain.Live, error) { return s.items, nil }

type rig struct {
	app     *fiber.App
	addr    string
	hub     *hub.Hub
	history fakeHistory
	issuer  *token.Issuer
	revoke  atomic.Bool
}

func newRig(t *testing.T) *rig {
	t.Helper()
	mr := miniredis.RunT(t)
	r := &rig{hub: hub.New(16), issuer: token.NewIssuer([]byte("0123456789abcdef0123456789abcdef"), 15*time.Minute, nil)}
	lat := 13.7
	check := func(context.Context, authdomain.Principal) error {
		if r.revoke.Load() {
			return errors.New("revoked")
		}
		return nil
	}
	h := New(snap{items: []domain.Live{{SN: "AIRCRAFT0001", Lat: &lat, Online: true}}}, &r.history, r.hub,
		repository.NewTickets(redis.NewClient(&redis.Options{Addr: mr.Addr()}), 30*time.Second), r.issuer, check, zerolog.Nop())
	r.app = fiber.New(fiber.Config{ErrorHandler: httpx.ErrorHandler(zerolog.Nop())})
	h.Register(r.app.Group("/api/v1"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = ln.Addr().String()
	go func() { _ = r.app.Listener(ln) }()
	t.Cleanup(func() { _ = r.app.Shutdown() })
	return r
}

func (r *rig) ticket(t *testing.T) string {
	t.Helper()
	tok, _, err := r.issuer.Issue(authdomain.User{ID: "u1", Username: "viewer1", Role: authdomain.RoleViewer})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/ws/ticket", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := r.app.Test(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("ticket: %v %v", err, res.StatusCode)
	}
	var body struct {
		Ticket    string `json:"ticket"`
		ExpiresIn int    `json:"expires_in"`
	}
	_ = json.NewDecoder(res.Body).Decode(&body)
	if body.Ticket == "" || body.ExpiresIn != 30 {
		t.Fatalf("ticket body %+v", body)
	}
	return body.Ticket
}

func (r *rig) dial(ticket string) (*fws.Conn, *http.Response, error) {
	return fws.DefaultDialer.Dial("ws://"+r.addr+"/api/v1/ws?ticket="+ticket, nil)
}

func readMsg(t *testing.T, c *fws.Conn) wsMsg {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var m wsMsg
	if err := c.ReadJSON(&m); err != nil {
		t.Fatalf("read: %v", err)
	}
	return m
}

func TestTicketNeedsAuth(t *testing.T) {
	r := newRig(t)
	res, _ := r.app.Test(httptest.NewRequest(http.MethodPost, "/api/v1/ws/ticket", nil))
	if res.StatusCode != 401 {
		t.Fatalf("status %d", res.StatusCode)
	}
}

func TestWebSocketFlow(t *testing.T) {
	r := newRig(t)
	tk := r.ticket(t)
	c, _, err := r.dial(tk)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := readMsg(t, c)
	if m.Type != "snapshot" || len(m.Items) != 1 || m.Items[0].SN != "AIRCRAFT0001" {
		t.Fatalf("snapshot %+v", m)
	}
	// Wait until the handler has subscribed (it did before sending the snapshot).
	h := 2.5
	r.hub.Publish(domain.Event{Type: "live", SN: "AIRCRAFT0001", Live: &domain.Live{SN: "AIRCRAFT0001", Height: &h}})
	m = readMsg(t, c)
	if m.Type != "live" || m.Data == nil || *m.Data.Height != 2.5 {
		t.Fatalf("live %+v", m)
	}
	r.hub.Publish(domain.Event{Type: "offline", SN: "AIRCRAFT0001"})
	if m = readMsg(t, c); m.Type != "offline" || m.SN != "AIRCRAFT0001" {
		t.Fatalf("offline %+v", m)
	}

	// The ticket was used up.
	if _, res, err := r.dial(tk); err == nil || res == nil || res.StatusCode != 401 {
		t.Fatalf("reused ticket accepted: %v", err)
	}
	if _, res, err := r.dial("nope"); err == nil || res.StatusCode != 401 {
		t.Fatalf("bad ticket accepted: %v", err)
	}
}

func TestWebSocketSessionRecheck(t *testing.T) {
	old := recheckEvery
	recheckEvery = 50 * time.Millisecond
	defer func() { recheckEvery = old }()
	r := newRig(t)
	c, _, err := r.dial(r.ticket(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	readMsg(t, c)
	r.revoke.Store(true)
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err = c.ReadMessage()
	var ce *fws.CloseError
	if !errors.As(err, &ce) || ce.Code != CloseSession {
		t.Fatalf("want close %d, got %v", CloseSession, err)
	}
}

func TestPlainGetIsRejected(t *testing.T) {
	r := newRig(t)
	res, _ := r.app.Test(httptest.NewRequest(http.MethodGet, "/api/v1/ws?ticket=x", nil))
	if res.StatusCode != 400 {
		t.Fatalf("status %d", res.StatusCode)
	}
	b := new(strings.Builder)
	buf := make([]byte, 512)
	n, _ := res.Body.Read(buf)
	b.Write(buf[:n])
	if !strings.Contains(b.String(), "ws_upgrade_required") {
		t.Fatalf("body %s", b.String())
	}
}
