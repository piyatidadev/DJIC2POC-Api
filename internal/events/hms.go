package events

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

//go:embed hms_en.json
var hmsJSON []byte

// hmsTexts holds DJI's alarm texts by code, plus "_in_the_sky" for the ones
// that differ in flight. gen_hms.go makes the file.
var hmsTexts = func() map[string]string {
	var m map[string]string
	if err := json.Unmarshal(hmsJSON, &m); err != nil {
		panic("events: hms_en.json: " + err.Error())
	}
	for k, v := range hmsThai {
		m[k] = v
	}
	return m
}()

// hmsThai replaces DJI's English, which has no Thai version, for alarms seen
// in this system. Same keys and placeholders as hms_en.json.
var hmsThai = map[string]string{
	"0x16100083":            "ติดตั้งแบตเตอรี่ไม่แน่น ให้ดันแบตเตอรี่เข้าที่จนสุด",
	"0x16100083_in_the_sky": "ติดตั้งแบตเตอรี่ไม่ถูกต้อง ให้บินกลับจุดขึ้นบินหรือลงจอด แล้วหมุนตัวล็อกแบตเตอรี่ให้สุดและตรวจว่าใส่แบตเตอรี่ทั้งสองก้อนถูกต้อง",
}

var hmsPlaceholder = regexp.MustCompile(`%[0-9A-Za-z]`)

type hmsArgs struct {
	Component *int `json:"component_index"`
	Sensor    *int `json:"sensor_index"`
}

// hmsMessage is DJI's text for an alarm with its placeholders filled in (doc:
// HMS Function, "Alarm copy replacement"), or the bare code when DJI has no
// text or the message lacks a value the text needs.
func hmsMessage(code string, inTheSky bool, args hmsArgs) string {
	key := code
	if len(code) > 2 {
		key = "0x" + strings.ToUpper(code[2:])
	}
	text := hmsTexts[key]
	where := "อยู่บนพื้น"
	if inTheSky {
		where = "กำลังบิน"
		if t, ok := hmsTexts[key+"_in_the_sky"]; ok {
			text = t
		}
	}
	fill := []string{"%alarmid", code}
	if args.Component != nil {
		fill = append(fill, "%component_index", strconv.Itoa(*args.Component+1))
	}
	if args.Sensor != nil {
		side := "right"
		if *args.Sensor == 0 {
			side = "left"
		}
		if strings.HasPrefix(text, "%battery_index") {
			side = strings.ToUpper(side[:1]) + side[1:]
		}
		fill = append(fill, "%index", strconv.Itoa(*args.Sensor+1), "%battery_index", side)
	}
	text = strings.NewReplacer(fill...).Replace(text)
	if text == "" || hmsPlaceholder.MatchString(text) {
		return fmt.Sprintf("อุปกรณ์แจ้งเตือน HMS รหัส %s (%s)", code, where)
	}
	return fmt.Sprintf("%s (HMS %s)", text, code)
}
