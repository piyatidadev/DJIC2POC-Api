package usecase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"gitlab.com/djic2poc/djic2poc-api/internal/media/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/mediatest"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/thumb"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
)

const ws = "f307e8fb-6498-4ec8-a119-90bb831ce5fd"

var bkk = time.FixedZone("ICT", 7*3600)

type env struct {
	svc   *usecase.Service
	store *mediatest.Store
	obj   *mediatest.Objects
	now   time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{store: mediatest.NewStore(), obj: mediatest.NewObjects(), now: time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC)}
	e.svc = usecase.New(usecase.Deps{
		Store: e.store, Objects: e.obj, Devices: mediatest.Devices{"AC1": true, "AC2": true},
		Thumb: thumb.Make, Log: zerolog.Nop(), Now: func() time.Time { return e.now },
		WorkspaceID: ws, LocalTZ: bkk,
	})
	return e
}

var rc = usecase.Pilot{RCSN: "RC1", WorkspaceID: ws, Active: true}

func jpg(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 1024, 768)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func callback(t *testing.T, raw string) usecase.UploadCallback {
	t.Helper()
	var in usecase.UploadCallback
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	return in
}

const sample = `{
  "object_key": "ws/` + ws + `/RC1/DJI_20261221120000_0001_W.JPG",
  "name": "DJI_20261221120000_0001_W.JPG", "path": "DJI_202612211200_001",
  "fingerprint": "fp1", "sub_file_type": "NORMAL",
  "ext": {"sn": "AC1", "drone_model_key": "0-99-1", "payload_model_key": "1-88-0",
          "is_original": true, "tinny_fingerprint": "tiny1", "flight_id": "dji-flight"},
  "metadata": {"absolute_altitude": 56.9, "relative_altitude": "41.3", "gimbal_yaw_degree": "-91.4",
               "created_time": "2026-12-21 12:00:00", "shoot_position": {"lat": 13.75, "lng": 100.5}}
}`

func TestSTSOnlyOwnPrefix(t *testing.T) {
	e := newEnv(t)
	r, err := e.svc.STS(context.Background(), rc, ws)
	if err != nil {
		t.Fatal(err)
	}
	if r.ObjectKeyPrefix != "ws/"+ws+"/RC1" || r.Provider != "minio" || r.Bucket != "c2-media" ||
		r.Credentials.SecurityToken != "TOKEN" || r.Credentials.Expire != 3600 {
		t.Fatalf("%+v", r)
	}
	if e.obj.Prefixes[0] != r.ObjectKeyPrefix {
		t.Fatal("keys not limited to the prefix")
	}
}

func TestPilotChecks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.svc.STS(ctx, rc, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, domain.ErrWorkspace) {
		t.Fatalf("other workspace: %v", err)
	}
	pending := rc
	pending.Active = false
	if _, err := e.svc.STS(ctx, pending, ws); !errors.Is(err, domain.ErrDeviceNotOK) {
		t.Fatalf("pending rc: %v", err)
	}
	e.obj.Fail = errors.New("down")
	if _, err := e.svc.STS(ctx, rc, ws); !errors.Is(err, domain.ErrStorageDown) {
		t.Fatalf("minio down: %v", err)
	}
}

func TestUploadCallbackStoresMetadata(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	in := callback(t, sample)
	e.obj.Data["c2-media/"+in.ObjectKey] = jpg(t)

	f, err := e.svc.UploadCallback(ctx, rc, ws, in)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 21, 12, 0, 0, 0, bkk)
	switch {
	case f.Lens != domain.LensWide, f.Kind != domain.KindPhoto:
		t.Errorf("lens/kind %q %q", f.Lens, f.Kind)
	case f.AircraftSN == nil || *f.AircraftSN != "AC1", f.RCSN == nil || *f.RCSN != "RC1":
		t.Error("sn")
	case *f.Lat != 13.75 || *f.Lng != 100.5:
		t.Error("position")
	case *f.RelativeAlt != 41.3 || *f.GimbalYaw != -91.4 || *f.AbsoluteAlt != 56.9:
		t.Error("altitudes / yaw")
	case f.CreatedTime == nil || !f.CreatedTime.Equal(want):
		t.Errorf("created_time %v", f.CreatedTime)
	case f.SubFileType == nil || *f.SubFileType != 0:
		t.Error("sub_file_type")
	case f.FlightID != nil:
		t.Error("DJI flight ids are not ours")
	case f.SizeBytes == nil || *f.SizeBytes == 0:
		t.Error("size")
	}

	// Reported again: same row, nothing new.
	again, err := e.svc.UploadCallback(ctx, rc, ws, in)
	if err != nil || again.ID != f.ID || len(e.store.Files) != 1 {
		t.Fatalf("duplicate: %v %v %d", err, again.ID, len(e.store.Files))
	}
	// fast-upload and tiny-fingerprints now know it.
	if ok, _ := e.svc.FastUpload(ctx, rc, ws, "fp1"); !ok {
		t.Error("fast-upload should find fp1")
	}
	if ok, _ := e.svc.FastUpload(ctx, rc, ws, "fp2"); ok {
		t.Error("fast-upload found fp2")
	}
	got, _ := e.svc.TinyFingerprints(ctx, rc, ws, []string{"tiny1", "tiny2"})
	if len(got) != 1 || got[0] != "tiny1" {
		t.Errorf("tiny %v", got)
	}
}

func TestUploadCallbackRejects(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	base := callback(t, sample)

	other := base
	other.ObjectKey = "ws/" + ws + "/RC2/x.JPG"
	if _, err := e.svc.UploadCallback(ctx, rc, ws, other); err == nil {
		t.Error("another controller's folder accepted")
	}
	dots := base
	dots.ObjectKey = "ws/" + ws + "/RC1/../RC2/x.JPG"
	if _, err := e.svc.UploadCallback(ctx, rc, ws, dots); err == nil {
		t.Error("path with .. accepted")
	}
	if _, err := e.svc.UploadCallback(ctx, rc, ws, base); !errors.Is(err, domain.ErrObjectMissing) {
		t.Errorf("object not uploaded: %v", err)
	}
	e.obj.Data["c2-media/"+base.ObjectKey] = []byte("x")
	unknown := base
	unknown.Ext.SN = "NOTAPPROVED"
	if _, err := e.svc.UploadCallback(ctx, rc, ws, unknown); !errors.Is(err, domain.ErrDeviceNotOK) {
		t.Errorf("unapproved aircraft: %v", err)
	}
}

func TestNoGPSAndVideo(t *testing.T) {
	e := newEnv(t)
	in := callback(t, `{"object_key":"ws/`+ws+`/RC1/DJI_20261221120000_0002_T.MP4","name":"DJI_20261221120000_0002_T.MP4",
		"fingerprint":"fpv","metadata":{"shoot_position":{"lat":0,"lng":0},"created_time":"2026-12-21T05:00:00Z"}}`)
	e.obj.Data["c2-media/"+in.ObjectKey] = []byte("video")
	f, err := e.svc.UploadCallback(context.Background(), rc, ws, in)
	if err != nil {
		t.Fatal(err)
	}
	if f.Lat != nil || f.Kind != domain.KindVideo || f.Lens != domain.LensIR || f.AircraftSN != nil {
		t.Fatalf("%+v", f)
	}
}

func seed(t *testing.T, e *env) {
	t.Helper()
	ctx := context.Background()
	for i, c := range []struct{ name, sn string }{
		{"DJI_20261221100000_0001_W.JPG", "AC1"},
		{"DJI_20261221100100_0002_Z.JPG", "AC1"},
		{"DJI_20261221100200_0003_T.JPG", "AC2"},
		{"DJI_20261221100300_0004_W.JPG", "AC2"},
		{"DJI_20261221100400_0005_W.JPG", "AC1"},
	} {
		in := callback(t, sample)
		in.Name, in.Fingerprint, in.Ext.SN = c.name, "fp-"+c.name, c.sn
		in.ObjectKey = "ws/" + ws + "/RC1/" + c.name
		in.Metadata.CreatedTime = time.Date(2026, 12, 21, 10, i, 0, 0, bkk).Format(time.RFC3339)
		e.obj.Data["c2-media/"+in.ObjectKey] = jpg(t)
		if _, err := e.svc.UploadCallback(ctx, rc, ws, in); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListFiltersAndPages(t *testing.T) {
	e := newEnv(t)
	seed(t, e)
	ctx := context.Background()

	p, err := e.svc.List(ctx, domain.Filter{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 || p.NextCursor == nil || p.Items[0].Name != "DJI_20261221100400_0005_W.JPG" {
		t.Fatalf("page 1: %+v", p)
	}
	cur, err := usecase.DecodeCursor(*p.NextCursor)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{p.Items[0].ID: true, p.Items[1].ID: true}
	for cur != nil {
		p, err = e.svc.List(ctx, domain.Filter{Limit: 2, After: cur})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range p.Items {
			if seen[it.ID] {
				t.Fatal("row repeated across pages")
			}
			seen[it.ID] = true
		}
		cur = nil
		if p.NextCursor != nil {
			cur, _ = usecase.DecodeCursor(*p.NextCursor)
		}
	}
	if len(seen) != 5 {
		t.Fatalf("paged %d of 5", len(seen))
	}

	p, _ = e.svc.List(ctx, domain.Filter{Lenses: []domain.Lens{domain.LensWide}, AircraftSNs: []string{"AC1"}})
	if len(p.Items) != 2 || p.NextCursor != nil {
		t.Fatalf("wide+AC1: %d", len(p.Items))
	}
	from := time.Date(2026, 12, 21, 10, 1, 0, 0, bkk)
	to := time.Date(2026, 12, 21, 10, 3, 0, 0, bkk)
	p, _ = e.svc.List(ctx, domain.Filter{From: &from, To: &to})
	if len(p.Items) != 2 {
		t.Fatalf("time range: %d", len(p.Items))
	}
	if p.Items[0].ThumbURL != nil {
		t.Error("thumb url before the thumbnail exists")
	}

	if _, err := e.svc.List(ctx, domain.Filter{Lenses: []domain.Lens{"fisheye"}}); err == nil {
		t.Error("bad lens accepted")
	}
	if _, err := e.svc.List(ctx, domain.Filter{From: &to, To: &from}); err == nil {
		t.Error("reversed range accepted")
	}
}

func TestPointsAndGet(t *testing.T) {
	e := newEnv(t)
	seed(t, e)
	ctx := context.Background()
	pts, err := e.svc.Points(ctx, domain.Filter{BBox: &domain.BBox{MinLng: 100, MinLat: 13, MaxLng: 101, MaxLat: 14}})
	if err != nil || len(pts.Items) != 5 || pts.Truncated {
		t.Fatalf("%v %+v", err, pts)
	}
	pts, _ = e.svc.Points(ctx, domain.Filter{BBox: &domain.BBox{MinLng: 0, MinLat: 0, MaxLng: 1, MaxLat: 1}})
	if len(pts.Items) != 0 {
		t.Fatal("bbox ignored")
	}
	v, err := e.svc.Get(ctx, pts0(t, e))
	if err != nil || v.URL == nil || v.DownloadURL == nil {
		t.Fatalf("get: %v %+v", err, v)
	}
	if _, err := e.svc.Get(ctx, "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("bad id")
	}
}

func pts0(t *testing.T, e *env) string {
	t.Helper()
	for id := range e.store.Files {
		return id
	}
	t.Fatal("empty")
	return ""
}

func TestThumbnailsAndCleanup(t *testing.T) {
	e := newEnv(t)
	seed(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.svc.RunThumbs(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		todo, _ := e.store.ThumbTodo(context.Background(), 10)
		if len(todo) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("thumbnails not made")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	p, _ := e.svc.List(context.Background(), domain.Filter{})
	for _, it := range p.Items {
		if it.ThumbURL == nil {
			t.Fatal("missing thumb url")
		}
	}
	var thumb []byte
	for k, v := range e.obj.Data {
		if len(k) > 9 && k[:9] == "c2-thumbs" {
			thumb = v
		}
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(thumb))
	if err != nil || cfg.Width != 512 || cfg.Height != 384 {
		t.Fatalf("thumb %v %dx%d", err, cfg.Width, cfg.Height)
	}

	// A year later everything goes, objects included.
	e.now = e.now.AddDate(1, 0, 1)
	n, err := e.svc.Cleanup(context.Background())
	if err != nil || n != 5 || len(e.obj.Data) != 0 {
		t.Fatalf("cleanup %d %v, %d objects left", n, err, len(e.obj.Data))
	}
}

func TestThumbFailureCounted(t *testing.T) {
	e := newEnv(t)
	in := callback(t, sample)
	e.obj.Data["c2-media/"+in.ObjectKey] = []byte("not a jpeg")
	if _, err := e.svc.UploadCallback(context.Background(), rc, ws, in); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	e.svc.RunThumbs(ctx) // initial sweep + queued id
	for _, f := range e.store.Files {
		if f.ThumbTries == 0 || f.ThumbKey != nil {
			t.Fatalf("tries %d", f.ThumbTries)
		}
	}
}

func TestParseDJITime(t *testing.T) {
	for _, v := range []string{"2026-12-21 12:00:00", "2026-12-21T12:00:00+07:00", "2026:12:21 12:00:00", "1797829200000"} {
		got, ok := usecase.ParseDJITime(v, bkk)
		if !ok || !got.Equal(time.Date(2026, 12, 21, 12, 0, 0, 0, bkk)) {
			t.Errorf("%q → %v %v", v, got, ok)
		}
	}
	if _, ok := usecase.ParseDJITime("yesterday", bkk); ok {
		t.Error("garbage parsed")
	}
}
