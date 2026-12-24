package geo

import (
	"strings"
	"testing"
)

func ring(pts ...[]float64) Polygon {
	return Polygon{Type: "Polygon", Coordinates: [][][]float64{pts}}
}

func TestNormalize(t *testing.T) {
	a, b, c := []float64{100.6, 14}, []float64{100.63, 14}, []float64{100.63, 14.03}
	str := func(s string) *string { return &s }
	geom := func(p Polygon) *Polygon { return &p }

	ok := Edit{Name: str("  สนามทดสอบ A "), Kind: str(KindNoFly), Geom: geom(ring(a, b, c, a))}
	if err := ok.Normalize(); err != nil || *ok.Name != "สนามทดสอบ A" {
		t.Fatalf("%v %q", err, *ok.Name)
	}
	if err := (&Edit{Name: str(strings.Repeat("ก", 64))}).Normalize(); err != nil {
		t.Errorf("64 Thai letters: %v", err)
	}

	many := make([][]float64, verticesMax+2)
	for i := range many {
		many[i] = a
	}
	for name, e := range map[string]Edit{
		"blank name":  {Name: str(" ")},
		"long name":   {Name: str(strings.Repeat("ก", 65))},
		"kind":        {Kind: str("maybe")},
		"type":        {Geom: &Polygon{Type: "Point"}},
		"no ring":     {Geom: &Polygon{Type: "Polygon"}},
		"hole":        {Geom: &Polygon{Type: "Polygon", Coordinates: [][][]float64{{a, b, c, a}, {a, b, c, a}}}},
		"two points":  {Geom: geom(ring(a, b, a))},
		"open":        {Geom: geom(ring(a, b, c, b))},
		"lat, lng":    {Geom: geom(ring([]float64{14, 100.6}, b, c, []float64{14, 100.6}))},
		"altitude":    {Geom: geom(ring([]float64{100.6, 14, 5}, b, c, []float64{100.6, 14, 5}))},
		"empty point": {Geom: geom(ring([]float64{}, b, c, []float64{}))},
		"too many":    {Geom: geom(ring(many...))},
	} {
		if err := e.Normalize(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
