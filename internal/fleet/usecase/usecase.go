// Package usecase implements fleet registration: pairing codes, Pilot 2 bind,
// device approval and the controller–aircraft topology from update_topo.
//
// Flow (doc: ลงทะเบียน fleet):
//  1. An admin creates a 6-digit code (CreateEnrollment, valid 15 minutes).
//  2. The Pilot 2 H5 page posts the code with the controller SN (Bind). The
//     controller becomes a pending device, gets an X-Auth-Token and its own
//     MQTT user (username = SN) through Mosquitto dynamic security.
//  3. Pilot 2 connects to MQTT and sends update_topo (HandleTopo). Its
//     aircraft is added as pending and linked to the controller.
//  4. An admin names the devices, confirms the model and approves them.
//     Only then does other modules' data for those SNs reach users
//     (ActiveDevice).
package usecase

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/audit"
	"gitlab.com/djic2poc/djic2poc-api/internal/fleet/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

// Store is the fleet module's storage. InTx runs fn with a Store bound to one
// database transaction; every multi-row change goes through it.
type Store interface {
	InTx(ctx context.Context, fn func(Store) error) error

	CreateEnrollment(ctx context.Context, e domain.Enrollment) (domain.Enrollment, error) // ErrCodeClash when an unused code has the same hash
	ListEnrollments(ctx context.Context, workspaceID string, since time.Time) ([]domain.Enrollment, error)
	// ExpireEnrollment ends an unused, unexpired code now and reports whether
	// there was one.
	ExpireEnrollment(ctx context.Context, workspaceID, id string, at time.Time) (bool, error)
	// ConsumeEnrollment marks the unused, unexpired code with this hash as
	// used by rcSN, atomically, or returns ErrCodeInvalid.
	ConsumeEnrollment(ctx context.Context, workspaceID string, codeHash []byte, rcSN string, at time.Time) (domain.Enrollment, error)
	// LastEnrollmentForRC returns the newest code used by rcSN, or
	// ErrEnrollmentNotFound.
	LastEnrollmentForRC(ctx context.Context, rcSN string) (domain.Enrollment, error)

	// GetDevice returns ErrDeviceNotFound. forUpdate locks the row until the
	// transaction ends (ignored outside InTx).
	GetDevice(ctx context.Context, sn string, forUpdate bool) (domain.Device, error)
	ListDevices(ctx context.Context, f domain.DeviceFilter) ([]domain.Device, error)
	InsertDevice(ctx context.Context, d domain.Device) (domain.Device, error)
	// UpdateDevice writes every mutable column of d. ErrCallsignTaken.
	UpdateDevice(ctx context.Context, d domain.Device) (domain.Device, error)
	// MarkSeen moves last_seen_at forward to at, never back.
	MarkSeen(ctx context.Context, sn string, at time.Time) error

	ActiveLinkByRC(ctx context.Context, rcSN string) (*domain.GatewayLink, error)
	ActiveLinkByAircraft(ctx context.Context, aircraftSN string) (*domain.GatewayLink, error)
	OpenLink(ctx context.Context, rcSN, aircraftSN string, at time.Time) error
	CloseLink(ctx context.Context, id int64, at time.Time) error
	ListLinks(ctx context.Context, sn string, limit int) ([]domain.GatewayLink, error)

	CreatePilotSession(ctx context.Context, s domain.PilotSession) (domain.PilotSession, error)
	GetPilotSession(ctx context.Context, tokenHash []byte) (domain.PilotSession, error) // ErrPilotToken
	RevokePilotSessions(ctx context.Context, rcSN string, at time.Time) error

	// DeleteOld removes codes and pilot sessions created before the cutoff
	// (doc: 90 days).
	DeleteOld(ctx context.Context, before time.Time) (int64, error)
}

// MQTTUsers manages the per-controller MQTT users in Mosquitto (dynamic
// security). Every method is idempotent.
//
// Mosquitto disconnects a client whenever its password, roles or role ACLs
// change, so the fleet only touches the broker when something really
// changed: aircraft permissions are added once per controller–aircraft pair
// and kept across power cycles.
type MQTTUsers interface {
	// Upsert creates the user or, if it exists, sets its password and
	// enables it. The user may only use its own gateway topics.
	Upsert(ctx context.Context, username, password string) error
	Disable(ctx context.Context, username string) error // also disconnects it
	Enable(ctx context.Context, username string) error
	Delete(ctx context.Context, username string) error
	// AllowAircraft lets the controller publish the osd/state topics of
	// aircraftSN (Pilot 2 publishes them for its aircraft). A no-op when
	// already allowed.
	AllowAircraft(ctx context.Context, rcSN, aircraftSN string) error
	// RevokeAircraft takes that permission away again.
	RevokeAircraft(ctx context.Context, rcSN, aircraftSN string) error
}

// Limiter blocks an IP after too many wrong pairing codes.
type Limiter interface {
	Locked(ctx context.Context, key string) (bool, time.Duration, error)
	Fail(ctx context.Context, key string) error
	Reset(ctx context.Context, key string) error
}

type Deps struct {
	Store   Store
	MQTT    MQTTUsers
	Limiter Limiter
	Audit   audit.Recorder
	Log     zerolog.Logger
	Now     func() time.Time

	WorkspaceID string // fixed workspace of the POC (ADR-6)
	APIHost     string // https://host that Pilot 2 calls (api component)
	MQTTHost    string // broker URL for Pilot 2's thing component, e.g. ssl://host:8883
	CodeTTL     time.Duration
	PilotTTL    time.Duration
}

type Service struct{ Deps }

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.CodeTTL <= 0 {
		d.CodeTTL = 15 * time.Minute
	}
	if d.PilotTTL <= 0 {
		d.PilotTTL = 24 * time.Hour
	}
	return &Service{Deps: d}
}

// Actor is the web user calling a fleet usecase, from the access token.
type Actor struct {
	UserID   string
	Username string
	IP       string
	Admin    bool
}

// ClientInfo describes the Pilot 2 H5 caller.
type ClientInfo struct{ IP string }

// ErrCodeClash is returned by Store.CreateEnrollment when another unused code
// has the same value; CreateEnrollment then draws a new one.
var ErrCodeClash = errors.New("enrollment code clash")

const (
	retention     = 90 * 24 * time.Hour
	listCodesDays = 7
	maxCallsign   = 32
	maxModelName  = 64
)

var codeRe = regexp.MustCompile(`^[0-9]{6}$`)

func hashSecret(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func newCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func randomToken(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (s *Service) record(ctx context.Context, e audit.Entry) {
	if err := s.Audit.Record(ctx, e); err != nil {
		s.Log.Error().Err(err).Str("action", e.Action).Msg("audit write failed")
	}
}

// ErrForbidden matches the auth module's code so the console handles both
// the same way.
var ErrForbidden = apperr.New(apperr.Forbidden, "forbidden", "บทบาทของคุณไม่มีสิทธิ์ทำรายการนี้")

// requireAdmin repeats the route's role check inside the usecase (doc: ตรวจ
// 2 ชั้นที่ server).
func requireAdmin(a Actor) error {
	if !a.Admin {
		return ErrForbidden
	}
	return nil
}

// ---------- pairing codes ----------

// EnrollmentCode is returned once, when the code is created: the plain code
// is never stored.
type EnrollmentCode struct {
	domain.Enrollment
	Code string `json:"code"`
}

// EnrollmentView adds the derived state for the list screen.
type EnrollmentView struct {
	domain.Enrollment
	State string `json:"state"`
}

func (s *Service) CreateEnrollment(ctx context.Context, a Actor, autoApprove bool) (EnrollmentCode, error) {
	if err := requireAdmin(a); err != nil {
		return EnrollmentCode{}, err
	}
	now := s.Now()
	for range 5 {
		code, err := newCode()
		if err != nil {
			return EnrollmentCode{}, err
		}
		e, err := s.Store.CreateEnrollment(ctx, domain.Enrollment{
			WorkspaceID: s.WorkspaceID,
			CodeHash:    hashSecret(code),
			AutoApprove: autoApprove,
			CreatedBy:   a.UserID,
			CreatedAt:   now,
			ExpiresAt:   now.Add(s.CodeTTL),
		})
		if errors.Is(err, ErrCodeClash) {
			continue
		}
		if err != nil {
			return EnrollmentCode{}, err
		}
		s.record(ctx, audit.Entry{UserID: a.UserID, Username: a.Username, Action: audit.ActionEnrollmentCreate,
			Target: e.ID, Detail: map[string]any{"auto_approve": autoApprove, "expires_at": e.ExpiresAt}, IP: a.IP})
		return EnrollmentCode{Enrollment: e, Code: code}, nil
	}
	return EnrollmentCode{}, errors.New("could not draw an unused enrollment code")
}

func (s *Service) ListEnrollments(ctx context.Context, a Actor) ([]EnrollmentView, error) {
	if err := requireAdmin(a); err != nil {
		return nil, err
	}
	now := s.Now()
	es, err := s.Store.ListEnrollments(ctx, s.WorkspaceID, now.AddDate(0, 0, -listCodesDays))
	if err != nil {
		return nil, err
	}
	out := make([]EnrollmentView, 0, len(es))
	for _, e := range es {
		out = append(out, EnrollmentView{Enrollment: e, State: e.State(now)})
	}
	return out, nil
}

// RevokeEnrollment ends an unused code before it expires.
func (s *Service) RevokeEnrollment(ctx context.Context, a Actor, id string) error {
	if err := requireAdmin(a); err != nil {
		return err
	}
	ok, err := s.Store.ExpireEnrollment(ctx, s.WorkspaceID, id, s.Now())
	if err != nil {
		return err
	}
	if !ok {
		return domain.ErrEnrollmentNotFound
	}
	s.record(ctx, audit.Entry{UserID: a.UserID, Username: a.Username, Action: audit.ActionEnrollmentRevoke, Target: id, IP: a.IP})
	return nil
}

// ---------- Pilot 2 bind ----------

type BindInput struct {
	Code       string `json:"code"`
	RCSN       string `json:"rc_sn"`
	AircraftSN string `json:"aircraft_sn"` // optional, informative; update_topo is authoritative
}

// BindResult carries what the H5 page passes to Pilot 2's JSBridge:
// the api component (host + token) and the thing component (MQTT).
type BindResult struct {
	WorkspaceID string        `json:"workspace_id"`
	Token       string        `json:"token"` // X-Auth-Token
	ExpiresAt   time.Time     `json:"expires_at"`
	APIHost     string        `json:"api_host"`
	MQTT        MQTTLogin     `json:"mqtt"`
	Device      domain.Device `json:"device"`
}

type MQTTLogin struct {
	Host     string `json:"host"`
	Username string `json:"username"`
	Password string `json:"password"`
}

func bindLimiterKey(ip string) string { return "bind:" + ip }

func (s *Service) Bind(ctx context.Context, in BindInput, ci ClientInfo) (BindResult, error) {
	key := bindLimiterKey(ci.IP)
	locked, retry, err := s.Limiter.Locked(ctx, key)
	if err != nil {
		return BindResult{}, err
	}
	if locked {
		return BindResult{}, domain.ErrBindLocked(retry)
	}

	in.Code = strings.TrimSpace(in.Code)
	in.RCSN = strings.TrimSpace(in.RCSN)
	in.AircraftSN = strings.TrimSpace(in.AircraftSN)
	if !domain.SNPattern.MatchString(in.RCSN) {
		return BindResult{}, domain.ErrInvalid("SN ของรีโมตไม่ถูกต้อง")
	}
	if in.AircraftSN != "" && !domain.SNPattern.MatchString(in.AircraftSN) {
		return BindResult{}, domain.ErrInvalid("SN ของโดรนไม่ถูกต้อง")
	}
	if !codeRe.MatchString(in.Code) {
		return BindResult{}, s.bindFailed(ctx, key, in, ci, "bad_format")
	}

	now := s.Now()
	token, err := randomToken(32)
	if err != nil {
		return BindResult{}, err
	}
	mqttPass, err := randomToken(24)
	if err != nil {
		return BindResult{}, err
	}

	var res BindResult
	err = s.Store.InTx(ctx, func(st Store) error {
		e, err := st.ConsumeEnrollment(ctx, s.WorkspaceID, hashSecret(in.Code), in.RCSN, now)
		if err != nil {
			return err
		}
		dev, err := s.bindDevice(ctx, st, in.RCSN, e, now)
		if err != nil {
			return err
		}
		if err := st.RevokePilotSessions(ctx, in.RCSN, now); err != nil {
			return err
		}
		ps, err := st.CreatePilotSession(ctx, domain.PilotSession{
			RCSN: in.RCSN, TokenHash: hashSecret(token), MQTTUsername: in.RCSN,
			CreatedAt: now, ExpiresAt: now.Add(s.PilotTTL),
		})
		if err != nil {
			return err
		}
		// Last, so a broker failure rolls the code and session back and the
		// pilot can simply try again with the same code.
		err = s.MQTT.Upsert(ctx, in.RCSN, mqttPass)
		if err == nil && in.AircraftSN != "" {
			// Granted now, while the pilot is not connected yet, so the first
			// update_topo does not have to disconnect it.
			err = s.MQTT.AllowAircraft(ctx, in.RCSN, in.AircraftSN)
		}
		if err != nil {
			s.Log.Error().Err(err).Str("rc_sn", in.RCSN).Msg("fleet.bind.mqtt_failed")
			return domain.ErrMQTTUnavailable
		}
		res = BindResult{
			WorkspaceID: s.WorkspaceID, Token: token, ExpiresAt: ps.ExpiresAt, APIHost: s.APIHost,
			MQTT:   MQTTLogin{Host: s.MQTTHost, Username: in.RCSN, Password: mqttPass},
			Device: dev,
		}
		return nil
	})
	if errors.Is(err, domain.ErrCodeInvalid) {
		return BindResult{}, s.bindFailed(ctx, key, in, ci, "wrong_or_expired")
	}
	if err != nil {
		return BindResult{}, err
	}
	if err := s.Limiter.Reset(ctx, key); err != nil {
		s.Log.Warn().Err(err).Msg("reset bind limiter")
	}
	s.record(ctx, audit.Entry{Action: audit.ActionBind, Target: in.RCSN, IP: ci.IP,
		Detail: map[string]any{"aircraft_sn": in.AircraftSN, "status": res.Device.Status}})
	return res, nil
}

// bindDevice creates or refreshes the controller row for a bind.
func (s *Service) bindDevice(ctx context.Context, st Store, sn string, e domain.Enrollment, now time.Time) (domain.Device, error) {
	d, err := st.GetDevice(ctx, sn, true)
	if errors.Is(err, domain.ErrDeviceNotFound) {
		d = domain.Device{
			SN: sn, WorkspaceID: e.WorkspaceID, Kind: domain.KindRC,
			// Real model values arrive with the first update_topo.
			Domain: domain.DomainRC, Type: 0, SubType: 0,
			Status: domain.StatusPending, Capability: domain.CapView,
		}
		if e.AutoApprove {
			approve(&d, e.CreatedBy, now)
		}
		return st.InsertDevice(ctx, d)
	}
	if err != nil {
		return domain.Device{}, err
	}
	if d.Kind != domain.KindRC {
		return domain.Device{}, domain.ErrInvalid("SN นี้ลงทะเบียนเป็นโดรน ไม่ใช่รีโมต")
	}
	switch d.Status {
	case domain.StatusDisabled:
		return domain.Device{}, domain.ErrDeviceDisabled
	case domain.StatusRejected:
		// A new code from an admin is a new request.
		d.Status, d.ApprovedBy, d.ApprovedAt = domain.StatusPending, nil, nil
	}
	if e.AutoApprove && d.Status == domain.StatusPending {
		approve(&d, e.CreatedBy, now)
	}
	return st.UpdateDevice(ctx, d)
}

func approve(d *domain.Device, by string, at time.Time) {
	d.Status = domain.StatusActive
	d.ApprovedBy = &by
	d.ApprovedAt = &at
}

func (s *Service) bindFailed(ctx context.Context, key string, in BindInput, ci ClientInfo, reason string) error {
	if err := s.Limiter.Fail(ctx, key); err != nil {
		s.Log.Warn().Err(err).Msg("bind limiter")
	}
	s.record(ctx, audit.Entry{Action: audit.ActionBindFailed, Target: in.RCSN, IP: ci.IP,
		Detail: map[string]any{"reason": reason}})
	return domain.ErrCodeInvalid
}

// AuthenticatePilot checks an X-Auth-Token from Pilot 2.
func (s *Service) AuthenticatePilot(ctx context.Context, raw string) (domain.PilotPrincipal, error) {
	if raw == "" || len(raw) > 128 {
		return domain.PilotPrincipal{}, domain.ErrPilotToken
	}
	ps, err := s.Store.GetPilotSession(ctx, hashSecret(raw))
	if err != nil {
		return domain.PilotPrincipal{}, err
	}
	if ps.RevokedAt != nil || !s.Now().Before(ps.ExpiresAt) {
		return domain.PilotPrincipal{}, domain.ErrPilotToken
	}
	d, err := s.Store.GetDevice(ctx, ps.RCSN, false)
	if errors.Is(err, domain.ErrDeviceNotFound) {
		return domain.PilotPrincipal{}, domain.ErrPilotToken
	}
	if err != nil {
		return domain.PilotPrincipal{}, err
	}
	switch d.Status {
	case domain.StatusRejected:
		return domain.PilotPrincipal{}, domain.ErrPilotToken
	case domain.StatusDisabled:
		return domain.PilotPrincipal{}, domain.ErrDeviceDisabled
	}
	return domain.PilotPrincipal{SessionID: ps.ID, RCSN: d.SN, WorkspaceID: d.WorkspaceID, Status: d.Status}, nil
}

// ---------- devices ----------

// DeviceView is a device plus its capability-table row.
type DeviceView struct {
	domain.Device
	Model domain.Model `json:"model"`
}

func view(d domain.Device) DeviceView {
	return DeviceView{Device: d, Model: domain.LookupModel(d.Domain, d.Type, d.SubType)}
}

// ListDevices is open to every role; the caller's role was checked by the
// route.
func (s *Service) ListDevices(ctx context.Context, kind domain.Kind, status domain.Status) ([]DeviceView, error) {
	if kind != "" && kind != domain.KindAircraft && kind != domain.KindRC {
		return nil, domain.ErrInvalid("kind ต้องเป็น aircraft หรือ rc")
	}
	if status != "" && !status.Valid() {
		return nil, domain.ErrInvalid("status ไม่ถูกต้อง")
	}
	ds, err := s.Store.ListDevices(ctx, domain.DeviceFilter{WorkspaceID: s.WorkspaceID, Kind: kind, Status: status})
	if err != nil {
		return nil, err
	}
	out := make([]DeviceView, 0, len(ds))
	for _, d := range ds {
		out = append(out, view(d))
	}
	return out, nil
}

func (s *Service) GetDevice(ctx context.Context, sn string) (DeviceView, error) {
	d, err := s.getInWorkspace(ctx, s.Store, sn, false)
	if err != nil {
		return DeviceView{}, err
	}
	return view(d), nil
}

// MarkSeen records when telemetry last heard the device.
func (s *Service) MarkSeen(ctx context.Context, sn string, at time.Time) error {
	return s.Store.MarkSeen(ctx, sn, at)
}

// DeviceLinks returns the device's controller–aircraft pairing history.
func (s *Service) DeviceLinks(ctx context.Context, sn string) ([]domain.GatewayLink, error) {
	if _, err := s.getInWorkspace(ctx, s.Store, sn, false); err != nil {
		return nil, err
	}
	return s.Store.ListLinks(ctx, sn, 50)
}

func (s *Service) getInWorkspace(ctx context.Context, st Store, sn string, forUpdate bool) (domain.Device, error) {
	if !domain.SNPattern.MatchString(sn) {
		return domain.Device{}, domain.ErrDeviceNotFound
	}
	d, err := st.GetDevice(ctx, sn, forUpdate)
	if err != nil {
		return domain.Device{}, err
	}
	if d.WorkspaceID != s.WorkspaceID {
		return domain.Device{}, domain.ErrDeviceNotFound
	}
	return d, nil
}

// ActiveDevice reports whether data from sn may be stored and shown. Other
// modules (telemetry, media, live) call it before accepting a message.
func (s *Service) ActiveDevice(ctx context.Context, sn string) (bool, error) {
	d, err := s.Store.GetDevice(ctx, sn, false)
	if errors.Is(err, domain.ErrDeviceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return d.Status == domain.StatusActive, nil
}

// DeviceEdit is the admin's input when approving or editing a device. Nil
// fields are left unchanged; an empty callsign or model name clears it.
type DeviceEdit struct {
	Callsign   *string            `json:"callsign"`
	ModelName  *string            `json:"model_name"`
	Capability *domain.Capability `json:"capability"`
}

func (s *Service) applyEdit(d *domain.Device, in DeviceEdit) error {
	if in.Callsign != nil {
		c := strings.TrimSpace(*in.Callsign)
		if utf8.RuneCountInString(c) > maxCallsign {
			return domain.ErrInvalid("ชื่อเรียกยาวได้ไม่เกิน 32 ตัวอักษร")
		}
		d.Callsign = nilIfEmpty(c)
	}
	if in.ModelName != nil {
		m := strings.TrimSpace(*in.ModelName)
		if utf8.RuneCountInString(m) > maxModelName {
			return domain.ErrInvalid("ชื่อรุ่นยาวได้ไม่เกิน 64 ตัวอักษร")
		}
		d.ModelName = nilIfEmpty(m)
	}
	if in.Capability != nil {
		c := *in.Capability
		if !c.Valid() {
			return domain.ErrInvalid("capability ต้องเป็น view, payload หรือ fly")
		}
		if d.Kind == domain.KindRC && c != domain.CapView {
			return domain.ErrInvalid("รีโมตตั้งได้แค่ view")
		}
		maxCap := domain.LookupModel(d.Domain, d.Type, d.SubType).MaxCapability
		if c.AtMost(maxCap) != c {
			return domain.ErrInvalid(fmt.Sprintf("รุ่นนี้ตั้งได้สูงสุด %s", maxCap))
		}
		d.Capability = c
	}
	return nil
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Approve activates a pending, rejected or suspended device, optionally
// setting its callsign, model name and capability in the same step.
func (s *Service) Approve(ctx context.Context, a Actor, sn string, in DeviceEdit) (DeviceView, error) {
	return s.transition(ctx, a, sn, audit.ActionDeviceApprove,
		[]domain.Status{domain.StatusPending, domain.StatusRejected, domain.StatusDisabled},
		func(d *domain.Device, now time.Time) error {
			if err := s.applyEdit(d, in); err != nil {
				return err
			}
			approve(d, a.UserID, now)
			return nil
		},
		func(ctx context.Context, _ Store, before domain.Device) error {
			if before.Kind == domain.KindRC && before.Status == domain.StatusDisabled {
				return s.MQTT.Enable(ctx, before.SN)
			}
			return nil
		})
}

// Reject refuses a pending device. A rejected controller loses its MQTT user
// and Pilot token; it needs a new code to ask again.
func (s *Service) Reject(ctx context.Context, a Actor, sn string) (DeviceView, error) {
	return s.transition(ctx, a, sn, audit.ActionDeviceReject,
		[]domain.Status{domain.StatusPending},
		func(d *domain.Device, _ time.Time) error {
			d.Status = domain.StatusRejected
			return nil
		},
		func(ctx context.Context, st Store, before domain.Device) error {
			if before.Kind != domain.KindRC {
				return nil
			}
			if err := st.RevokePilotSessions(ctx, before.SN, s.Now()); err != nil {
				return err
			}
			return s.MQTT.Delete(ctx, before.SN)
		})
}

// Suspend (ระงับ) stops a device. A suspended controller's MQTT user is
// disabled, which also disconnects it; Approve turns it back on.
func (s *Service) Suspend(ctx context.Context, a Actor, sn string) (DeviceView, error) {
	return s.transition(ctx, a, sn, audit.ActionDeviceSuspend,
		[]domain.Status{domain.StatusPending, domain.StatusActive},
		func(d *domain.Device, _ time.Time) error {
			d.Status = domain.StatusDisabled
			return nil
		},
		func(ctx context.Context, _ Store, before domain.Device) error {
			if before.Kind == domain.KindRC {
				return s.MQTT.Disable(ctx, before.SN)
			}
			return nil
		})
}

// UpdateDevice edits callsign, model name or capability in any status.
func (s *Service) UpdateDevice(ctx context.Context, a Actor, sn string, in DeviceEdit) (DeviceView, error) {
	return s.transition(ctx, a, sn, audit.ActionDeviceUpdate, nil,
		func(d *domain.Device, _ time.Time) error { return s.applyEdit(d, in) }, nil)
}

// transition loads and locks the device, checks its status is one of from
// (nil = any), applies change, saves, then runs effect (broker or session
// side effects) inside the same transaction so a broker failure undoes it.
func (s *Service) transition(ctx context.Context, a Actor, sn, action string, from []domain.Status,
	change func(*domain.Device, time.Time) error,
	effect func(context.Context, Store, domain.Device) error,
) (DeviceView, error) {
	if err := requireAdmin(a); err != nil {
		return DeviceView{}, err
	}
	var out domain.Device
	var before domain.Device
	err := s.Store.InTx(ctx, func(st Store) error {
		d, err := s.getInWorkspace(ctx, st, sn, true)
		if err != nil {
			return err
		}
		before = d
		if from != nil && !contains(from, d.Status) {
			return domain.ErrBadTransition
		}
		if err := change(&d, s.Now()); err != nil {
			return err
		}
		if out, err = st.UpdateDevice(ctx, d); err != nil {
			return err
		}
		if effect != nil {
			if err := effect(ctx, st, before); err != nil {
				s.Log.Error().Err(err).Str("sn", sn).Str("action", action).Msg("fleet.device.effect_failed")
				return domain.ErrMQTTUnavailable
			}
		}
		return nil
	})
	if err != nil {
		return DeviceView{}, err
	}
	s.record(ctx, audit.Entry{UserID: a.UserID, Username: a.Username, Action: action, Target: sn, IP: a.IP,
		Detail: map[string]any{
			"kind": out.Kind, "from": before.Status, "to": out.Status,
			"callsign": out.Callsign, "capability": out.Capability,
		}})
	return view(out), nil
}

func contains(ss []domain.Status, s domain.Status) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// Cleanup deletes codes and pilot sessions past the 90-day retention.
func (s *Service) Cleanup(ctx context.Context) (int64, error) {
	return s.Store.DeleteOld(ctx, s.Now().Add(-retention))
}
