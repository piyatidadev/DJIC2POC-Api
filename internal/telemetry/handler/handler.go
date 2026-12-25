// Package handler exposes live telemetry and past flights to the web console:
//
//	POST /api/v1/ws/ticket       access token → one-time ticket (30 s)
//	GET  /api/v1/ws?ticket=…     WebSocket: snapshot, then live/offline events
//	GET  /api/v1/telemetry/latest the same snapshot over plain HTTP
//	GET  /api/v1/flights          past flights, newest first
//	GET  /api/v1/flights/{id}/track one flight's track as GeoJSON
//
// Every role may watch (doc: viewer ดูอย่างเดียว). The WebSocket re-runs the
// auth module's session check every 30 s, so a user who is disabled or whose
// role changes is cut off without waiting for a reconnect.
package handler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/gofiber/contrib/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/rs/zerolog"

	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/middleware"
	"gitlab.com/djic2poc/djic2poc-api/internal/auth/token"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/hub"
)

// Tickets is the one-time ticket store (repository.Tickets).
type Tickets interface {
	Put(ctx context.Context, ticket string, p authdomain.Principal) error
	Take(ctx context.Context, ticket string) (authdomain.Principal, error)
	TTL() time.Duration
}

// Snapshotter returns the current status of every live device.
type Snapshotter interface {
	Snapshot(ctx context.Context) ([]domain.Live, error)
}

type Handler struct {
	snap    Snapshotter
	history History
	hub     *hub.Hub
	tickets Tickets
	issuer  *token.Issuer
	check   token.RevocationCheck // may be nil
	log     zerolog.Logger

	// Controls lists the open control sessions for the snapshot; may be nil.
	Controls func() any
}

func New(snap Snapshotter, hist History, h *hub.Hub, t Tickets, iss *token.Issuer, check token.RevocationCheck, log zerolog.Logger) *Handler {
	return &Handler{snap: snap, history: hist, hub: h, tickets: t, issuer: iss, check: check, log: log}
}

// Timing of the WebSocket. Variables so tests can shorten them.
var (
	pingEvery    = 25 * time.Second
	readTimeout  = 70 * time.Second // > 2 pings
	writeTimeout = 10 * time.Second
	recheckEvery = 30 * time.Second
)

const principalKey = "c2.ws.principal"

var ErrUpgrade = apperr.New(apperr.Invalid, "ws_upgrade_required", "ต้องเชื่อมต่อแบบ WebSocket")

// Close codes sent to the browser (4000–4999 are free for applications).
const (
	CloseSession = 4401 // session ended: get a new token, then a new ticket
	CloseSlow    = 4408 // could not keep up: reconnect for a fresh snapshot
)

func (h *Handler) Register(r fiber.Router) {
	auth := middleware.RequireAuth(h.issuer)
	r.Post("/ws/ticket", auth, h.ticket)
	r.Get("/telemetry/latest", auth, h.latest)
	r.Get("/flights", auth, h.flights)
	r.Get("/flights/:id/track", auth, h.track)
	r.Get("/ws", h.upgrade, websocket.New(h.serve, websocket.Config{
		HandshakeTimeout: 10 * time.Second,
		ReadBufferSize:   1024,
		WriteBufferSize:  16 * 1024,
		// The one-time ticket is the authentication, so the origin does not
		// matter: another site cannot get a ticket without the access token.
		Origins: []string{"*"},
	}))
}

func (h *Handler) ticket(c *fiber.Ctx) error {
	p, _ := middleware.Principal(c)
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	t := base64.RawURLEncoding.EncodeToString(b)
	if err := h.tickets.Put(c.UserContext(), t, p); err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(fiber.Map{"ticket": t, "expires_in": int(h.tickets.TTL().Seconds())})
}

func (h *Handler) latest(c *fiber.Ctx) error {
	items, err := h.snap.Snapshot(c.UserContext())
	if err != nil {
		return err
	}
	return c.JSON(fiber.Map{"items": items})
}

func (h *Handler) upgrade(c *fiber.Ctx) error {
	if !websocket.IsWebSocketUpgrade(c) {
		return ErrUpgrade
	}
	p, err := h.tickets.Take(c.UserContext(), c.Query("ticket")) // domain.ErrTicket
	if err != nil {
		return err
	}
	p.IP = c.IP()
	c.Locals(principalKey, p)
	return c.Next()
}

// wsMsg is a server → browser message.
type wsMsg struct {
	Type  string        `json:"type"` // snapshot | live | offline | control
	SN    string        `json:"sn,omitempty"`
	Data  *domain.Live  `json:"data,omitempty"`
	Items []domain.Live `json:"items,omitempty"`

	Control  any `json:"control,omitempty"`  // control
	Controls any `json:"controls,omitempty"` // snapshot
}

func (h *Handler) serve(conn *websocket.Conn) {
	p, _ := conn.Locals(principalKey).(authdomain.Principal)
	log := h.log.With().Str("user", p.Username).Str("ip", p.IP).Logger()

	// Subscribe before the snapshot so nothing between the two is lost.
	sub := h.hub.Subscribe()
	defer h.hub.Unsubscribe(sub)

	conn.SetReadLimit(1024)
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(readTimeout))
	})
	gone := make(chan struct{})
	go func() { // the browser sends nothing we need; read to see pongs and close
		defer close(gone)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	write := func(m wsMsg) error {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		return conn.WriteMessage(websocket.TextMessage, b)
	}
	closeWith := func(code int, reason string) {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason),
			time.Now().Add(time.Second))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	items, err := h.snap.Snapshot(ctx)
	cancel()
	if err != nil {
		log.Warn().Err(err).Msg("telemetry.ws.snapshot")
		items = nil
	}
	if items == nil {
		items = []domain.Live{}
	}
	first := wsMsg{Type: "snapshot", Items: items}
	if h.Controls != nil {
		first.Controls = h.Controls()
	}
	if err := write(first); err != nil {
		return
	}
	log.Debug().Msg("telemetry.ws.open")

	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	recheck := time.NewTicker(recheckEvery)
	defer recheck.Stop()
	for {
		select {
		case <-gone:
			return
		case e, ok := <-sub.C:
			if !ok {
				closeWith(CloseSlow, "slow consumer")
				return
			}
			if err := write(wsMsg{Type: e.Type, SN: e.SN, Data: e.Live, Control: e.Control}); err != nil {
				return
			}
		case <-ping.C:
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeTimeout)); err != nil {
				return
			}
		case <-recheck.C:
			if h.check == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := h.check(ctx, p)
			cancel()
			if err != nil {
				log.Info().Err(err).Msg("telemetry.ws.session_ended")
				closeWith(CloseSession, "session ended")
				return
			}
		}
	}
}
