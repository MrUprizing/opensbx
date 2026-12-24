package api

import (
	"bytes"
	"encoding/json"
	"io"
	"unicode/utf8"

	"opensbx/internal/sandbox"
)

// Inspect object members before encoding/json or the MCP SDK can merge repeated
// keys or silently turn null into an empty string. Input is a single JSON value.
func uniqueFields(data []byte, valid func(string, json.RawMessage) bool) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, _ := dec.Token(); token != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || seen[key] || dec.Decode(&value) != nil || !valid(key, value) {
			return false
		}
		seen[key] = true
	}
	end, _ := dec.Token()
	return end == json.Delim('}')
}

func validSandboxField(key string, value json.RawMessage) bool {
	switch key {
	case "tags":
		return utf8.Valid(value) && uniqueFields(value, func(_ string, v json.RawMessage) bool { return v[0] == '"' })
	case "name":
		return value[0] == '"' && len(value) > 2
	case "start":
		return string(value) == "true" || string(value) == "false"
	}
	// The struct decoder also matches case-insensitive aliases.
	for _, c := range key {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

func decodeSandboxJSON(r io.Reader, dst any) error {
	dec := json.NewDecoder(r)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF || !uniqueFields(raw, validSandboxField) {
		return sandbox.ErrInvalidInput
	}
	typed := json.NewDecoder(bytes.NewReader(raw))
	typed.DisallowUnknownFields()
	return typed.Decode(dst)
}
