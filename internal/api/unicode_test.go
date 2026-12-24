package api

import (
	"encoding/json"
	"fmt"
	"testing"
	"unicode/utf8"
)

func FuzzJSONUnicode(f *testing.F) {
	for _, seed := range []string{`\`, `\u`, `\uXXXX`, `\uD800\uZZZZ`, `\\ud800`, `\ud800\udc00`, "\xff", "�😀"} {
		f.Add(seed, uint16(0xd800), uint16(0xdc00))
	}
	f.Fuzz(func(t *testing.T, text string, a, b uint16) {
		if validJSONUnicode([]byte(text)) && !utf8.ValidString(text) {
			t.Fatal("accepted invalid UTF-8")
		}
		encoded, err := json.Marshal(text)
		if err != nil || !validJSONUnicode(encoded) {
			t.Fatal("rejected a JSON-encoded string")
		}
		pair := fmt.Appendf(nil, `"\u%04x\u%04x"`, a, b)
		plain := (a < 0xd800 || a > 0xdfff) && (b < 0xd800 || b > 0xdfff)
		paired := a >= 0xd800 && a <= 0xdbff && b >= 0xdc00 && b <= 0xdfff
		if validJSONUnicode(pair) != (plain || paired) {
			t.Fatalf("incorrect Unicode validation of %s", pair)
		}
	})
}
