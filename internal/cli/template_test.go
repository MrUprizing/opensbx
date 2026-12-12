package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"opensbx/internal/template"
)

func TestTemplateInitProducesValidSafeStarter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "starter.yaml")
	var out bytes.Buffer
	cmd := newTemplateCommand(streams{out: &out, stderr: &bytes.Buffer{}})
	cmd.SetArgs([]string{"init", path})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	value, err := template.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if value.Version != 1 || value.Image != "node:22-alpine" ||
		value.Resources == nil || value.Resources.CPUs == nil || value.Resources.Memory == nil ||
		value.TTL == nil || value.Env["NODE_ENV"] != "development" ||
		value.Security != nil || value.Ports != nil || value.Resources.PIDs != nil || value.Resources.Storage != nil {
		t.Fatalf("unexpected starter: %+v", value)
	}
	cmd = newTemplateCommand(streams{out: &bytes.Buffer{}, stderr: &bytes.Buffer{}})
	cmd.SetArgs([]string{"init", path})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected exclusive create to reject existing file")
	}
}

func TestTemplateValidateJSON(t *testing.T) {
	path := writeTemplate(t, "version: 1\nimage: node:22-alpine\n")
	var out bytes.Buffer
	cmd := newTemplateCommand(streams{out: &out, stderr: &bytes.Buffer{}})
	cmd.PersistentFlags().Bool("json", false, "")
	cmd.SetArgs([]string{"validate", path, "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Valid bool   `json:"valid"`
		Image string `json:"image"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.Valid || result.Image != "node:22-alpine" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestApplyTemplatePreservesOmittedValuesAndAppliesFlags(t *testing.T) {
	path := writeTemplate(t, "version: 1\nimage: node:22-alpine\nenv:\n  BASE: from-template\n")
	o := &options{}
	cmd := templateOptionsCommand(o)
	set(t, cmd, "ttl", "45m")
	set(t, cmd, "cpus", "1.5")
	set(t, cmd, "port", "8080/tcp")
	set(t, cmd, "env", "BASE=from-flag")
	set(t, cmd, "env", "ONLY_FLAG=yes")
	set(t, cmd, "pids-limit", "32")
	set(t, cmd, "storage", "3GiB")
	image, err := applyTemplate(cmd, path, o)
	if err != nil {
		t.Fatal(err)
	}
	if image != "node:22-alpine" || o.ttl != "45m" || o.cpus != "1.5" ||
		o.pids != nil || o.storage != nil || len(o.ports) != 1 || o.ports[0] != "8080/tcp" {
		t.Fatalf("omitted values or flags were changed: %+v", o)
	}
	if err := o.isolationFlags(cmd); err != nil {
		t.Fatal(err)
	}
	if o.pids == nil || *o.pids != 32 || o.storage == nil || *o.storage != 3072 {
		t.Fatalf("resource flags were not applied: pids=%v storage=%v", o.pids, o.storage)
	}
	env, err := environment(o.env)
	if err != nil {
		t.Fatal(err)
	}
	if env["BASE"] != "from-flag" || env["ONLY_FLAG"] != "yes" || len(env) != 2 {
		t.Fatalf("unexpected merged environment: %#v", env)
	}
}

func TestApplyTemplateExplicitValuesOverrideFlags(t *testing.T) {
	path := writeTemplate(t, `version: 1
image: node:22-alpine
resources:
  cpus: 2
  pids: 64
  storage: 2GiB
ttl: 30m
ports: [3000/tcp]
env:
  MODE: template
`)
	o := &options{}
	cmd := templateOptionsCommand(o)
	set(t, cmd, "ttl", "15m")
	set(t, cmd, "cpus", "1")
	set(t, cmd, "pids-limit", "8")
	set(t, cmd, "storage", "1GiB")
	set(t, cmd, "port", "8080/tcp")
	set(t, cmd, "env", "MODE=flag")
	if _, err := applyTemplate(cmd, path, o); err != nil {
		t.Fatal(err)
	}
	if o.ttl != "15m" || o.cpus != "1" || o.ports[0] != "8080/tcp" {
		t.Fatalf("explicit flags were not preserved: %+v", o)
	}
	if o.pids != nil || o.storage != nil {
		t.Fatal("pids/storage flags should be parsed by isolationFlags after applyTemplate")
	}
	if err := o.isolationFlags(cmd); err != nil {
		t.Fatal(err)
	}
	if o.pids == nil || *o.pids != 8 || o.storage == nil || *o.storage != 1024 {
		t.Fatalf("pids/storage flags lost: pids=%v storage=%v", o.pids, o.storage)
	}
	env, err := environment(o.env)
	if err != nil {
		t.Fatal(err)
	}
	if env["MODE"] != "flag" {
		t.Fatalf("template env did not yield to flag: %#v", env)
	}
}

func TestTemplateRejectsInvalidFieldsAndConflicts(t *testing.T) {
	tests := map[string]string{
		"invalid ttl":                 "version: 1\nimage: x\nttl: tomorrow\n",
		"invalid memory":              "version: 1\nimage: x\nresources:\n  memory: 1\n",
		"invalid port":                "version: 1\nimage: x\nports: [0/tcp]\n",
		"read-only storage":           "version: 1\nimage: x\nresources:\n  storage: 1GiB\nsecurity:\n  read_only: true\n",
		"restricted ports":            "version: 1\nimage: x\nports: [3000/tcp]\nsecurity:\n  profile: restricted\n",
		"restricted disabled control": "version: 1\nimage: x\nsecurity: {profile: restricted, read_only: false}\n",
		"restricted pid increase":     "version: 1\nimage: x\nsecurity: {profile: restricted}\nresources: {pids: 129}\n",
		"no-network ports":            "version: 1\nimage: x\nports: [3000/tcp]\nsecurity:\n  network: none\n",
		"invalid env key":             "version: 1\nimage: x\nenv:\n  'BAD KEY': value\n",
	}
	for name, contents := range tests {
		t.Run(name, func(t *testing.T) {
			value, err := template.Parse([]byte(contents))
			if err == nil {
				err = validateTemplateValues(value)
			}
			if err == nil {
				err = validateTemplateConflicts(value)
			}
			if err == nil {
				t.Fatal("expected invalid template error")
			}
		})
	}
}

func TestApplyTemplateRejectsInvalidFlagEnvironmentKey(t *testing.T) {
	path := writeTemplate(t, "version: 1\nimage: x\n")
	o := &options{}
	cmd := templateOptionsCommand(o)
	set(t, cmd, "env", "BAD KEY=value")
	if _, err := applyTemplate(cmd, path, o); err == nil {
		t.Fatal("expected invalid environment key error")
	}
}

func templateOptionsCommand(o *options) *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Flags().StringVar(&o.ttl, "ttl", "", "")
	cmd.Flags().StringVar(&o.memory, "memory", "", "")
	cmd.Flags().StringVar(&o.cpus, "cpus", "", "")
	cmd.Flags().Int64("pids-limit", 0, "")
	cmd.Flags().String("storage", "", "")
	cmd.Flags().StringVar(&o.security.Profile, "profile", "", "")
	cmd.Flags().StringVar(&o.security.Network, "network", "", "")
	cmd.Flags().Bool("read-only", false, "")
	cmd.Flags().Bool("drop-all-capabilities", false, "")
	cmd.Flags().Bool("no-new-privileges", false, "")
	cmd.Flags().StringArrayVar(&o.ports, "port", nil, "")
	cmd.Flags().StringArrayVar(&o.env, "env", nil, "")
	return cmd
}

func set(t *testing.T, cmd *cobra.Command, flag, value string) {
	t.Helper()
	if err := cmd.Flags().Set(flag, value); err != nil {
		t.Fatal(err)
	}
}

func writeTemplate(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "opensbx.yaml")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
