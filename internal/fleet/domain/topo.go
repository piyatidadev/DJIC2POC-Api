package domain

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// Topo is the data of an update_topo message that a gateway (remote
// controller running Pilot 2) publishes on sys/product/{gateway_sn}/status
// whenever it connects or its aircraft changes. An empty SubDevices means the
// aircraft disconnected.
type Topo struct {
	Domain       FlexInt   `json:"domain"`
	Type         FlexInt   `json:"type"`
	SubType      FlexInt   `json:"sub_type"`
	ThingVersion string    `json:"thing_version"`
	SubDevices   []TopoSub `json:"sub_devices"`
}

type TopoSub struct {
	SN           string  `json:"sn"`
	Domain       FlexInt `json:"domain"`
	Type         FlexInt `json:"type"`
	SubType      FlexInt `json:"sub_type"`
	Index        string  `json:"index"`
	ThingVersion string  `json:"thing_version"`
}

// FlexInt accepts both 0 and "0": DJI sends domain as a string in some
// firmware and as a number in others.
type FlexInt int

func (f *FlexInt) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s == "" {
			*f = 0
			return nil
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return err
		}
		*f = FlexInt(n)
		return nil
	}
	var n int
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = FlexInt(n)
	return nil
}
