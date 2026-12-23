// Package fleettest provides in-memory fakes of the fleet repositories for
// unit tests of the usecase and handler layers.
package fleettest

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/auth/authtest"

	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/usecase"
)

type state struct {
	enrollments map[string]domain.Enrollment
	devices     map[string]domain.Device
	links       []domain.GatewayLink
	sessions    map[string]domain.PilotSession
	nextLink    int64
}

func (s state) clone() state {
	c := state{
		enrollments: make(map[string]domain.Enrollment, len(s.enrollments)),
		devices:     make(map[string]domain.Device, len(s.devices)),
		links:       append([]domain.GatewayLink(nil), s.links...),
		sessions:    make(map[string]domain.PilotSession, len(s.sessions)),
		nextLink:    s.nextLink,
	}
	for k, v := range s.enrollments {
		c.enrollments[k] = v
	}
	for k, v := range s.devices {
		c.devices[k] = v
	}
	for k, v := range s.sessions {
		c.sessions[k] = v
	}
	return c
}

// Store is an in-memory usecase.Store. InTx restores the previous state
// when fn fails, like a rolled-back transaction.
type Store struct {
	mu sync.Mutex
	st state
}

func NewStore() *Store {
	return &Store{st: state{
		enrollments: map[string]domain.Enrollment{},
		devices:     map[string]domain.Device{},
		sessions:    map[string]domain.PilotSession{},
	}}
}

var _ usecase.Store = (*Store)(nil)

func (s *Store) InTx(_ context.Context, fn func(usecase.Store) error) error {
	s.mu.Lock()
	snap := s.st.clone()
	s.mu.Unlock()
	if err := fn(s); err != nil {
		s.mu.Lock()
		s.st = snap
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *Store) CreateEnrollment(_ context.Context, e domain.Enrollment) (domain.Enrollment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.st.enrollments {
		if o.UsedAt == nil && bytes.Equal(o.CodeHash, e.CodeHash) {
			return domain.Enrollment{}, usecase.ErrCodeClash
		}
	}
	e.ID = uuid.NewString()
	s.st.enrollments[e.ID] = e
	return e, nil
}

func (s *Store) ListEnrollments(_ context.Context, ws string, since time.Time) ([]domain.Enrollment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.Enrollment{}
	for _, e := range s.st.enrollments {
		if e.WorkspaceID == ws && !e.CreatedAt.Before(since) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *Store) ExpireEnrollment(_ context.Context, ws, id string, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.st.enrollments[id]
	if !ok || e.WorkspaceID != ws || e.UsedAt != nil || !e.ExpiresAt.After(at) {
		return false, nil
	}
	e.ExpiresAt = at
	s.st.enrollments[id] = e
	return true, nil
}

func (s *Store) ConsumeEnrollment(_ context.Context, ws string, hash []byte, rcSN string, at time.Time) (domain.Enrollment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, e := range s.st.enrollments {
		if e.WorkspaceID == ws && bytes.Equal(e.CodeHash, hash) && e.UsedAt == nil && e.ExpiresAt.After(at) {
			sn := rcSN
			e.UsedAt, e.UsedByRCSN = &at, &sn
			s.st.enrollments[id] = e
			return e, nil
		}
	}
	return domain.Enrollment{}, domain.ErrCodeInvalid
}

func (s *Store) LastEnrollmentForRC(_ context.Context, rcSN string) (domain.Enrollment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var best *domain.Enrollment
	for _, e := range s.st.enrollments {
		if e.UsedByRCSN != nil && *e.UsedByRCSN == rcSN && (best == nil || e.UsedAt.After(*best.UsedAt)) {
			e := e
			best = &e
		}
	}
	if best == nil {
		return domain.Enrollment{}, domain.ErrEnrollmentNotFound
	}
	return *best, nil
}

func (s *Store) withLink(d domain.Device) domain.Device {
	d.LinkedSN = nil
	for _, l := range s.st.links {
		if l.UnlinkedAt != nil {
			continue
		}
		switch d.SN {
		case l.RCSN:
			v := l.AircraftSN
			d.LinkedSN = &v
		case l.AircraftSN:
			v := l.RCSN
			d.LinkedSN = &v
		}
	}
	return d
}

func (s *Store) GetDevice(_ context.Context, sn string, _ bool) (domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.st.devices[sn]
	if !ok {
		return domain.Device{}, domain.ErrDeviceNotFound
	}
	return s.withLink(d), nil
}

func (s *Store) ListDevices(_ context.Context, f domain.DeviceFilter) ([]domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.Device{}
	for _, d := range s.st.devices {
		if (f.WorkspaceID == "" || d.WorkspaceID == f.WorkspaceID) &&
			(f.Kind == "" || d.Kind == f.Kind) && (f.Status == "" || d.Status == f.Status) {
			out = append(out, s.withLink(d))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SN < out[j].SN })
	return out, nil
}

func (s *Store) callsignTaken(d domain.Device) bool {
	if d.Callsign == nil {
		return false
	}
	for _, o := range s.st.devices {
		if o.SN != d.SN && o.WorkspaceID == d.WorkspaceID && o.Callsign != nil &&
			strings.EqualFold(*o.Callsign, *d.Callsign) {
			return true
		}
	}
	return false
}

func (s *Store) InsertDevice(_ context.Context, d domain.Device) (domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.st.devices[d.SN]; ok {
		return domain.Device{}, errors.New("duplicate sn")
	}
	if s.callsignTaken(d) {
		return domain.Device{}, domain.ErrCallsignTaken
	}
	if d.Kind == domain.KindRC && d.Capability != domain.CapView {
		return domain.Device{}, errors.New("device_rc_view_only")
	}
	d.CreatedAt, d.UpdatedAt = time.Now(), time.Now()
	s.st.devices[d.SN] = d
	return s.withLink(d), nil
}

func (s *Store) UpdateDevice(_ context.Context, d domain.Device) (domain.Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.st.devices[d.SN]
	if !ok {
		return domain.Device{}, domain.ErrDeviceNotFound
	}
	if s.callsignTaken(d) {
		return domain.Device{}, domain.ErrCallsignTaken
	}
	if d.Kind == domain.KindRC && d.Capability != domain.CapView {
		return domain.Device{}, errors.New("device_rc_view_only")
	}
	d.CreatedAt, d.UpdatedAt, d.Kind, d.WorkspaceID = old.CreatedAt, time.Now(), old.Kind, old.WorkspaceID
	s.st.devices[d.SN] = d
	return s.withLink(d), nil
}

func (s *Store) MarkSeen(_ context.Context, sn string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.st.devices[sn]; ok && (d.LastSeenAt == nil || d.LastSeenAt.Before(at)) {
		d.LastSeenAt = &at
		s.st.devices[sn] = d
	}
	return nil
}

func (s *Store) activeLink(match func(domain.GatewayLink) bool) *domain.GatewayLink {
	for _, l := range s.st.links {
		if l.UnlinkedAt == nil && match(l) {
			l := l
			return &l
		}
	}
	return nil
}

func (s *Store) ActiveLinkByRC(_ context.Context, rcSN string) (*domain.GatewayLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLink(func(l domain.GatewayLink) bool { return l.RCSN == rcSN }), nil
}

func (s *Store) ActiveLinkByAircraft(_ context.Context, sn string) (*domain.GatewayLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLink(func(l domain.GatewayLink) bool { return l.AircraftSN == sn }), nil
}

func (s *Store) OpenLink(_ context.Context, rcSN, aircraftSN string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeLink(func(l domain.GatewayLink) bool { return l.RCSN == rcSN || l.AircraftSN == aircraftSN }) != nil {
		return errors.New("gateway_link_active unique violation")
	}
	s.st.nextLink++
	s.st.links = append(s.st.links, domain.GatewayLink{ID: s.st.nextLink, RCSN: rcSN, AircraftSN: aircraftSN, LinkedAt: at})
	return nil
}

func (s *Store) CloseLink(_ context.Context, id int64, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, l := range s.st.links {
		if l.ID == id && l.UnlinkedAt == nil {
			s.st.links[i].UnlinkedAt = &at
		}
	}
	return nil
}

func (s *Store) ListLinks(_ context.Context, sn string, limit int) ([]domain.GatewayLink, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.GatewayLink{}
	for i := len(s.st.links) - 1; i >= 0 && len(out) < limit; i-- {
		if l := s.st.links[i]; l.RCSN == sn || l.AircraftSN == sn {
			out = append(out, l)
		}
	}
	return out, nil
}

// Links returns every gateway_link row, oldest first.
func (s *Store) Links() []domain.GatewayLink {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.GatewayLink(nil), s.st.links...)
}

func (s *Store) CreatePilotSession(_ context.Context, p domain.PilotSession) (domain.PilotSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.ID = uuid.NewString()
	s.st.sessions[p.ID] = p
	return p, nil
}

func (s *Store) GetPilotSession(_ context.Context, hash []byte) (domain.PilotSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.st.sessions {
		if bytes.Equal(p.TokenHash, hash) {
			return p, nil
		}
	}
	return domain.PilotSession{}, domain.ErrPilotToken
}

func (s *Store) RevokePilotSessions(_ context.Context, rcSN string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.st.sessions {
		if p.RCSN == rcSN && p.RevokedAt == nil {
			p.RevokedAt = &at
			s.st.sessions[id] = p
		}
	}
	return nil
}

func (s *Store) DeleteOld(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for id, p := range s.st.sessions {
		if p.CreatedAt.Before(before) {
			delete(s.st.sessions, id)
			n++
		}
	}
	for id, e := range s.st.enrollments {
		if e.CreatedAt.Before(before) {
			delete(s.st.enrollments, id)
			n++
		}
	}
	return n, nil
}

// MQTT records the broker calls and can be told to fail.
type MQTT struct {
	mu       sync.Mutex
	Users    map[string]MQTTUser        // by username
	Aircraft map[string]map[string]bool // rc SN → aircraft SNs it may publish for
	Fail     error
	Calls    []string
}

type MQTTUser struct {
	Password string
	Disabled bool
}

func NewMQTT() *MQTT {
	return &MQTT{Users: map[string]MQTTUser{}, Aircraft: map[string]map[string]bool{}}
}

var _ usecase.MQTTUsers = (*MQTT)(nil)

func (m *MQTT) call(name string) error {
	m.Calls = append(m.Calls, name)
	return m.Fail
}

func (m *MQTT) Upsert(_ context.Context, u, pw string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("upsert " + u); err != nil {
		return err
	}
	m.Users[u] = MQTTUser{Password: pw}
	return nil
}

func (m *MQTT) Disable(_ context.Context, u string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("disable " + u); err != nil {
		return err
	}
	if x, ok := m.Users[u]; ok {
		x.Disabled = true
		m.Users[u] = x
	}
	return nil
}

func (m *MQTT) Enable(_ context.Context, u string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("enable " + u); err != nil {
		return err
	}
	if x, ok := m.Users[u]; ok {
		x.Disabled = false
		m.Users[u] = x
	}
	return nil
}

func (m *MQTT) Delete(_ context.Context, u string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("delete " + u); err != nil {
		return err
	}
	delete(m.Users, u)
	delete(m.Aircraft, u)
	return nil
}

func (m *MQTT) AllowAircraft(_ context.Context, rc, ac string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Aircraft[rc][ac] {
		return nil // no broker call, like DynSec
	}
	if err := m.call("allow " + rc + "=" + ac); err != nil {
		return err
	}
	if m.Aircraft[rc] == nil {
		m.Aircraft[rc] = map[string]bool{}
	}
	m.Aircraft[rc][ac] = true
	return nil
}

func (m *MQTT) RevokeAircraft(_ context.Context, rc, ac string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("revoke " + rc + "=" + ac); err != nil {
		return err
	}
	delete(m.Aircraft[rc], ac)
	return nil
}

// Limiter is an in-memory usecase.Limiter.
type Limiter struct {
	mu    sync.Mutex
	Max   int
	fails map[string]int
}

func NewLimiter(maxFail int) *Limiter { return &Limiter{Max: maxFail, fails: map[string]int{}} }

func (l *Limiter) Locked(_ context.Context, key string) (bool, time.Duration, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails[key] >= l.Max {
		return true, time.Minute, nil
	}
	return false, 0, nil
}

func (l *Limiter) Fail(_ context.Context, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[key]++
	return nil
}

func (l *Limiter) Reset(_ context.Context, key string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
	return nil
}

// Env bundles a Service wired to fakes and a controllable clock.
type Env struct {
	Svc     *usecase.Service
	Store   *Store
	MQTT    *MQTT
	Limiter *Limiter
	Audit   *authtest.Audit
	Now     time.Time
}

func (e *Env) Advance(d time.Duration) { e.Now = e.Now.Add(d) }

const (
	WorkspaceID = "f307e8fb-6498-4ec8-a119-90bb831ce5fd"
	AdminID     = "11111111-1111-1111-1111-111111111111"
)

// Admin is the actor admin calls use.
var Admin = usecase.Actor{UserID: AdminID, Username: "admin", IP: "10.0.0.1", Admin: true}

func NewEnv() *Env {
	e := &Env{
		Store:   NewStore(),
		MQTT:    NewMQTT(),
		Limiter: NewLimiter(3),
		Audit:   &authtest.Audit{},
		Now:     time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC),
	}
	e.Svc = usecase.New(usecase.Deps{
		Store: e.Store, MQTT: e.MQTT, Limiter: e.Limiter, Audit: e.Audit,
		Log: zerolog.Nop(), Now: func() time.Time { return e.Now },
		WorkspaceID: WorkspaceID, APIHost: "https://c2.test", MQTTHost: "ssl://c2.test:8883",
	})
	return e
}
