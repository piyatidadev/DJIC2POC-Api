package main

import (
	"testing"
	"time"
)

func TestFlightLoop(t *testing.T) {
	o := options{Radius: 100, Alt: 30, Speed: 10, Ground: 31 * time.Second}
	f := newFlight(o, [2]float64{13.75, 100.5}, 0)
	seen := map[phase]bool{}
	for i := 0; i < 2*3600 && f.flights < 2; i++ { // 0.5 s steps
		f.step(0.5)
		seen[f.phase] = true
		if f.elev < 0 || f.elev > o.Alt {
			t.Fatalf("elevation %v", f.elev)
		}
	}
	if f.flights != 2 {
		t.Fatalf("flights %d", f.flights)
	}
	for p := phaseGround; p <= phaseLanding; p++ {
		if !seen[p] {
			t.Errorf("phase %s never reached", p)
		}
	}
	if f.x != 0 || f.y != 0 {
		t.Fatalf("did not land at home: %v %v", f.x, f.y)
	}
	osd := f.aircraftOSD()
	if osd["mode_code"] != 0 || osd["elevation"].(float64) != 0 {
		t.Fatalf("osd on ground %v", osd)
	}
}

func TestSplitModel(t *testing.T) {
	d, ty, s, err := splitModel("0-99-1")
	if err != nil || d != 0 || ty != 99 || s != 1 {
		t.Fatalf("%d %d %d %v", d, ty, s, err)
	}
	if _, _, _, err := splitModel("0-99"); err == nil {
		t.Fatal("bad key accepted")
	}
}
