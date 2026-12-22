//go:build integration

// Runs the media Store against PostgreSQL with PostGIS:
//
//	TEST_PG_DSN=postgres://postgres:develop@localhost:5434/c2_test?sslmode=disable \
//	  go test -tags integration ./internal/media/repository/
//
// It drives the real usecase.Service over the Store (objects stay in
// memory), so the SQL, migration 0007 and the filters are exercised together.
package repository_test

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/media/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/mediatest"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/repository"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/thumb"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
	"gitlab.com/djic2poc/djic2poc-api/internal/platform/db"
)

type pgEnv struct {
	svc   *usecase.Service
	store *repository.Store
	obj   *mediatest.Objects
	pool  *pgxpool.Pool
	ws    string
	rc    usecase.Pilot
	ac    [2]string
	now   time.Time
}

func newPG(t *testing.T) *pgEnv {
	t.Helper()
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
		t.Fatalf("migrate: %v", err)
	}
	// Own workspace and devices per test, so tests never see each other's rows.
	e := &pgEnv{store: repository.NewStore(pool), obj: mediatest.NewObjects(), pool: pool, ws: uuid.NewString(),
		now: time.Now().UTC().Truncate(time.Microsecond)}
	tag := strings.ToUpper(strings.ReplaceAll(uuid.NewString(), "-", "")[:10])
	rcSN, ac1, ac2 := "RC"+tag, "AA"+tag, "AB"+tag
	for _, d := range []struct{ sn, kind, callsign string }{{rcSN, "rc", ""}, {ac1, "aircraft", "Alpha-" + tag[:4]}, {ac2, "aircraft", ""}} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO device (sn, workspace_id, kind, domain, type, sub_type, status, callsign, model_name)
			 VALUES ($1, $2, $3, 0, 99, 1, 'active', NULLIF($4, ''), 'Matrice 4T')`,
			d.sn, e.ws, d.kind, d.callsign); err != nil {
			t.Fatal(err)
		}
	}
	e.rc = usecase.Pilot{RCSN: rcSN, WorkspaceID: e.ws, Active: true}
	e.ac = [2]string{ac1, ac2}
	e.svc = usecase.New(usecase.Deps{
		Store: e.store, Objects: e.obj, Devices: mediatest.Devices{ac1: true, ac2: true},
		Thumb: thumb.Make, Log: zerolog.Nop(), Now: func() time.Time { return e.now },
		WorkspaceID: e.ws, LocalTZ: time.UTC,
	})
	return e
}

func (e *pgEnv) upload(t *testing.T, name, sn string, taken time.Time, lat, lng float64) domain.File {
	t.Helper()
	in := usecase.UploadCallback{
		ObjectKey: usecase.Prefix(e.ws, e.rc.RCSN) + "/" + name, Name: name, Fingerprint: "fp-" + name,
		Ext:      usecase.Extension{SN: sn, TinyFingerprint: "tiny-" + name, DroneModelKey: "0-99-1"},
		Metadata: usecase.Metadata{CreatedTime: taken.Format(time.RFC3339)},
	}
	if lat != 0 {
		in.Metadata.ShootPosition = &struct {
			Lat usecase.FlexFloat `json:"lat"`
			Lng usecase.FlexFloat `json:"lng"`
		}{}
		_ = in.Metadata.ShootPosition.Lat.UnmarshalJSON([]byte(ftoa(lat)))
		_ = in.Metadata.ShootPosition.Lng.UnmarshalJSON([]byte(ftoa(lng)))
	}
	var b bytes.Buffer
	_ = jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 800, 600)), nil)
	e.obj.Data["c2-media/"+in.ObjectKey] = b.Bytes()
	f, err := e.svc.UploadCallback(context.Background(), e.rc, e.ws, in)
	if err != nil {
		t.Fatalf("upload %s: %v", name, err)
	}
	return f
}

func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func TestUploadListFilterPage(t *testing.T) {
	e := newPG(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)
	f1 := e.upload(t, "DJI_20261221100000_0001_W.JPG", e.ac[0], base, 13.75, 100.50)
	e.upload(t, "DJI_20261221100100_0002_Z.JPG", e.ac[0], base.Add(time.Minute), 13.76, 100.51)
	e.upload(t, "DJI_20261221100200_0003_T.JPG", e.ac[1], base.Add(2*time.Minute), 18.79, 98.98)
	e.upload(t, "DJI_20261221100300_0004_W.JPG", e.ac[1], base.Add(3*time.Minute), 0, 0)
	e.upload(t, "DJI_20261221100400_0005_V.MP4", e.ac[0], base.Add(4*time.Minute), 13.77, 100.52)

	if f1.Lens != domain.LensWide || f1.Kind != domain.KindPhoto || f1.Lat == nil || *f1.Lat != 13.75 ||
		!f1.TakenAt.Equal(base) || f1.AircraftCallsign == nil || f1.AircraftModel == nil {
		t.Fatalf("stored: %+v", f1)
	}
	// Duplicate report: same row.
	again := e.upload(t, "DJI_20261221100000_0001_W.JPG", e.ac[0], base, 13.75, 100.50)
	if again.ID != f1.ID {
		t.Fatal("duplicate fingerprint stored twice")
	}
	got, err := e.svc.TinyFingerprints(ctx, e.rc, e.ws, []string{"tiny-DJI_20261221100000_0001_W.JPG", "nope"})
	if err != nil || len(got) != 1 {
		t.Fatalf("tiny: %v %v", got, err)
	}

	// Paging over all 5 in taken_at order, newest first.
	var names []string
	var cur *domain.Cursor
	for i := 0; i < 5; i++ {
		p, err := e.svc.List(ctx, domain.Filter{Limit: 2, After: cur})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range p.Items {
			names = append(names, it.Name)
		}
		if p.NextCursor == nil {
			break
		}
		if cur, err = usecase.DecodeCursor(*p.NextCursor); err != nil {
			t.Fatal(err)
		}
	}
	if len(names) != 5 || names[0] != "DJI_20261221100400_0005_V.MP4" || names[4] != "DJI_20261221100000_0001_W.JPG" {
		t.Fatalf("order %v", names)
	}

	count := func(f domain.Filter) int {
		t.Helper()
		p, err := e.svc.List(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return len(p.Items)
	}
	from, to := base.Add(time.Minute), base.Add(3*time.Minute)
	for name, c := range map[string]struct {
		f    domain.Filter
		want int
	}{
		"lens wide":      {domain.Filter{Lenses: []domain.Lens{domain.LensWide}}, 2},
		"lens wide+ir":   {domain.Filter{Lenses: []domain.Lens{domain.LensWide, domain.LensIR}}, 3},
		"aircraft 2":     {domain.Filter{AircraftSNs: []string{e.ac[1]}}, 2},
		"video":          {domain.Filter{Kind: domain.KindVideo}, 1},
		"time window":    {domain.Filter{From: &from, To: &to}, 2},
		"has location":   {domain.Filter{HasLocation: true}, 4},
		"bbox bangkok":   {domain.Filter{BBox: &domain.BBox{MinLng: 100, MinLat: 13, MaxLng: 101, MaxLat: 14}}, 3},
		"wide in bkk a1": {domain.Filter{Lenses: []domain.Lens{domain.LensWide}, AircraftSNs: []string{e.ac[0]}, BBox: &domain.BBox{MinLng: 100, MinLat: 13, MaxLng: 101, MaxLat: 14}}, 1},
	} {
		if got := count(c.f); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}

	pts, err := e.svc.Points(ctx, domain.Filter{})
	if err != nil || len(pts.Items) != 4 {
		t.Fatalf("points %v %d", err, len(pts.Items))
	}
	fc, err := e.svc.Facets(ctx)
	if err != nil || fc.Total != 5 || len(fc.Aircraft) != 2 || len(fc.Lenses) != 4 || fc.Oldest == nil {
		t.Fatalf("facets %v %+v", err, fc)
	}

	// Thumbnails: worker sweep marks rows done.
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	go e.svc.RunThumbs(tctx)
	for {
		todo := 0
		if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM media_file WHERE workspace_id = $1 AND thumb_key IS NULL AND kind = 'photo'`, e.ws).Scan(&todo); err != nil {
			t.Fatal(err)
		}
		if todo == 0 {
			break
		}
		if tctx.Err() != nil {
			t.Fatalf("%d thumbnails missing", todo)
		}
		time.Sleep(20 * time.Millisecond)
	}
	v, err := e.svc.Get(ctx, f1.ID)
	if err != nil || v.ThumbURL == nil || v.DownloadURL == nil {
		t.Fatalf("get %v %+v", err, v)
	}
}

func TestCleanupAndThumbFailure(t *testing.T) {
	e := newPG(t)
	ctx := context.Background()
	f := e.upload(t, "DJI_20261221100000_0001_W.JPG", e.ac[0], e.now, 13.7, 100.5)
	if err := e.store.ThumbFailed(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.store.Get(ctx, e.ws, f.ID)
	if got.ThumbTries != 1 {
		t.Fatalf("tries %d", got.ThumbTries)
	}
	// Retention is global (all workspaces), so only check our row goes.
	if _, err := e.pool.Exec(ctx, `UPDATE media_file SET uploaded_at = now() - interval '400 days' WHERE id = $1`, f.ID); err != nil {
		t.Fatal(err)
	}
	e.now = time.Now()
	if _, err := e.svc.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Get(ctx, e.ws, f.ID); err == nil {
		t.Fatal("old file kept")
	}
}
