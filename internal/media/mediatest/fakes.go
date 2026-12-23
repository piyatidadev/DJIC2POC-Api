// Package mediatest has in-memory fakes of the media module's ports.
package mediatest

import (
	"bytes"
	"context"
	"io"
	"sort"
	"strconv"
	"sync"
	"time"

	"gitlab.com/djic2poc/djic2poc-api/internal/media/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/media/usecase"
)

// Store is an in-memory usecase.Store. Filters support lens, aircraft,
// kind, time range, location and the keyset cursor.
type Store struct {
	mu    sync.Mutex
	Files map[string]domain.File
	seq   int
}

func NewStore() *Store { return &Store{Files: map[string]domain.File{}} }

var _ usecase.Store = (*Store)(nil)

func (s *Store) Insert(_ context.Context, f domain.File) (domain.File, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.Files {
		if x.WorkspaceID == f.WorkspaceID && x.Fingerprint == f.Fingerprint {
			return x, false, nil
		}
	}
	s.seq++
	f.ID = "00000000-0000-4000-8000-" + pad(s.seq)
	f.TakenAt = f.UploadedAt
	if f.CreatedTime != nil {
		f.TakenAt = *f.CreatedTime
	}
	s.Files[f.ID] = f
	return f, true, nil
}

func pad(n int) string {
	v := strconv.Itoa(n)
	for len(v) < 12 {
		v = "0" + v
	}
	return v
}

func (s *Store) FingerprintExists(_ context.Context, ws, fp string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.Files {
		if x.WorkspaceID == ws && x.Fingerprint == fp {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) ExistingTinyFingerprints(_ context.Context, ws string, fps []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, fp := range fps {
		for _, x := range s.Files {
			if x.WorkspaceID == ws && x.TinyFingerprint != nil && *x.TinyFingerprint == fp {
				out = append(out, fp)
				break
			}
		}
	}
	return out, nil
}

func (s *Store) Get(_ context.Context, ws, id string) (domain.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.Files[id]
	if !ok || f.WorkspaceID != ws {
		return domain.File{}, domain.ErrNotFound
	}
	return f, nil
}

func match(f domain.File, flt domain.Filter) bool {
	if f.WorkspaceID != flt.WorkspaceID {
		return false
	}
	if len(flt.Lenses) > 0 && !contains(flt.Lenses, f.Lens) {
		return false
	}
	if len(flt.AircraftSNs) > 0 && (f.AircraftSN == nil || !contains(flt.AircraftSNs, *f.AircraftSN)) {
		return false
	}
	if flt.Kind != "" && f.Kind != flt.Kind {
		return false
	}
	if flt.From != nil && f.TakenAt.Before(*flt.From) {
		return false
	}
	if flt.To != nil && !f.TakenAt.Before(*flt.To) {
		return false
	}
	if (flt.HasLocation || flt.BBox != nil) && f.Lat == nil {
		return false
	}
	if b := flt.BBox; b != nil && (*f.Lng < b.MinLng || *f.Lng > b.MaxLng || *f.Lat < b.MinLat || *f.Lat > b.MaxLat) {
		return false
	}
	if a := flt.After; a != nil && !f.TakenAt.Before(a.TakenAt) && (!f.TakenAt.Equal(a.TakenAt) || f.ID >= a.ID) {
		return false
	}
	return true
}

func contains[T comparable](xs []T, v T) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func (s *Store) sorted(flt domain.Filter) []domain.File {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.File
	for _, f := range s.Files {
		if match(f, flt) {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].TakenAt.Equal(out[j].TakenAt) {
			return out[i].TakenAt.After(out[j].TakenAt)
		}
		return out[i].ID > out[j].ID
	})
	if flt.Limit > 0 && len(out) > flt.Limit {
		out = out[:flt.Limit]
	}
	return out
}

func (s *Store) List(_ context.Context, f domain.Filter) ([]domain.File, error) {
	return s.sorted(f), nil
}

func (s *Store) Points(_ context.Context, f domain.Filter) ([]domain.Point, error) {
	f.HasLocation = true
	var out []domain.Point
	for _, x := range s.sorted(f) {
		p := domain.Point{ID: x.ID, Lat: *x.Lat, Lng: *x.Lng, Kind: x.Kind, AircraftSN: x.AircraftSN, TakenAt: x.TakenAt}
		if x.Lens != "" {
			l := x.Lens
			p.Lens = &l
		}
		out = append(out, p)
	}
	return out, nil
}

func (s *Store) Facets(_ context.Context, ws string) (domain.Facets, error) {
	all := s.sorted(domain.Filter{WorkspaceID: ws})
	return domain.Facets{Total: int64(len(all)), Aircraft: []domain.AircraftFacet{}, Lenses: []domain.LensFacet{}}, nil
}

func (s *Store) ThumbTodo(_ context.Context, limit int) ([]domain.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.File
	for _, f := range s.Files {
		if f.ThumbKey == nil && f.Kind == domain.KindPhoto && f.ThumbTries < 3 && len(out) < limit {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *Store) SetThumb(_ context.Context, id, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.Files[id]
	f.ThumbKey = &key
	s.Files[id] = f
	return nil
}

func (s *Store) ThumbFailed(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.Files[id]
	f.ThumbTries++
	s.Files[id] = f
	return nil
}

func (s *Store) DeleteBefore(_ context.Context, t time.Time, limit int) ([]domain.File, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.File
	for id, f := range s.Files {
		if f.UploadedAt.Before(t) && len(out) < limit {
			out = append(out, f)
			delete(s.Files, id)
		}
	}
	return out, nil
}

// Objects is an in-memory usecase.Objects.
type Objects struct {
	mu       sync.Mutex
	Data     map[string][]byte // "bucket/key"
	Prefixes []string          // prefixes given to UploadCredentials
	Fail     error             // returned by UploadCredentials and Stat when set
}

func NewObjects() *Objects { return &Objects{Data: map[string][]byte{}} }

var _ usecase.Objects = (*Objects)(nil)

func (o *Objects) MediaBucket() string { return "c2-media" }
func (o *Objects) ThumbBucket() string { return "c2-thumbs" }
func (o *Objects) Endpoint() string    { return "https://c2.test:9000" }
func (o *Objects) Region() string      { return "us-east-1" }

func (o *Objects) UploadCredentials(_ context.Context, prefix string, ttl time.Duration) (usecase.UploadCredentials, error) {
	if o.Fail != nil {
		return usecase.UploadCredentials{}, o.Fail
	}
	o.mu.Lock()
	o.Prefixes = append(o.Prefixes, prefix)
	o.mu.Unlock()
	return usecase.UploadCredentials{AccessKeyID: "AK", SecretAccessKey: "SK", SessionToken: "TOKEN", Expire: ttl}, nil
}

func (o *Objects) Stat(_ context.Context, bucket, key string) (int64, error) {
	if o.Fail != nil {
		return 0, o.Fail
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	b, ok := o.Data[bucket+"/"+key]
	if !ok {
		return 0, domain.ErrObjectMissing
	}
	return int64(len(b)), nil
}

func (o *Objects) Get(_ context.Context, bucket, key string) (io.ReadCloser, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, ok := o.Data[bucket+"/"+key]
	if !ok {
		return nil, domain.ErrObjectMissing
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (o *Objects) Put(_ context.Context, bucket, key string, data []byte, _ string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Data[bucket+"/"+key] = data
	return nil
}

func (o *Objects) Remove(_ context.Context, bucket string, keys []string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, k := range keys {
		delete(o.Data, bucket+"/"+k)
	}
	return nil
}

func (o *Objects) PresignGet(_ context.Context, bucket, key string, _ time.Duration, name string) (string, error) {
	u := "https://c2.test:9000/" + bucket + "/" + key + "?sig=x"
	if name != "" {
		u += "&dl=" + name
	}
	return u, nil
}

// Devices answers ActiveDevice from a set.
type Devices map[string]bool

func (d Devices) ActiveDevice(_ context.Context, sn string) (bool, error) { return d[sn], nil }
