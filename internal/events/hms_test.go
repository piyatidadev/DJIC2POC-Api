package events

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHMSMessage(t *testing.T) {
	n := func(i int) *int { return &i }
	for _, c := range []struct {
		code string
		sky  bool
		args hmsArgs
		want string
	}{
		{"0x16100083", false, hmsArgs{}, "ติดตั้งแบตเตอรี่ไม่แน่น"},
		{"0x16100083", true, hmsArgs{}, "ให้บินกลับจุดขึ้นบิน"},
		{"0x11020030", false, hmsArgs{Sensor: n(0)}, "Left battery cover temperature error"},
		{"0x11020030", true, hmsArgs{Sensor: n(1)}, "Right battery cover temperature error"},
		{"0x110b001e", false, hmsArgs{Sensor: n(1)}, "Right Battery connection error"}, // any case
		{"0x16080077", false, hmsArgs{Sensor: n(2)}, "3 ESC overheated (0x16080077)"},
		{"0x1C100001", false, hmsArgs{Component: n(0)}, "Camera 1 overheated"},
		// Nothing to show but the code: value missing, one DJI does not send, unknown.
		{"0x1C100001", false, hmsArgs{}, "รหัส 0x1C100001 (อยู่บนพื้น)"},
		{"0x16080083", true, hmsArgs{Sensor: n(1), Component: n(1)}, "รหัส 0x16080083 (กำลังบิน)"},
		{"0xDEADBEEF", false, hmsArgs{}, "รหัส 0xDEADBEEF"},
		{"x", false, hmsArgs{}, "รหัส x"},
	} {
		got := hmsMessage(c.code, c.sky, c.args)
		if !strings.Contains(got, c.want) || !strings.Contains(got, c.code) {
			t.Errorf("%s sky=%v: %s", c.code, c.sky, got)
		}
	}
	var en map[string]string
	if err := json.Unmarshal(hmsJSON, &en); err != nil || len(en) < 2000 {
		t.Fatalf("%d texts, %v", len(en), err)
	}
	for k := range hmsThai { // a mistyped key would never be used
		if en[k] == "" {
			t.Errorf("%s is not in hms_en.json", k)
		}
	}
}
