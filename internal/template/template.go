// Package template parses and validates declarative sandbox templates.
package template

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
	"opensbx/internal/client/resourceid"
)

const MaxBytes = 1 << 20

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type Template struct {
	Version   int               `yaml:"version" json:"version"`
	Image     string            `yaml:"image,omitempty" json:"image,omitempty"`
	Snapshot  string            `yaml:"snapshot,omitempty" json:"snapshot,omitempty"`
	Resources *Resources        `yaml:"resources,omitempty" json:"resources,omitempty"`
	TTL       *string           `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	Ports     []string          `yaml:"ports,omitempty" json:"ports,omitempty"`
	Env       map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Security  *Security         `yaml:"security,omitempty" json:"security,omitempty"`
}

type Resources struct {
	CPUs    *float64 `yaml:"cpus,omitempty" json:"cpus,omitempty"`
	Memory  *string  `yaml:"memory,omitempty" json:"memory,omitempty"`
	PIDs    *int64   `yaml:"pids,omitempty" json:"pids,omitempty"`
	Storage *string  `yaml:"storage,omitempty" json:"storage,omitempty"`
}

type Security struct {
	AllowDomains         []string `yaml:"allow_domains,omitempty" json:"allow_domains,omitempty"`
	DenyDomains          []string `yaml:"deny_domains,omitempty" json:"deny_domains,omitempty"`
	AllowCIDRs           []string `yaml:"allow_cidrs,omitempty" json:"allow_cidrs,omitempty"`
	DenyCIDRs            []string `yaml:"deny_cidrs,omitempty" json:"deny_cidrs,omitempty"`
	BlockPrivateNetworks *bool    `yaml:"block_private_networks,omitempty" json:"block_private_networks,omitempty"`
	Profile              *string  `yaml:"profile,omitempty" json:"profile,omitempty"`
	Network              *string  `yaml:"network,omitempty" json:"network,omitempty"`
	ReadOnly             *bool    `yaml:"read_only,omitempty" json:"read_only,omitempty"`
	DropAllCapabilities  *bool    `yaml:"drop_all_capabilities,omitempty" json:"drop_all_capabilities,omitempty"`
	NoNewPrivileges      *bool    `yaml:"no_new_privileges,omitempty" json:"no_new_privileges,omitempty"`
}

// YAML folds literal NEL, strips indentation after U+2028 and U+2029,
// and rejects other C1 controls and individual UTF-16 surrogate escapes.
// Preserve JSON strings without decoding into a map, which would discard
// duplicate keys.
func normalizeJSON(data []byte) []byte {
	if !json.Valid(data) {
		return data
	}
	var out []byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] >= 0x7f {
			r, size := utf8.DecodeRune(data[i:])
			if r <= 0x9f || r == '\u2028' || r == '\u2029' {
				out = append(out, data[start:i]...)
				out = fmt.Appendf(out, `\u%04x`, r)
				start = i + size
			}
			i += size - 1
			continue
		}
		if data[i] != '\\' {
			continue
		}
		if i+12 > len(data) || data[i+1] != 'u' || data[i+6] != '\\' || data[i+7] != 'u' {
			i++ // Skip the escape, including a literal backslash.
			continue
		}
		// json.Valid guarantees four hex digits after each \u.
		high, _ := strconv.ParseUint(string(data[i+2:i+6]), 16, 16)
		low, _ := strconv.ParseUint(string(data[i+8:i+12]), 16, 16)
		r := utf16.DecodeRune(rune(high), rune(low))
		if r == utf8.RuneError {
			continue
		}
		out = append(out, data[start:i]...)
		out = utf8.AppendRune(out, r)
		start = i + 12
		i = start - 1
	}
	if start == 0 {
		return data
	}
	return append(out, data[start:]...)
}

func Parse(data []byte) (Template, error) {
	var value Template
	if len(data) > MaxBytes {
		return value, errors.New("template exceeds the 1 MiB limit")
	}
	data = normalizeJSON(data)
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&value); err != nil {
		return value, fmt.Errorf("invalid template: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return value, errors.New("invalid template: expected exactly one document")
		}
		return value, fmt.Errorf("invalid template: %w", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return value, fmt.Errorf("invalid template: %w", err)
	}
	if err := validateNodes(&document, ""); err != nil {
		return value, err
	}
	if err := value.Validate(); err != nil {
		return value, err
	}
	return value, nil
}

func validateNodes(node *yaml.Node, parent string) error {
	if node.Kind == yaml.AliasNode || node.Tag == "!!merge" {
		return errors.New("invalid template: aliases and merge keys are not supported")
	}
	if node.Tag == "!!null" {
		return errors.New("invalid template: null values are not supported; omit optional fields instead")
	}
	// yaml.v3 otherwise truncates floating point numbers into integer fields.
	if node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if parent == "" && (key.Value == "image" || key.Value == "snapshot") && value.Value == "" {
				return fmt.Errorf("%s must be a nonempty string", key.Value)
			}
			if (parent == "" && key.Value == "version" || parent == "resources" && key.Value == "pids") && value.Tag != "!!int" {
				return fmt.Errorf("%s must be an integer", key.Value)
			}
			if err := validateNodes(key, parent); err != nil {
				return err
			}
			if err := validateNodes(value, key.Value); err != nil {
				return err
			}
		}
		return nil
	}
	for _, child := range node.Content {
		if err := validateNodes(child, parent); err != nil {
			return err
		}
	}
	return nil
}

func (t Template) Validate() error {
	if t.Version != 1 {
		return errors.New("version must be 1")
	}
	if (t.Image == "") == (t.Snapshot == "") {
		return errors.New("template requires exactly one of image or snapshot")
	}
	if t.Snapshot != "" {
		if err := resourceid.ValidateSnapshot(t.Snapshot); err != nil {
			return err
		}
	} else if strings.TrimSpace(t.Image) == "" || strings.ContainsAny(t.Image, "\x00\r\n") {
		return errors.New("image must be a nonempty string")
	}
	if t.Resources != nil {
		if n := t.Resources.CPUs; n != nil && (math.IsNaN(*n) || math.IsInf(*n, 0) || *n < 0 || *n > 4) {
			return errors.New("resources.cpus must be finite and from 0 to 4")
		}
		if n := t.Resources.PIDs; n != nil && (*n < 1 || *n > 1<<31-1) {
			return errors.New("resources.pids must be between 1 and 2147483647")
		}
	}
	if t.Security != nil {
		if profile := t.Security.Profile; profile != nil && *profile != "compatible" && *profile != "restricted" {
			return errors.New("security.profile must be compatible or restricted")
		}
		if network := t.Security.Network; network != nil && *network != "default" && *network != "none" && *network != "allowlist" {
			return errors.New("security.network must be default, none or allowlist")
		}
	}
	if t.Env != nil {
		for key := range t.Env {
			if !envKeyPattern.MatchString(key) {
				return fmt.Errorf("env key %q must match [A-Za-z_][A-Za-z0-9_]*", key)
			}
		}
	}
	return nil
}

func ValidEnvKey(key string) bool { return envKeyPattern.MatchString(key) }

func Default() Template {
	cpus := 2.0
	memory := "1GiB"
	ttl := "30m"
	return Template{
		Version: 1,
		Image:   "node:22-alpine",
		Resources: &Resources{
			CPUs: &cpus, Memory: &memory,
		},
		TTL: &ttl,
		Env: map[string]string{"NODE_ENV": "development"},
	}
}

func MarshalDefault() ([]byte, error) {
	return yaml.Marshal(Default())
}
