package usecase

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// Pilot 2 versions differ in how they encode numbers: gimbal_yaw_degree is
// a string in some, sub_file_type is "NORMAL" in others. These types accept
// both and treat anything unreadable as missing rather than failing the
// whole callback.

// FlexFloat is a number or a numeric string.
type FlexFloat struct {
	v  float64
	ok bool
}

func (f *FlexFloat) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	var s string
	if b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return nil
		}
	} else {
		s = string(b)
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
		f.v, f.ok = v, true
	}
	return nil
}

func (f FlexFloat) Get() (float64, bool) { return f.v, f.ok }

func (f FlexFloat) Ptr() *float64 {
	if !f.ok {
		return nil
	}
	v := f.v
	return &v
}

// FlexInt is an integer, a numeric string, or a DJI enum name.
type FlexInt struct {
	v  int
	ok bool
}

var subFileTypes = map[string]int{"NORMAL": 0, "PANORAMA": 1}

func (f *FlexInt) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	var s string
	if b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return nil
		}
	} else {
		s = string(b)
	}
	s = strings.TrimSpace(s)
	if v, err := strconv.Atoi(s); err == nil && v >= 0 && v < 32768 {
		f.v, f.ok = v, true
	} else if v, ok := subFileTypes[strings.ToUpper(s)]; ok {
		f.v, f.ok = v, true
	}
	return nil
}

func (f FlexInt) Get() (int, bool) { return f.v, f.ok }
