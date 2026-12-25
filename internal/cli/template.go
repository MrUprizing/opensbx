package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"opensbx/internal/template"
	"opensbx/internal/terminaltext"

	"github.com/spf13/cobra"
)

const defaultTemplatePath = "opensbx.yaml"

func newTemplateCommand(streams streams) *cobra.Command {
	cmd := &cobra.Command{
		Use: "template", Short: "Create and validate sandbox templates",
		Annotations: map[string]string{"management": "true"},
		Args:        cobra.NoArgs,
	}
	init := &cobra.Command{
		Use: "init [PATH]", Short: "Write a starter template without overwriting files",
		Annotations: map[string]string{"management": "true"},
		Args:        cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectTemplateQuiet(cmd); err != nil {
				return err
			}
			path := defaultTemplatePath
			if len(args) == 1 {
				path = args[0]
			}
			if err := createTemplate(path); err != nil {
				return err
			}
			if asJSON(cmd) {
				return output(streams.out, map[string]string{"path": path}, true)
			}
			_, err := fmt.Fprintf(streams.out, "Created %s\n", terminaltext.Escape(path, false))
			return err
		},
	}
	validate := &cobra.Command{
		Use: "validate PATH", Short: "Validate a sandbox template offline",
		Annotations: map[string]string{"management": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectTemplateQuiet(cmd); err != nil {
				return err
			}
			data, err := readTemplate(args[0])
			if err != nil {
				return err
			}
			value, err := template.Parse(data)
			if err != nil {
				return err
			}
			if err := validateTemplateValues(value); err != nil {
				return err
			}
			if err := validateTemplateConflicts(value); err != nil {
				return err
			}
			kind, source := "image", value.Image
			if value.Snapshot != "" {
				kind, source = "snapshot", value.Snapshot
			}
			if asJSON(cmd) {
				return output(streams.out, map[string]any{"valid": true, kind: source}, true)
			}
			_, err = fmt.Fprintf(streams.out, "Valid template for %s\n", terminaltext.Escape(source, false))
			return err
		},
	}
	for _, child := range []*cobra.Command{init, validate} {
		cmd.AddCommand(child)
	}
	return cmd
}

func createTemplate(path string) error {
	body, err := template.MarshalDefault()
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	return writeTemplateFile(file, body)
}

func writeTemplateFile(file io.WriteCloser, body []byte) error {
	_, writeErr := file.Write(body)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func rejectTemplateQuiet(cmd *cobra.Command) error {
	if quiet, _ := cmd.Flags().GetBool("quiet"); quiet {
		return errors.New("--quiet is not supported for template commands")
	}
	return nil
}

func asJSON(cmd *cobra.Command) bool {
	value, _ := cmd.Flags().GetBool("json")
	return value
}

func readTemplate(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, template.MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > template.MaxBytes {
		return nil, errors.New("template exceeds the 1 MiB limit")
	}
	return data, nil
}

// applyTemplate loads validated template values while preserving explicitly
// supplied CLI flags. It performs no host-side execution or file creation.
func applyTemplate(cmd *cobra.Command, path string, o *options) (string, error) {
	data, err := readTemplate(path)
	if err != nil {
		return "", err
	}
	value, err := template.Parse(data)
	if err != nil {
		return "", err
	}
	if err := validateTemplateValues(value); err != nil {
		return "", err
	}
	o.snapshot = value.Snapshot
	fs := cmd.Flags()
	changed := func(name string) bool { return fs.Changed(name) }

	if value.TTL != nil && !changed("ttl") {
		o.ttl = *value.TTL
	}
	if value.Resources != nil && value.Resources.Memory != nil && !changed("memory") {
		o.memory = *value.Resources.Memory
	}
	if value.Resources != nil && value.Resources.CPUs != nil && !changed("cpus") {
		o.cpus = strconv.FormatFloat(*value.Resources.CPUs, 'f', -1, 64)
	}
	if value.Resources != nil && value.Resources.PIDs != nil && !changed("pids-limit") {
		n := *value.Resources.PIDs
		o.pids = &n
	}
	if value.Resources != nil && value.Resources.Storage != nil && !changed("storage") {
		o.storage = templateStorage(*value.Resources.Storage)
	}
	if value.Security != nil && value.Security.Profile != nil && !changed("profile") {
		o.security.Profile = *value.Security.Profile
	}
	if value.Security != nil && value.Security.Network != nil && !changed("network") {
		o.security.Network = *value.Security.Network
	}
	if s := value.Security; s != nil {
		if !changed("allow-domain") {
			o.security.AllowDomains = s.AllowDomains
		}
		if !changed("deny-domain") {
			o.security.DenyDomains = s.DenyDomains
		}
		if !changed("allow-cidr") {
			o.security.AllowCIDRs = s.AllowCIDRs
		}
		if !changed("deny-cidr") {
			o.security.DenyCIDRs = s.DenyCIDRs
		}
		o.security.BlockPrivateNetworks = s.BlockPrivateNetworks
	}
	if value.Security != nil && value.Security.ReadOnly != nil && !changed("read-only") {
		v := *value.Security.ReadOnly
		o.security.ReadOnly = &v
	}
	if value.Security != nil && value.Security.DropAllCapabilities != nil && !changed("drop-all-capabilities") {
		v := *value.Security.DropAllCapabilities
		o.security.DropAllCapabilities = &v
	}
	if value.Security != nil && value.Security.NoNewPrivileges != nil && !changed("no-new-privileges") {
		v := *value.Security.NoNewPrivileges
		o.security.NoNewPrivileges = &v
	}
	if value.Ports != nil && !changed("port") {
		o.ports = append([]string(nil), value.Ports...)
	}
	o.env, err = mergeTemplateEnv(value.Env, o.env)
	return value.Image, err
}

func templateStorage(raw string) *int64 {
	n, ok := sizeMiB(raw)
	if !ok {
		return nil
	}
	return &n
}

func mergeTemplateEnv(from map[string]string, flags []string) ([]string, error) {
	merged := make(map[string]string, len(from)+len(flags))
	maps.Copy(merged, from)
	overrides, err := environment(flags)
	if err != nil {
		return nil, err
	}
	for key, value := range overrides {
		if !template.ValidEnvKey(key) {
			return nil, fmt.Errorf("environment key %q must match [A-Za-z_][A-Za-z0-9_]*", key)
		}
		merged[key] = value
	}
	result := make([]string, 0, len(merged))
	for _, key := range slices.Sorted(maps.Keys(merged)) {
		result = append(result, key+"="+merged[key])
	}
	return result, nil
}

func validateTemplateValues(value template.Template) error {
	if value.TTL != nil {
		if *value.TTL == "" {
			return errors.New("ttl must be a nonempty duration")
		}
		if _, err := durationSeconds(*value.TTL, false); err != nil {
			return err
		}
	}
	if value.Resources != nil {
		if value.Resources.Memory != nil {
			if _, err := memoryMiB(*value.Resources.Memory); err != nil {
				return err
			}
		}
		if raw := value.Resources.Storage; raw != nil {
			n, ok := sizeMiB(*raw)
			if !ok || n < 1 || n > (1<<63-1)>>20 {
				return errors.New("resources.storage requires explicit units and a positive whole MiB size, e.g. 2GiB")
			}
		}
	}
	for _, port := range value.Ports {
		number, proto, hasProtocol := strings.Cut(port, "/")
		n, err := strconv.ParseUint(number, 10, 16)
		if err != nil || n == 0 || hasProtocol && proto != "tcp" && proto != "udp" {
			return errors.New("ports must be guest ports from 1 to 65535, optionally /tcp or /udp")
		}
	}
	if value.Env != nil {
		for key, val := range value.Env {
			if strings.ContainsRune(val, 0) {
				return fmt.Errorf("environment value for %q must not contain NUL", key)
			}
		}
	}
	return nil
}

func validateTemplateConflicts(value template.Template) error {
	if value.Security == nil {
		return nil
	}
	o := options{ports: value.Ports}
	s := value.Security
	if s.Profile != nil {
		o.security.Profile = *s.Profile
	}
	if s.Network != nil {
		o.security.Network = *s.Network
	}
	o.security.ReadOnly = s.ReadOnly
	o.security.AllowDomains, o.security.DenyDomains = s.AllowDomains, s.DenyDomains
	o.security.AllowCIDRs, o.security.DenyCIDRs = s.AllowCIDRs, s.DenyCIDRs
	o.security.BlockPrivateNetworks = s.BlockPrivateNetworks
	o.security.DropAllCapabilities = s.DropAllCapabilities
	o.security.NoNewPrivileges = s.NoNewPrivileges
	if r := value.Resources; r != nil {
		o.pids = r.PIDs
		if r.Storage != nil {
			o.storage = templateStorage(*r.Storage)
		}
	}
	return o.validateIsolation()
}
