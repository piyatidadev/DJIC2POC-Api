// Package domain holds the media module's types and errors: photos and
// videos that Pilot 2 uploads to MinIO (table media_file) and the filters of
// the photos page.
package domain

import (
	"regexp"
	"strings"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

// Lens is the camera that took a file, read from the DJI file name suffix.
type Lens string

const (
	LensWide    Lens = "wide"    // _W
	LensZoom    Lens = "zoom"    // _Z
	LensIR      Lens = "ir"      // _T (thermal)
	LensVisible Lens = "visible" // _V (single visible camera, e.g. M30 / H20 "V")
	LensSR      Lens = "sr"      // _S (super resolution)
)

// Lenses lists every known lens in display order.
var Lenses = []Lens{LensWide, LensZoom, LensIR, LensVisible, LensSR}

func (l Lens) Valid() bool {
	for _, x := range Lenses {
		if l == x {
			return true
		}
	}
	return false
}

// DJI names files DJI_<yyyymmddhhmmss>_<index>_<lens>[_<suffix>].<ext>, e.g.
// DJI_20260310101530_0004_W.JPG or DJI_20220831151616_0004_W_Waypoint4.JPG.
var lensRe = regexp.MustCompile(`(?i)^DJI_\d+_\d+_([A-Z])(?:[_.]|$)`)

// LensFromName returns the lens of a DJI file name, or "" when unknown.
// Migration 0007 backfills old rows with the same rule.
func LensFromName(name string) Lens {
	m := lensRe.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	switch strings.ToUpper(m[1]) {
	case "W":
		return LensWide
	case "Z":
		return LensZoom
	case "T":
		return LensIR
	case "V":
		return LensVisible
	case "S":
		return LensSR
	}
	return ""
}

type Kind string

const (
	KindPhoto Kind = "photo"
	KindVideo Kind = "video"
)

func (k Kind) Valid() bool { return k == KindPhoto || k == KindVideo }

// KindFromName tells videos (.mp4, .mov) from photos.
func KindFromName(name string) Kind {
	n := strings.ToLower(name)
	if strings.HasSuffix(n, ".mp4") || strings.HasSuffix(n, ".mov") {
		return KindVideo
	}
	return KindPhoto
}

// File is one row of media_file.
type File struct {
	ID              string
	WorkspaceID     string
	Fingerprint     string
	TinyFingerprint *string
	Name            string
	ObjectKey       string
	ThumbKey        *string
	AircraftSN      *string
	RCSN            *string
	FlightID        *string
	DroneModelKey   *string
	PayloadModelKey *string
	SubFileType     *int
	IsOriginal      bool
	Lat, Lng        *float64 // metadata.shoot_position
	AbsoluteAlt     *float64
	RelativeAlt     *float64
	GimbalYaw       *float64
	CreatedTime     *time.Time // when the photo was taken (drone clock)
	SizeBytes       *int64
	UploadedAt      time.Time
	Lens            Lens
	Kind            Kind
	ThumbTries      int
	TakenAt         time.Time // CreatedTime, or UploadedAt when unknown

	// From the device table, for display.
	AircraftCallsign *string
	AircraftModel    *string
}

// Filter narrows the photos page. Empty fields match everything.
type Filter struct {
	WorkspaceID string
	Lenses      []Lens
	AircraftSNs []string
	Kind        Kind
	From, To    *time.Time // on TakenAt, To exclusive
	BBox        *BBox
	HasLocation bool
	FlightID    string
	Limit       int
	After       *Cursor // keyset: rows strictly older than this
}

// BBox is a map box in WGS84 degrees.
type BBox struct{ MinLng, MinLat, MaxLng, MaxLat float64 }

func (b BBox) Valid() bool {
	return b.MinLng >= -180 && b.MaxLng <= 180 && b.MinLat >= -90 && b.MaxLat <= 90 &&
		b.MinLng <= b.MaxLng && b.MinLat <= b.MaxLat
}

// Cursor is the position of the last row of a page.
type Cursor struct {
	TakenAt time.Time
	ID      string
}

// Point is a map pin.
type Point struct {
	ID         string    `json:"id"`
	Lat        float64   `json:"lat"`
	Lng        float64   `json:"lng"`
	Lens       *Lens     `json:"lens"`
	Kind       Kind      `json:"kind"`
	AircraftSN *string   `json:"aircraft_sn"`
	TakenAt    time.Time `json:"taken_at"`
}

// Facets are the values the filters can offer, with counts.
type Facets struct {
	Aircraft []AircraftFacet `json:"aircraft"`
	Lenses   []LensFacet     `json:"lenses"`
	Total    int64           `json:"total"`
	Oldest   *time.Time      `json:"oldest"`
	Newest   *time.Time      `json:"newest"`
}

type AircraftFacet struct {
	SN       string  `json:"sn"`
	Callsign *string `json:"callsign"`
	Model    *string `json:"model_name"`
	Count    int64   `json:"count"`
}

type LensFacet struct {
	Lens  *Lens `json:"lens"` // null = unknown lens
	Count int64 `json:"count"`
}

var (
	ErrNotFound      = apperr.New(apperr.NotFound, "media_not_found", "ไม่พบไฟล์")
	ErrWorkspace     = apperr.New(apperr.Forbidden, "workspace_mismatch", "workspace ไม่ตรงกับรีโมตที่เชื่อมไว้")
	ErrDeviceNotOK   = apperr.New(apperr.Forbidden, "device_not_active", "อุปกรณ์ยังไม่ได้รับอนุมัติ หรือถูกระงับ")
	ErrStorageDown   = apperr.New(apperr.Unavailable, "storage_unavailable", "เชื่อมต่อที่เก็บไฟล์ไม่ได้ กรุณาลองใหม่")
	ErrObjectMissing = apperr.New(apperr.Invalid, "object_missing", "ไม่พบไฟล์ที่อัปโหลดในที่เก็บไฟล์")
	ErrBadCursor     = apperr.New(apperr.Invalid, "invalid_cursor", "cursor ไม่ถูกต้อง")
)

func ErrInvalid(msg string) error { return apperr.New(apperr.Invalid, "invalid_input", msg) }
