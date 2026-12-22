package domain

import (
	"encoding/json"
	"testing"
)

func TestTopoAcceptsStringAndNumberEnums(t *testing.T) {
	var tp Topo
	raw := `{"domain":"2","type":174,"sub_type":"0","sub_devices":[{"sn":"ABC123","domain":0,"type":"99","sub_type":1}]}`
	if err := json.Unmarshal([]byte(raw), &tp); err != nil {
		t.Fatal(err)
	}
	if tp.Domain != 2 || tp.Type != 174 || tp.SubType != 0 {
		t.Fatalf("gateway %+v", tp)
	}
	s := tp.SubDevices[0]
	if s.Domain != 0 || s.Type != 99 || s.SubType != 1 {
		t.Fatalf("sub %+v", s)
	}
	if err := json.Unmarshal([]byte(`{"domain":"x"}`), &tp); err == nil {
		t.Fatal("want error for non-numeric domain")
	}
}

func TestLookupModel(t *testing.T) {
	m := LookupModel(0, 99, 1)
	if !m.Known || m.Name != "Matrice 4T" || m.MaxCapability != CapFly || !m.Features.Thermal {
		t.Fatalf("%+v", m)
	}
	if rc := LookupModel(2, 174, 0); rc.Kind != KindRC || rc.MaxCapability != CapView {
		t.Fatalf("%+v", rc)
	}
	u := LookupModel(0, 1, 2)
	if u.Known || u.MaxCapability != CapView || u.Key != "0-1-2" {
		t.Fatalf("%+v", u)
	}
	for _, m := range Models() {
		if m.Kind == KindRC && m.MaxCapability != CapView {
			t.Errorf("%s: controllers must be view only", m.Key)
		}
	}
}

func TestCapabilityAtMost(t *testing.T) {
	if CapFly.AtMost(CapPayload) != CapPayload || CapView.AtMost(CapFly) != CapView {
		t.Fatal("AtMost")
	}
}
