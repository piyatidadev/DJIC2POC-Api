package domain

import (
	"fmt"
	"sort"
)

// Features are the web console functions a model supports. The console
// shows or hides buttons from these (doc: เปิดหรือปิดปุ่มบนเว็บตามรุ่นเอง),
// and the server checks them again before sending a command.
type Features struct {
	LiveVideo     bool `json:"live_video"`
	CameraControl bool `json:"camera_control"` // photo, record, zoom, gimbal
	Thermal       bool `json:"thermal"`
	Zoom          bool `json:"zoom"`
	FlyTo         bool `json:"fly_to"` // click-to-fly (fly_to_point); the controller needs it too
}

// Model is one row of the capability table, keyed by DJI's
// domain-type-sub_type from update_topo.
type Model struct {
	Key           string     `json:"key"` // e.g. "0-99-1"
	Kind          Kind       `json:"kind"`
	Name          string     `json:"name"`
	MaxCapability Capability `json:"max_capability"`
	Features      Features   `json:"features"`
	Known         bool       `json:"known"` // false for the placeholder of an unlisted model
}

// ModelKeyOf formats DJI's product enum as "domain-type-sub_type".
func ModelKeyOf(domain, typ, subType int) string {
	return fmt.Sprintf("%d-%d-%d", domain, typ, subType)
}

// DJI domain values (Cloud API "product enum").
const (
	DomainAircraft = 0
	DomainPayload  = 1
	DomainRC       = 2
	DomainDock     = 3
)

func aircraft(key, name string, f Features) Model {
	maxCap := CapPayload
	if f.FlyTo {
		maxCap = CapFly
	}
	return Model{Key: key, Kind: KindAircraft, Name: name, MaxCapability: maxCap, Features: f, Known: true}
}

// rcPlus2 is the only listed controller whose Pilot 2 takes flight commands.
const rcPlus2 = "2-174-0"

func rc(key, name string) Model {
	return Model{Key: key, Kind: KindRC, Name: name, MaxCapability: CapView, Known: true, Features: Features{FlyTo: key == rcPlus2}}
}

var (
	visual  = Features{LiveVideo: true, CameraControl: true, Zoom: true, FlyTo: true}
	thermal = Features{LiveVideo: true, CameraControl: true, Zoom: true, Thermal: true, FlyTo: true}
	mapping = Features{LiveVideo: true, CameraControl: true, FlyTo: true}
)

// models is the capability table. Values come from the DJI Cloud API product
// list and the DJI Cloud API demo (cloud-sdk DeviceEnum / DeviceTypeEnum).
// The Matrice 4 series and the RC Plus 2 are taken from the design document
// (0-99-1 = Matrice 4T); confirm them against the first real update_topo.
// FlyTo is the POC's assumption for Pilot 2 + DRC and is checked in the
// click-to-fly spike; turn it off here for any model where it fails.
var models = map[string]Model{
	// aircraft
	"0-60-0":  aircraft("0-60-0", "Matrice 300 RTK", Features{LiveVideo: true, CameraControl: true, Zoom: true, Thermal: true, FlyTo: true}),
	"0-89-0":  aircraft("0-89-0", "Matrice 350 RTK", Features{LiveVideo: true, CameraControl: true, Zoom: true, Thermal: true, FlyTo: true}),
	"0-67-0":  aircraft("0-67-0", "Matrice 30", visual),
	"0-67-1":  aircraft("0-67-1", "Matrice 30T", thermal),
	"0-77-0":  aircraft("0-77-0", "Mavic 3 Enterprise", visual),
	"0-77-1":  aircraft("0-77-1", "Mavic 3 Thermal", thermal),
	"0-77-2":  aircraft("0-77-2", "Mavic 3 Multispectral", mapping),
	"0-91-0":  aircraft("0-91-0", "Matrice 3D", visual),
	"0-91-1":  aircraft("0-91-1", "Matrice 3TD", thermal),
	"0-99-0":  aircraft("0-99-0", "Matrice 4E", visual),
	"0-99-1":  aircraft("0-99-1", "Matrice 4T", thermal),
	"0-100-0": aircraft("0-100-0", "Matrice 4D", visual),
	"0-100-1": aircraft("0-100-1", "Matrice 4TD", thermal),
	// remote controllers (gateways running Pilot 2)
	"2-56-0":  rc("2-56-0", "DJI Smart Controller Enterprise"),
	"2-119-0": rc("2-119-0", "DJI RC Plus"),
	"2-144-0": rc("2-144-0", "DJI RC Pro Enterprise"),
	rcPlus2:   rc(rcPlus2, "DJI RC Plus 2 Enterprise"),
}

// LookupModel returns the table row for a product enum. An unlisted model
// gets a placeholder that only allows viewing, so a new aircraft can still be
// approved and watched before the table is updated.
func LookupModel(domain, typ, subType int) Model {
	key := ModelKeyOf(domain, typ, subType)
	if m, ok := models[key]; ok {
		return m
	}
	k := KindAircraft
	if domain == DomainRC {
		k = KindRC
	}
	return Model{
		Key: key, Kind: k, Name: "ไม่ทราบรุ่น (" + key + ")", MaxCapability: CapView,
		Features: Features{LiveVideo: k == KindAircraft},
	}
}

// Models returns the whole table sorted by key, for GET /fleet/models.
func Models() []Model {
	out := make([]Model, 0, len(models))
	for _, m := range models {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
