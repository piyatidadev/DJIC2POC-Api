package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	authdomain "gitlab.com/djic2poc/djic2poc-api/internal/auth/domain"
	"gitlab.com/djic2poc/djic2poc-api/internal/telemetry/domain"
)

const flightA, flightB = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"

type fakeHistory struct {
	filter domain.FlightFilter
	points []domain.Point
}

func (f *fakeHistory) Flights(_ context.Context, q domain.FlightFilter) ([]domain.FlightSummary, error) {
	f.filter = q
	all := []domain.FlightSummary{{ID: flightA}, {ID: flightB}}
	return all[:min(q.Limit, len(all))], nil
}

func (f *fakeHistory) Track(_ context.Context, id string) ([]domain.Point, error) {
	if id != flightA {
		return nil, domain.ErrFlightNotFound
	}
	return f.points, nil
}

// get calls path as a viewer, the lowest role.
func (r *rig) get(t *testing.T, path string) (int, string) {
	t.Helper()
	tok, _, err := r.issuer.Issue(authdomain.User{ID: "u1", Username: "viewer1", Role: authdomain.RoleViewer})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := r.app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestFlightsList(t *testing.T) {
	r := newRig(t)
	for _, p := range []string{"/api/v1/flights", "/api/v1/flights/" + flightA + "/track"} {
		if res, _ := r.app.Test(httptest.NewRequest(http.MethodGet, p, nil)); res.StatusCode != 401 {
			t.Fatalf("%s without a token: %d", p, res.StatusCode)
		}
	}
	var page struct {
		Items []domain.FlightSummary `json:"items"`
		Next  *string                `json:"next_cursor"`
	}
	code, body := r.get(t, "/api/v1/flights?limit=1&aircraft_sn=SN1")
	_ = json.Unmarshal([]byte(body), &page)
	if code != 200 || len(page.Items) != 1 || page.Next == nil || *page.Next != flightA || r.history.filter.AircraftSN != "SN1" {
		t.Fatalf("%d %s", code, body)
	}
	code, body = r.get(t, "/api/v1/flights?limit=9999&cursor="+flightA)
	_ = json.Unmarshal([]byte(body), &page)
	if code != 200 || page.Next != nil || r.history.filter.After != flightA || r.history.filter.Limit != flightsMax+1 {
		t.Fatalf("%d %s %+v", code, body, r.history.filter)
	}
	for _, q := range []string{"limit=0", "limit=x", "cursor=x"} {
		if code, body := r.get(t, "/api/v1/flights?"+q); code != 400 {
			t.Fatalf("%s: %d %s", q, code, body)
		}
	}
}

func TestFlightTrack(t *testing.T) {
	r := newRig(t)
	e := 12.5
	at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	r.history.points = []domain.Point{{TS: at, Lat: 13.7, Lng: 100.5}, {TS: at.Add(time.Second), Lat: 13.8, Lng: 100.6, Elevation: &e}}
	want := `{"geometry":{"coordinates":[[100.5,13.7],[100.6,13.8]],"type":"LineString"},"properties":{"flight_id":"` + flightA +
		`","ts":["2026-12-22T10:00:00Z","2026-12-22T10:00:01Z"],"elevation":[null,12.5],"h_speed":[null,null],` +
		`"heading":[null,null],"battery":[null,null],"mode_code":[null,null]},"type":"Feature"}`
	if code, body := r.get(t, "/api/v1/flights/"+flightA+"/track"); code != 200 || body != want {
		t.Fatalf("%d %s", code, body)
	}
	r.history.points = r.history.points[:1]
	var f struct {
		Geometry   any
		Properties struct{ TS []string }
	}
	code, body := r.get(t, "/api/v1/flights/"+flightA+"/track")
	if err := json.Unmarshal([]byte(body), &f); err != nil || code != 200 || f.Geometry != nil || f.Properties.TS == nil || len(f.Properties.TS) != 0 {
		t.Fatalf("one point: %d %s", code, body)
	}
	for _, id := range []string{flightB, "nope"} {
		if code, _ := r.get(t, "/api/v1/flights/"+id+"/track"); code != 404 {
			t.Fatalf("%s: %d", id, code)
		}
	}
}
