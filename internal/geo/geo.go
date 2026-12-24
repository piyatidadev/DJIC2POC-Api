// Package geo holds the flight zones admins draw: areas where flying is
// allowed and no-fly areas. GeoJSON on the API, PostGIS in the database.
package geo

import (
	"strings"
	"unicode/utf8"

	"gitlab.com/djic2poc/djic2poc-api/internal/platform/apperr"
)

const (
	KindAllow = "allow"
	KindNoFly = "nofly"

	nameMax     = 64
	verticesMax = 500
)

var (
	ErrNotFound = apperr.New(apperr.NotFound, "zone_not_found", "ไม่พบเขตบินนี้")
	ErrShape    = apperr.New(apperr.Invalid, "invalid_zone_shape", "รูปเขตไม่ถูกต้อง เส้นขอบต้องไม่ตัดกันเอง และจุดต้องไม่อยู่บนเส้นตรงเดียวกัน")
)

func invalid(msg string) error { return apperr.New(apperr.Invalid, "invalid_zone", msg) }

// Polygon is a GeoJSON Polygon with one ring of [lng, lat], first point
// repeated at the end.
type Polygon struct {
	Type        string        `json:"type"`
	Coordinates [][][]float64 `json:"coordinates"`
}

type Zone struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Kind   string  `json:"kind"`
	Geom   Polygon `json:"geom"`
	Active bool    `json:"active"`
}

// Edit holds the fields to change; nil = keep.
type Edit struct {
	Name   *string  `json:"name"`
	Kind   *string  `json:"kind"`
	Geom   *Polygon `json:"geom"`
	Active *bool    `json:"active"`
}

// Normalize trims the name and checks every field that is set. PostGIS checks
// the rest of the shape (ErrShape from the store).
func (e *Edit) Normalize() error {
	if e.Name != nil {
		n := strings.TrimSpace(*e.Name)
		if n == "" || utf8.RuneCountInString(n) > nameMax || strings.ContainsRune(n, 0) {
			return invalid("ชื่อเขตต้องยาว 1–64 ตัวอักษร")
		}
		e.Name = &n
	}
	if e.Kind != nil && *e.Kind != KindAllow && *e.Kind != KindNoFly {
		return invalid("kind ต้องเป็น allow หรือ nofly")
	}
	if e.Geom != nil {
		return e.Geom.validate()
	}
	return nil
}

func (p Polygon) validate() error {
	if p.Type != "Polygon" || len(p.Coordinates) != 1 {
		return invalid("geom ต้องเป็น GeoJSON Polygon ที่มีเส้นขอบเส้นเดียว")
	}
	ring := p.Coordinates[0]
	if len(ring) < 4 {
		return invalid("เขตต้องมีอย่างน้อย 3 จุด")
	}
	if len(ring) > verticesMax+1 {
		return invalid("เขตมีได้ไม่เกิน 500 จุด")
	}
	for _, pt := range ring {
		if len(pt) != 2 || pt[0] < -180 || pt[0] > 180 || pt[1] < -90 || pt[1] > 90 {
			return invalid("พิกัดต้องเป็น [ลองจิจูด, ละติจูด]")
		}
	}
	first, last := ring[0], ring[len(ring)-1]
	if first[0] != last[0] || first[1] != last[1] {
		return invalid("จุดแรกและจุดสุดท้ายของเขตต้องเป็นจุดเดียวกัน")
	}
	return nil
}
