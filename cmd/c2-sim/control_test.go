package main

import (
	"math"
	"testing"
)

func TestCloudFlight(t *testing.T) {
	f := newFlight(options{Radius: 100, Alt: 50, Speed: 10, Ground: 40e9}, [2]float64{13.75, 100.5}, 0)
	f.setCloud(true)
	for range 20 {
		f.step(1)
	}
	if f.phase != phaseGround {
		t.Fatalf("took off by itself under cloud control: %v", f.phase)
	}
	p := offset(13.75, 100.5, 200, 100)
	target := point{p[0], p[1], f.homeEll + 60}
	if f.flyTo("fly_to_point", "a", target, 10) == 0 {
		t.Fatal("fly_to_point accepted on the ground")
	}
	if f.takeoffTo("a", target, 10, 20) != 0 {
		t.Fatal("takeoff refused")
	}
	f.step(1)
	if f.x != 0 || f.elev != 3 {
		t.Fatalf("moved off below the safe height: x=%v elev=%v", f.x, f.elev)
	}
	for i := 0; f.phase == phaseFlyTo && i < 100; i++ {
		f.step(1)
	}
	if math.Hypot(f.x-200, f.y-100) > 0.5 || math.Abs(f.elev-60) > 0.1 {
		t.Fatalf("stopped at %v, %v, %v", f.x, f.y, f.elev)
	}
	method, data := f.progress()
	if method != "takeoff_to_point_progress" || data["status"] != "wayline_ok" || data["flight_id"] != "a" {
		t.Fatalf("%s %v", method, data)
	}
	if method, _ := f.progress(); method != "" {
		t.Fatal("reported twice")
	}
	f.setCloud(false)
	if f.phase != phaseRTH {
		t.Fatalf("after release: %v", f.phase)
	}
}
