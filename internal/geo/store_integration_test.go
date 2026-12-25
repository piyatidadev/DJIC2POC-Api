//go:build integration

package geo_test

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"gitlab.com/djic2poc/djic2poc-api/internal/geo"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
)

func poly(pts ...[]float64) geo.Polygon {
	return geo.Polygon{Type: "Polygon", Coordinates: [][][]float64{append(pts, pts[0])}}
}

// Needs TEST_PG_DSN (see README). Uses its own workspace and user.
func TestStore(t *testing.T) {
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(pool); err != nil {
		t.Fatal(err)
	}
	ws := uuid.NewString()
	var uid string
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash, role)
		VALUES ($1, 'x', 'x', 'admin') RETURNING id::text`, "geo"+uuid.NewString()[:8]).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `DELETE FROM zone WHERE workspace_id = $1`, ws); err != nil {
			t.Error(err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = $1::uuid`, uid); err != nil {
			t.Error(err)
		}
	})

	store := geo.NewStore(pool, ws)
	if got, err := store.List(ctx); err != nil || got == nil || len(got) != 0 { // nil would be JSON null
		t.Fatalf("empty: %#v %v", got, err)
	}
	a, b, c, d := []float64{100.6, 14}, []float64{100.63, 14}, []float64{100.63, 14.03}, []float64{100.6, 14.03}
	square, triangle := poly(a, b, c, d), poly(a, b, c)
	noFly, err := store.Create(ctx, "ถนน", geo.KindNoFly, triangle, uid)
	if err != nil {
		t.Fatal(err)
	}
	allow, err := store.Create(ctx, "สนาม", geo.KindAllow, square, uid)
	if err != nil || !allow.Active || !reflect.DeepEqual(allow.Geom, square) {
		t.Fatalf("create: %+v %v", allow, err)
	}
	if got, err := store.List(ctx); err != nil || len(got) != 2 || got[0].ID != allow.ID {
		t.Fatalf("list: %+v %v", got, err)
	}

	for name, bad := range map[string]geo.Polygon{"bow tie": poly(a, c, b, d), "line": poly(a, []float64{100.61, 14}, b)} {
		if _, err := store.Create(ctx, name, geo.KindAllow, bad, uid); !errors.Is(err, geo.ErrShape) {
			t.Errorf("create %s: %v", name, err)
		}
		if _, err := store.Update(ctx, allow.ID, geo.Edit{Geom: &bad}); !errors.Is(err, geo.ErrShape) {
			t.Errorf("update %s: %v", name, err)
		}
	}

	for name, tt := range map[string]struct {
		lat, lng float64
		noFly    string
		outside  bool
	}{
		"allowed": {14.02, 100.605, "", false},
		"no-fly":  {14.01, 100.625, "ถนน", false},
		"outside": {14.05, 100.61, "", true},
	} {
		if noFly, outside, err := store.Breach(ctx, tt.lat, tt.lng); err != nil || noFly != tt.noFly || outside != tt.outside {
			t.Errorf("breach %s: %q %v %v", name, noFly, outside, err)
		}
	}
	if noFly, outside, err := geo.NewStore(pool, uuid.NewString()).Breach(ctx, 14.05, 100.61); err != nil || noFly != "" || outside {
		t.Errorf("breach without zones: %q %v %v", noFly, outside, err)
	}

	for name, tt := range map[string]struct {
		from, to [2]float64
		noFly    string
		outside  bool
	}{
		"inside":           {[2]float64{14.02, 100.605}, [2]float64{14.025, 100.61}, "", false},
		"standing still":   {[2]float64{14.02, 100.605}, [2]float64{14.02, 100.605}, "", false},
		"into no-fly":      {[2]float64{14.02, 100.605}, [2]float64{14.01, 100.625}, "ถนน", false},
		"leaves the field": {[2]float64{14.02, 100.605}, [2]float64{14.05, 100.61}, "", true},
	} {
		if noFly, outside, err := store.PathBreach(ctx, tt.from[0], tt.from[1], tt.to[0], tt.to[1]); err != nil || noFly != tt.noFly || outside != tt.outside {
			t.Errorf("path %s: %q %v %v", name, noFly, outside, err)
		}
	}
	// Unlike Breach: without an allowed zone nothing may be flown to.
	if _, outside, err := geo.NewStore(pool, uuid.NewString()).PathBreach(ctx, 14, 100.6, 14.01, 100.6); err != nil || !outside {
		t.Errorf("path without zones: %v %v", outside, err)
	}

	off := false
	want := noFly
	want.Active = false
	if got, err := store.Update(ctx, noFly.ID, geo.Edit{Active: &off}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("switch off: %+v %v", got, err)
	}
	if noFly, _, err := store.Breach(ctx, 14.01, 100.625); err != nil || noFly != "" {
		t.Fatalf("breach of a zone switched off: %q %v", noFly, err)
	}
	want.Name, want.Kind, want.Geom = "ใหม่", geo.KindAllow, square
	if got, err := store.Update(ctx, noFly.ID, geo.Edit{Name: &want.Name, Kind: &want.Kind, Geom: &square}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("edit: %+v %v", got, err)
	}

	other := geo.NewStore(pool, uuid.NewString())
	if _, err := other.Update(ctx, allow.ID, geo.Edit{Active: &off}); !errors.Is(err, geo.ErrNotFound) {
		t.Fatalf("other workspace update: %v", err)
	}
	if _, err := other.Delete(ctx, allow.ID); !errors.Is(err, geo.ErrNotFound) {
		t.Fatalf("other workspace delete: %v", err)
	}
	if got, err := store.Delete(ctx, allow.ID); err != nil || got.Name != "สนาม" {
		t.Fatalf("delete: %+v %v", got, err)
	}
	if _, err := store.Delete(ctx, allow.ID); !errors.Is(err, geo.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}
