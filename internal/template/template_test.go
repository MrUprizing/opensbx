package template

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestParseMinimalYAMLAndJSON(t *testing.T) {
	yaml := []byte("version: 1\nimage: node:22-alpine\n")
	value, err := Parse(yaml)
	if err != nil {
		t.Fatal(err)
	}
	if value.Version != 1 || value.Image != "node:22-alpine" || value.Resources != nil || value.Security != nil || value.Ports != nil || value.Env != nil || value.TTL != nil {
		t.Fatalf("unexpected minimal parse: %+v", value)
	}
	jsonData := []byte(`{"version":1,"image":"node:22-alpine"}`)
	if _, err := Parse(jsonData); err != nil {
		t.Fatal(err)
	}
}

func TestJSONSurrogatePairsPreserveTemplateValidation(t *testing.T) {
	const prefix = `{"version":1,"image":"local","env":{"VALUE":`
	for encoded, want := range map[string]string{
		`"🚀"`:                         "🚀",
		`"\ud83d\ude80"`:              "🚀",
		`"x\uD83D\uDE80\uD834\uDD1E"`: "x🚀𝄞",
		`"\\ud83d\\ude80"`:            `\ud83d\ude80`,
		`"\\\ud83d\ude80"`:            `\🚀`,
		`"\u0041\ud83d\ude80"`:        "A🚀",
		"\"a\u0085b\"":                "a\u0085b",
		`"a\u0085b"`:                  "a\u0085b",
		"\"\x7f\u009f🚀\"":             "\x7f\u009f🚀",
	} {
		parsed, err := Parse([]byte(prefix + encoded + `}}`))
		if err != nil || parsed.Env["VALUE"] != want {
			t.Fatalf("parse %s: got %q, %v; want %q", encoded, parsed.Env["VALUE"], err, want)
		}
	}
	for _, tail := range []string{`"\ud83d"`, `"\ude80"`, `"\ud83d\u0041"`, `"\ud83d\ude80","VALUE":"again"`} {
		if _, err := Parse([]byte(prefix + tail + `}}`)); err == nil {
			t.Errorf("accepted invalid template with %s", tail)
		}
	}
}

func TestJSONSeparatorsPreserveWhitespace(t *testing.T) {
	const prefix = `{"version":1,"image":"local","env":{"VALUE":"`
	for _, separator := range []rune{'\u2028', '\u2029', '\u0085', '\x7f', '\u009f'} {
		for _, space := range []string{"", " ", "  ", ` \t `} {
			suffix := space + `b\ud83d\ude80\\u2028"}}`
			literal := prefix + `a\\` + string(separator) + suffix
			escaped := prefix + `a\\` + fmt.Sprintf(`\u%04x`, separator) + suffix
			var want Template
			if err := json.Unmarshal([]byte(literal), &want); err != nil {
				t.Fatal(err)
			}
			for _, data := range []string{literal, escaped} {
				got, err := Parse([]byte(data))
				if err != nil || got.Env["VALUE"] != want.Env["VALUE"] {
					t.Errorf("parse %q: got %q, %v; want %q", data, got.Env["VALUE"], err, want.Env["VALUE"])
				}
			}
		}
	}
}

func TestJSONSeparatorsPreserveValidation(t *testing.T) {
	const value = "a\u2028 b\u2029  c"
	for _, input := range []string{
		`{"version":1,"image":"local","env":{"VALUE":"` + value + `","VALUE":"again"}}`,
		`{"version":1,"image":"local","env":{"VALUE":"` + value + `\ud83d"}}`,
		`{"version":1,"image":"local","unknown":"` + value + `"}`,
	} {
		if _, err := Parse([]byte(input)); err == nil {
			t.Errorf("accepted invalid template %q", input)
		}
	}
	yaml := "version: 1\nimage: local\nenv:\n  VALUE: \"" + value + "\"\n"
	if got := string(normalizeJSON([]byte(yaml))); got != yaml {
		t.Errorf("changed YAML to %q", got)
	}
}

func TestDefaultIsSafeAndValid(t *testing.T) {
	data, err := MarshalDefault()
	if err != nil {
		t.Fatal(err)
	}
	value, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if value.Version != 1 || value.Image != "node:22-alpine" {
		t.Fatalf("unexpected starter: %+v", value)
	}
	if value.Resources == nil || value.Resources.CPUs == nil || *value.Resources.CPUs != 2 || value.Resources.Memory == nil || *value.Resources.Memory != "1GiB" {
		t.Fatalf("starter resources differ: %+v", value.Resources)
	}
	if value.TTL == nil || *value.TTL != "30m" || value.Env["NODE_ENV"] != "development" {
		t.Fatalf("starter config differs: %+v", value)
	}
	if value.Ports != nil || value.Security != nil || value.Resources.PIDs != nil || value.Resources.Storage != nil {
		t.Fatalf("starter contains unsafe or implicit settings: %+v", value)
	}
}

func TestParseSnapshotAsOnlySource(t *testing.T) {
	for _, name := range []string{"1", "Base_1.2-rc", strings.Repeat("x", 64)} {
		value, err := Parse([]byte("version: 1\nsnapshot: '" + name + "'\n"))
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(value)
		if err != nil || string(data) != `{"version":1,"snapshot":"`+name+`"}` {
			t.Fatalf("unexpected snapshot template: %s, %v", data, err)
		}
	}
}

func TestParseRejectsInvalidFields(t *testing.T) {
	cases := map[string]string{
		"legacy version field": `schema_version: 1` + "\nimage: node:22-alpine\n",
		"unsupported version":  `version: 2` + "\nimage: node:22-alpine\n",
		"fractional version":   "version: 1.5\nimage: local\n",
		"fractional pids":      "version: 1\nimage: local\nresources: {pids: 23.1}\n",
		"zero pids":            "version: 1\nimage: local\nresources: {pids: 0}\n",
		"overflow pids":        "version: 1\nimage: local\nresources: {pids: 2147483648}\n",
		"unknown profile":      "version: 1\nimage: local\nsecurity: {profile: custom}\n",
		"host networking":      "version: 1\nimage: local\nsecurity: {network: host}\n",
		"removed network":      "version: 1\nimage: local\nsecurity: {network: allowlist}\n",
		"removed rules":        "version: 1\nimage: local\nsecurity: {deny_domains: [blocked.example]}\n",
		"whitespace image":     "version: 1\nimage: '  '\n",
		"multiline image":      "version: 1\nimage: |\n  first\n  second\n",
		"invalid trailing doc": "version: 1\nimage: local\n---\n[",
		"null env key":         "version: 1\nimage: local\nenv: {null: value}\n",
		"alias":                "version: 1\nimage: &ref local\nenv: {VAR: *ref}\n",
		"missing version":      "image: node:22-alpine\n",
		"missing image":        "version: 1\n",
		"both sources":         "version: 1\nimage: local\nsnapshot: base\n",
		"empty snapshot":       "version: 1\nimage: local\nsnapshot: ''\n",
		"empty image":          "version: 1\nimage: ''\nsnapshot: base\n",
		"unsafe snapshot":      `{"version":1,"snapshot":"../base"}`,
		"long snapshot":        "version: 1\nsnapshot: " + strings.Repeat("x", 65),
		"unknown field":        "version: 1\nimage: node:22-alpine\nunknown: true\n",
		"duplicate field":      "version: 1\nimage: node:22-alpine\nimage: other\n",
		"multiple documents":   "version: 1\nimage: node:22-alpine\n---\nversion: 1\nimage: x\n",
		"invalid cpu":          "version: 1\nimage: node:22-alpine\nresources:\n  cpus: 5\n",
		"invalid env key":      "version: 1\nimage: node:22-alpine\nenv:\n  'BAD KEY': value\n",
		"null resources":       "version: 1\nimage: node:22-alpine\nresources: null\n",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(input)); err == nil {
				t.Fatal("expected invalid template error")
			}
		})
	}
}

func TestParseRejectsDuplicateJSONKeys(t *testing.T) {
	input := `{"version":1,"image":"node:22-alpine","image":"other"}`
	if _, err := Parse([]byte(input)); err == nil {
		t.Fatal("expected duplicate key error")
	}
}

func TestParseEnforcesSizeLimit(t *testing.T) {
	input := "version: 1\nimage: node:22-alpine\n# " + strings.Repeat("x", MaxBytes)
	if _, err := Parse([]byte(input)); err == nil {
		t.Fatal("expected size limit error")
	}
}

func TestJSONMarshallingUsesVersionField(t *testing.T) {
	value := Template{Version: 1, Image: "node:22-alpine"}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"version":1,"image":"node:22-alpine"}` {
		t.Fatalf("unexpected JSON: %s", data)
	}
}
