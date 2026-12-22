// Package usecase implements the media module: Pilot 2 uploads photos and
// videos straight to MinIO with short-lived STS keys, reports each file with
// upload-callback, c2-server makes a 512 px thumbnail, and the web console
// lists, filters and pins them on the map (doc: รูปถ่าย).
//
// Upload flow (DJI Cloud API, Pilot to cloud, media management):
//  1. tiny-fingerprints / fast-upload: Pilot asks which files we already
//     have, so a file is never uploaded twice.
//  2. sts: Pilot gets temporary MinIO keys that can only write under
//     ws/{workspace}/{rc_sn}/ in c2-media.
//  3. Pilot uploads to MinIO directly; c2-server never carries the bytes.
//  4. upload-callback: Pilot reports the object key and metadata (shoot
//     position, altitudes, gimbal yaw, time). The row is stored and the
//     thumbnail is queued.
package usecase

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/media/domain"
)

// Store is the media module's storage (media_file).
type Store interface {
	// Insert stores f unless the workspace already has its fingerprint; it
	// returns the stored row and whether it was new.
	Insert(ctx context.Context, f domain.File) (domain.File, bool, error)
	FingerprintExists(ctx context.Context, workspaceID, fingerprint string) (bool, error)
	// ExistingTinyFingerprints returns the subset of fps already stored.
	ExistingTinyFingerprints(ctx context.Context, workspaceID string, fps []string) ([]string, error)
	Get(ctx context.Context, workspaceID, id string) (domain.File, error) // ErrNotFound
	List(ctx context.Context, f domain.Filter) ([]domain.File, error)
	Points(ctx context.Context, f domain.Filter) ([]domain.Point, error)
	Facets(ctx context.Context, workspaceID string) (domain.Facets, error)

	// ThumbTodo returns photos without a thumbnail and fewer than 3 failed
	// tries, oldest first.
	ThumbTodo(ctx context.Context, limit int) ([]domain.File, error)
	SetThumb(ctx context.Context, id, key string) error
	ThumbFailed(ctx context.Context, id string) error

	// DeleteBefore removes up to limit rows uploaded before t and returns
	// them, so their objects can be removed too.
	DeleteBefore(ctx context.Context, t time.Time, limit int) ([]domain.File, error)
}

// UploadCredentials are the temporary keys handed to Pilot 2.
type UploadCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expire          time.Duration
}

// Objects is the object store (MinIO).
type Objects interface {
	MediaBucket() string
	ThumbBucket() string
	// Endpoint is the S3 URL Pilot 2 uploads to; Region its region.
	Endpoint() string
	Region() string
	// UploadCredentials returns keys that may only put objects under prefix
	// in the media bucket.
	UploadCredentials(ctx context.Context, prefix string, ttl time.Duration) (UploadCredentials, error)
	Stat(ctx context.Context, bucket, key string) (size int64, err error) // ErrObjectMissing
	Get(ctx context.Context, bucket, key string) (io.ReadCloser, error)
	Put(ctx context.Context, bucket, key string, data []byte, contentType string) error
	Remove(ctx context.Context, bucket string, keys []string) error
	// PresignGet returns a URL the browser can open for ttl. A non-empty
	// download name makes it an attachment.
	PresignGet(ctx context.Context, bucket, key string, ttl time.Duration, downloadName string) (string, error)
}

// Devices answers whether a device's data may be stored and shown (fleet).
type Devices interface {
	ActiveDevice(ctx context.Context, sn string) (bool, error)
}

// Thumbnailer turns an image into a JPEG no larger than maxSide.
type Thumbnailer func(r io.Reader, maxSide int) ([]byte, error)

type Deps struct {
	Store   Store
	Objects Objects
	Devices Devices
	Thumb   Thumbnailer
	Log     zerolog.Logger
	Now     func() time.Time

	WorkspaceID string
	STSTTL      time.Duration  // Pilot upload keys (DJI asks for ≥ 15 min)
	URLTTL      time.Duration  // presigned thumbnail / file URLs
	KeepDays    int            // media_file retention (doc: 365 days)
	LocalTZ     *time.Location // zone of created_time strings without one
	MaxThumbSrc int64          // larger photos get no thumbnail
}

type Service struct {
	Deps
	queue chan string
}

const ThumbSide = 512

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.STSTTL < 15*time.Minute {
		d.STSTTL = time.Hour
	}
	if d.URLTTL <= 0 {
		d.URLTTL = 30 * time.Minute
	}
	if d.KeepDays <= 0 {
		d.KeepDays = 365
	}
	if d.LocalTZ == nil {
		d.LocalTZ = time.UTC
	}
	if d.MaxThumbSrc <= 0 {
		d.MaxThumbSrc = 100 << 20
	}
	return &Service{Deps: d, queue: make(chan string, 256)}
}

// ---------- Pilot 2 ----------

// Pilot is the controller calling a Pilot route (from fleet's X-Auth-Token).
type Pilot struct {
	RCSN        string
	WorkspaceID string
	Active      bool
}

// checkPilot makes sure the URL's workspace is the controller's and that
// the controller is approved.
func (s *Service) checkPilot(p Pilot, workspaceID string) error {
	if !strings.EqualFold(workspaceID, p.WorkspaceID) || !strings.EqualFold(p.WorkspaceID, s.WorkspaceID) {
		return domain.ErrWorkspace
	}
	if !p.Active {
		return domain.ErrDeviceNotOK
	}
	return nil
}

// Prefix is where a controller's files go in the media bucket.
func Prefix(workspaceID, rcSN string) string { return "ws/" + workspaceID + "/" + rcSN }

// STSResult is the data of the sts answer, in DJI's field names.
type STSResult struct {
	Bucket          string         `json:"bucket"`
	Credentials     STSCredentials `json:"credentials"`
	Endpoint        string         `json:"endpoint"`
	ObjectKeyPrefix string         `json:"object_key_prefix"`
	Provider        string         `json:"provider"`
	Region          string         `json:"region"`
}

type STSCredentials struct {
	AccessKeyID     string `json:"access_key_id"`
	AccessKeySecret string `json:"access_key_secret"`
	Expire          int64  `json:"expire"` // seconds
	SecurityToken   string `json:"security_token"`
}

// STS gives the controller temporary keys for its own folder.
func (s *Service) STS(ctx context.Context, p Pilot, workspaceID string) (STSResult, error) {
	if err := s.checkPilot(p, workspaceID); err != nil {
		return STSResult{}, err
	}
	prefix := Prefix(s.WorkspaceID, p.RCSN)
	c, err := s.Objects.UploadCredentials(ctx, prefix, s.STSTTL)
	if err != nil {
		s.Log.Error().Err(err).Str("rc_sn", p.RCSN).Msg("media: sts")
		return STSResult{}, domain.ErrStorageDown
	}
	return STSResult{
		Bucket: s.Objects.MediaBucket(),
		Credentials: STSCredentials{
			AccessKeyID: c.AccessKeyID, AccessKeySecret: c.SecretAccessKey,
			Expire: int64(c.Expire.Seconds()), SecurityToken: c.SessionToken,
		},
		Endpoint:        s.Objects.Endpoint(),
		ObjectKeyPrefix: prefix,
		Provider:        "minio",
		Region:          s.Objects.Region(),
	}, nil
}

// FastUpload reports whether the file is already stored, so Pilot can skip
// uploading it.
func (s *Service) FastUpload(ctx context.Context, p Pilot, workspaceID, fingerprint string) (bool, error) {
	if err := s.checkPilot(p, workspaceID); err != nil {
		return false, err
	}
	if fingerprint == "" {
		return false, nil
	}
	return s.Store.FingerprintExists(ctx, s.WorkspaceID, fingerprint)
}

// TinyFingerprints returns the fingerprints of fps that are already stored.
func (s *Service) TinyFingerprints(ctx context.Context, p Pilot, workspaceID string, fps []string) ([]string, error) {
	if err := s.checkPilot(p, workspaceID); err != nil {
		return nil, err
	}
	if len(fps) > 1000 {
		return nil, domain.ErrInvalid("tiny_fingerprints ได้ไม่เกิน 1000 รายการต่อครั้ง")
	}
	if len(fps) == 0 {
		return []string{}, nil
	}
	return s.Store.ExistingTinyFingerprints(ctx, s.WorkspaceID, fps)
}

// UploadCallback is the body Pilot 2 posts after each upload.
type UploadCallback struct {
	ObjectKey   string    `json:"object_key"`
	Name        string    `json:"name"`
	Path        string    `json:"path"`
	Fingerprint string    `json:"fingerprint"`
	SubFileType FlexInt   `json:"sub_file_type"`
	Ext         Extension `json:"ext"`
	Metadata    Metadata  `json:"metadata"`
}

type Extension struct {
	SN              string `json:"sn"`
	FlightID        string `json:"flight_id"`
	DroneModelKey   string `json:"drone_model_key"`
	PayloadModelKey string `json:"payload_model_key"`
	IsOriginal      *bool  `json:"is_original"`
	TinyFingerprint string `json:"tinny_fingerprint"` // DJI's spelling
	FileGroupID     string `json:"file_group_id"`
}

type Metadata struct {
	AbsoluteAltitude FlexFloat `json:"absolute_altitude"`
	RelativeAltitude FlexFloat `json:"relative_altitude"`
	GimbalYawDegree  FlexFloat `json:"gimbal_yaw_degree"`
	CreatedTime      string    `json:"created_time"`
	ShootPosition    *struct {
		Lat FlexFloat `json:"lat"`
		Lng FlexFloat `json:"lng"`
	} `json:"shoot_position"`
}

// UploadCallback stores the reported file. A file reported twice is kept
// once (fingerprint); the second report answers with the first row.
func (s *Service) UploadCallback(ctx context.Context, p Pilot, workspaceID string, in UploadCallback) (domain.File, error) {
	if err := s.checkPilot(p, workspaceID); err != nil {
		return domain.File{}, err
	}
	in.ObjectKey = strings.TrimPrefix(strings.TrimSpace(in.ObjectKey), "/")
	if in.ObjectKey == "" || in.Fingerprint == "" || in.Name == "" {
		return domain.File{}, domain.ErrInvalid("ต้องมี object_key, fingerprint และ name")
	}
	if len(in.ObjectKey) > 1024 || len(in.Fingerprint) > 256 || len(in.Name) > 255 || strings.Contains(in.ObjectKey, "..") {
		return domain.File{}, domain.ErrInvalid("ข้อมูลไฟล์ยาวเกินหรือมีอักขระที่ไม่อนุญาต")
	}
	// The STS keys only allow this prefix; check anyway so one controller
	// can never claim another's object.
	if !strings.HasPrefix(in.ObjectKey, Prefix(s.WorkspaceID, p.RCSN)+"/") {
		return domain.File{}, domain.ErrInvalid("object_key ไม่อยู่ในโฟลเดอร์ของรีโมตนี้")
	}

	f := domain.File{
		WorkspaceID: s.WorkspaceID,
		Fingerprint: in.Fingerprint,
		Name:        in.Name,
		ObjectKey:   in.ObjectKey,
		RCSN:        &p.RCSN,
		IsOriginal:  in.Ext.IsOriginal == nil || *in.Ext.IsOriginal,
		Lens:        domain.LensFromName(in.Name),
		Kind:        domain.KindFromName(in.Name),
	}
	if in.Ext.TinyFingerprint != "" {
		f.TinyFingerprint = &in.Ext.TinyFingerprint
	}
	if sn := strings.TrimSpace(in.Ext.SN); sn != "" && sn != p.RCSN {
		// Only keep the aircraft when the fleet knows and approved it:
		// the foreign key and the "only approved SNs reach users" rule.
		ok, err := s.Devices.ActiveDevice(ctx, sn)
		if err != nil {
			return domain.File{}, err
		}
		if !ok {
			return domain.File{}, domain.ErrDeviceNotOK
		}
		f.AircraftSN = &sn
	}
	if uuidLike(in.Ext.FlightID) {
		f.FlightID = &in.Ext.FlightID // ours only when it matches a flight row
	}
	f.DroneModelKey = nonEmpty(in.Ext.DroneModelKey)
	f.PayloadModelKey = nonEmpty(in.Ext.PayloadModelKey)
	if v, ok := in.SubFileType.Get(); ok {
		f.SubFileType = &v
	}
	md := in.Metadata
	f.AbsoluteAlt = md.AbsoluteAltitude.Ptr()
	f.RelativeAlt = md.RelativeAltitude.Ptr()
	f.GimbalYaw = md.GimbalYawDegree.Ptr()
	if sp := md.ShootPosition; sp != nil {
		lat, lok := sp.Lat.Get()
		lng, gok := sp.Lng.Get()
		// 0,0 is what Pilot sends without GPS.
		if lok && gok && lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180 && (lat != 0 || lng != 0) {
			f.Lat, f.Lng = &lat, &lng
		}
	}
	if t, ok := ParseDJITime(md.CreatedTime, s.LocalTZ); ok {
		f.CreatedTime = &t
	}

	size, err := s.Objects.Stat(ctx, s.Objects.MediaBucket(), f.ObjectKey)
	if err != nil {
		if errors.Is(err, domain.ErrObjectMissing) {
			return domain.File{}, err
		}
		s.Log.Error().Err(err).Str("key", f.ObjectKey).Msg("media: stat")
		return domain.File{}, domain.ErrStorageDown
	}
	f.SizeBytes = &size
	f.UploadedAt = s.Now()

	out, inserted, err := s.Store.Insert(ctx, f)
	if err != nil {
		return domain.File{}, err
	}
	if inserted {
		s.Log.Info().Str("id", out.ID).Str("rc_sn", p.RCSN).Str("name", out.Name).Msg("media: file stored")
		s.enqueueThumb(out)
	}
	return out, nil
}

func nonEmpty(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// ParseDJITime reads metadata.created_time: RFC 3339, or the
// "2006-01-02 15:04:05" form without a zone (taken as loc).
func ParseDJITime(v string, loc *time.Location) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t, true
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006:01:02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, v, loc); err == nil {
			return t, true
		}
	}
	if ms, err := strconv.ParseInt(v, 10, 64); err == nil && ms > 1e12 {
		return time.UnixMilli(ms), true
	}
	return time.Time{}, false
}

// ---------- web console ----------

// FileView is a file as the photos page shows it.
type FileView struct {
	ID               string       `json:"id"`
	Name             string       `json:"name"`
	Kind             domain.Kind  `json:"kind"`
	Lens             *domain.Lens `json:"lens"`
	AircraftSN       *string      `json:"aircraft_sn"`
	AircraftCallsign *string      `json:"aircraft_callsign"`
	AircraftModel    *string      `json:"aircraft_model"`
	RCSN             *string      `json:"rc_sn"`
	FlightID         *string      `json:"flight_id"`
	DroneModelKey    *string      `json:"drone_model_key"`
	PayloadModelKey  *string      `json:"payload_model_key"`
	SubFileType      *int         `json:"sub_file_type"`
	IsOriginal       bool         `json:"is_original"`
	Lat              *float64     `json:"lat"`
	Lng              *float64     `json:"lng"`
	AbsoluteAlt      *float64     `json:"absolute_alt"`
	RelativeAlt      *float64     `json:"relative_alt"`
	GimbalYaw        *float64     `json:"gimbal_yaw"`
	CreatedTime      *time.Time   `json:"created_time"`
	TakenAt          time.Time    `json:"taken_at"`
	UploadedAt       time.Time    `json:"uploaded_at"`
	SizeBytes        *int64       `json:"size_bytes"`
	ThumbURL         *string      `json:"thumb_url"`
	// Only on GET /media/:id.
	URL         *string `json:"url,omitempty"`
	DownloadURL *string `json:"download_url,omitempty"`
}

func (s *Service) view(ctx context.Context, f domain.File) FileView {
	v := FileView{
		ID: f.ID, Name: f.Name, Kind: f.Kind, AircraftSN: f.AircraftSN,
		AircraftCallsign: f.AircraftCallsign, AircraftModel: f.AircraftModel, RCSN: f.RCSN,
		FlightID: f.FlightID, DroneModelKey: f.DroneModelKey, PayloadModelKey: f.PayloadModelKey,
		SubFileType: f.SubFileType, IsOriginal: f.IsOriginal, Lat: f.Lat, Lng: f.Lng,
		AbsoluteAlt: f.AbsoluteAlt, RelativeAlt: f.RelativeAlt, GimbalYaw: f.GimbalYaw,
		CreatedTime: f.CreatedTime, TakenAt: f.TakenAt, UploadedAt: f.UploadedAt, SizeBytes: f.SizeBytes,
	}
	if f.Lens != "" {
		l := f.Lens
		v.Lens = &l
	}
	if f.ThumbKey != nil {
		if u, err := s.Objects.PresignGet(ctx, s.Objects.ThumbBucket(), *f.ThumbKey, s.URLTTL, ""); err == nil {
			v.ThumbURL = &u
		} else {
			s.Log.Warn().Err(err).Msg("media: presign thumb")
		}
	}
	return v
}

// Page is one page of the photo grid.
type Page struct {
	Items      []FileView `json:"items"`
	NextCursor *string    `json:"next_cursor"`
}

const (
	defaultLimit = 60
	maxLimit     = 200
	maxPoints    = 5000
)

func (s *Service) List(ctx context.Context, f domain.Filter) (Page, error) {
	if err := s.normalize(&f); err != nil {
		return Page{}, err
	}
	if f.Limit <= 0 {
		f.Limit = defaultLimit
	}
	f.Limit = min(f.Limit, maxLimit)
	want := f.Limit
	f.Limit++ // one more tells whether there is a next page
	rows, err := s.Store.List(ctx, f)
	if err != nil {
		return Page{}, err
	}
	p := Page{Items: make([]FileView, 0, min(len(rows), want))}
	for i, r := range rows {
		if i == want {
			c := EncodeCursor(domain.Cursor{TakenAt: rows[i-1].TakenAt, ID: rows[i-1].ID})
			p.NextCursor = &c
			break
		}
		p.Items = append(p.Items, s.view(ctx, r))
	}
	return p, nil
}

// PointsResult holds the map pins of a filter.
type PointsResult struct {
	Items     []domain.Point `json:"items"`
	Truncated bool           `json:"truncated"` // more than the cap matched
}

func (s *Service) Points(ctx context.Context, f domain.Filter) (PointsResult, error) {
	if err := s.normalize(&f); err != nil {
		return PointsResult{}, err
	}
	f.After = nil
	f.Limit = maxPoints + 1
	pts, err := s.Store.Points(ctx, f)
	if err != nil {
		return PointsResult{}, err
	}
	r := PointsResult{Items: pts}
	if len(pts) > maxPoints {
		r.Items, r.Truncated = pts[:maxPoints], true
	}
	if r.Items == nil {
		r.Items = []domain.Point{}
	}
	return r, nil
}

func (s *Service) Facets(ctx context.Context) (domain.Facets, error) {
	return s.Store.Facets(ctx, s.WorkspaceID)
}

// Get returns one file with links to the original.
func (s *Service) Get(ctx context.Context, id string) (FileView, error) {
	if !uuidLike(id) {
		return FileView{}, domain.ErrNotFound
	}
	f, err := s.Store.Get(ctx, s.WorkspaceID, id)
	if err != nil {
		return FileView{}, err
	}
	v := s.view(ctx, f)
	if u, err := s.Objects.PresignGet(ctx, s.Objects.MediaBucket(), f.ObjectKey, s.URLTTL, ""); err == nil {
		v.URL = &u
	}
	if u, err := s.Objects.PresignGet(ctx, s.Objects.MediaBucket(), f.ObjectKey, s.URLTTL, f.Name); err == nil {
		v.DownloadURL = &u
	}
	return v, nil
}

func (s *Service) normalize(f *domain.Filter) error {
	f.WorkspaceID = s.WorkspaceID
	for _, l := range f.Lenses {
		if !l.Valid() {
			return domain.ErrInvalid("เลนส์ไม่ถูกต้อง: " + string(l))
		}
	}
	if f.Kind != "" && !f.Kind.Valid() {
		return domain.ErrInvalid("ประเภทไฟล์ต้องเป็น photo หรือ video")
	}
	if f.From != nil && f.To != nil && !f.From.Before(*f.To) {
		return domain.ErrInvalid("เวลาเริ่มต้องก่อนเวลาสิ้นสุด")
	}
	if f.BBox != nil && !f.BBox.Valid() {
		return domain.ErrInvalid("กรอบแผนที่ไม่ถูกต้อง")
	}
	if f.FlightID != "" && !uuidLike(f.FlightID) {
		return domain.ErrInvalid("flight_id ไม่ถูกต้อง")
	}
	if len(f.AircraftSNs) > 50 {
		return domain.ErrInvalid("เลือกโดรนได้ไม่เกิน 50 ลำ")
	}
	return nil
}

func uuidLike(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// EncodeCursor / DecodeCursor: opaque "unix-nanos.uuid" in base64url.
func EncodeCursor(c domain.Cursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.TakenAt.UnixNano(), 10) + "." + c.ID))
}

func DecodeCursor(s string) (*domain.Cursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, domain.ErrBadCursor
	}
	ns, id, ok := strings.Cut(string(b), ".")
	n, err := strconv.ParseInt(ns, 10, 64)
	if !ok || err != nil || !uuidLike(id) {
		return nil, domain.ErrBadCursor
	}
	return &domain.Cursor{TakenAt: time.Unix(0, n), ID: id}, nil
}

// ---------- background work ----------

func (s *Service) enqueueThumb(f domain.File) {
	if f.Kind != domain.KindPhoto {
		return
	}
	select {
	case s.queue <- f.ID:
	default: // full: the sweep picks it up
	}
}

// RunThumbs makes thumbnails one at a time (a 48 MP photo needs ~150 MB to
// decode) until ctx ends: new uploads at once, leftovers every minute.
func (s *Service) RunThumbs(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	s.sweepThumbs(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-s.queue:
			f, err := s.Store.Get(ctx, s.WorkspaceID, id)
			if err != nil {
				s.Log.Warn().Err(err).Str("id", id).Msg("media: thumb lookup")
				continue
			}
			s.makeThumb(ctx, f)
		case <-t.C:
			s.sweepThumbs(ctx)
		}
	}
}

func (s *Service) sweepThumbs(ctx context.Context) {
	todo, err := s.Store.ThumbTodo(ctx, 50)
	if err != nil {
		s.Log.Warn().Err(err).Msg("media: thumb todo")
		return
	}
	for _, f := range todo {
		if ctx.Err() != nil {
			return
		}
		s.makeThumb(ctx, f)
	}
}

// ThumbKey is where a file's thumbnail goes in the thumbs bucket.
func ThumbKey(f domain.File) string {
	rc := "unknown"
	if f.RCSN != nil {
		rc = *f.RCSN
	}
	return Prefix(f.WorkspaceID, rc) + "/" + f.ID + ".jpg"
}

func (s *Service) makeThumb(ctx context.Context, f domain.File) {
	if f.ThumbKey != nil || f.Kind != domain.KindPhoto {
		return
	}
	err := s.thumb(ctx, f)
	if err == nil {
		return
	}
	s.Log.Warn().Err(err).Str("id", f.ID).Str("name", f.Name).Msg("media: thumbnail failed")
	if ctx.Err() == nil {
		if err := s.Store.ThumbFailed(ctx, f.ID); err != nil {
			s.Log.Warn().Err(err).Msg("media: thumb failed mark")
		}
	}
}

func (s *Service) thumb(ctx context.Context, f domain.File) error {
	if f.SizeBytes != nil && *f.SizeBytes > s.MaxThumbSrc {
		return fmt.Errorf("source too large (%d bytes)", *f.SizeBytes)
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	rc, err := s.Objects.Get(tctx, s.Objects.MediaBucket(), f.ObjectKey)
	if err != nil {
		return err
	}
	defer rc.Close()
	data, err := s.Thumb(io.LimitReader(rc, s.MaxThumbSrc), ThumbSide)
	if err != nil {
		return err
	}
	key := ThumbKey(f)
	if err := s.Objects.Put(tctx, s.Objects.ThumbBucket(), key, data, "image/jpeg"); err != nil {
		return err
	}
	return s.Store.SetThumb(tctx, f.ID, key)
}

// Cleanup deletes files older than KeepDays, rows and objects, in batches.
func (s *Service) Cleanup(ctx context.Context) (int, error) {
	cutoff := s.Now().AddDate(0, 0, -s.KeepDays)
	total := 0
	for {
		rows, err := s.Store.DeleteBefore(ctx, cutoff, 500)
		if err != nil {
			return total, err
		}
		if len(rows) == 0 {
			return total, nil
		}
		var media, thumbs []string
		for _, r := range rows {
			media = append(media, r.ObjectKey)
			if r.ThumbKey != nil {
				thumbs = append(thumbs, *r.ThumbKey)
			}
		}
		// Rows are gone already; an object left behind is only wasted space.
		if err := s.Objects.Remove(ctx, s.Objects.MediaBucket(), media); err != nil {
			s.Log.Warn().Err(err).Msg("media cleanup: remove originals")
		}
		if len(thumbs) > 0 {
			if err := s.Objects.Remove(ctx, s.Objects.ThumbBucket(), thumbs); err != nil {
				s.Log.Warn().Err(err).Msg("media cleanup: remove thumbnails")
			}
		}
		total += len(rows)
		if len(rows) < 500 {
			return total, nil
		}
	}
}
