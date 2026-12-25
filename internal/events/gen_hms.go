//go:build ignore

// Makes hms_en.json from DJI's hms.json (link on the Cloud API page "HMS
// Function"): the English texts of aircraft and controller alarms.
//
//	go run internal/events/gen_hms.go path/to/hms.json
package main

import (
	"encoding/json"
	"log"
	"os"
	"regexp"
	"strings"
	"unicode"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: go run internal/events/gen_hms.go path/to/hms.json")
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	var in map[string]map[string]string
	if err := json.Unmarshal(raw, &in); err != nil {
		log.Fatal(err)
	}
	key := regexp.MustCompile(`^fpv_tip_0x([0-9A-Fa-f]+)(_in_the_sky)?$`)
	clean := strings.NewReplacer(`\n`, " ", "\n", " ", `\`, "")
	out := map[string]string{}
	for k, texts := range in {
		m := key.FindStringSubmatch(k)
		text := strings.TrimSpace(clean.Replace(texts["en"]))
		// DJI left some texts empty and some in Chinese.
		if m == nil || text == "" || strings.ContainsFunc(text, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
			continue
		}
		id := "0x" + strings.ToUpper(m[1]) + m[2]
		if old, ok := out[id]; ok && old < text { // the same code in both cases: any fixed choice
			continue
		}
		out[id] = text
	}
	f, err := os.Create("internal/events/hms_en.json")
	if err != nil {
		log.Fatal(err)
	}
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ") // sorted keys, one a line: updates show as a diff
	if err := enc.Encode(out); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
	log.Printf("%d texts", len(out))
}
