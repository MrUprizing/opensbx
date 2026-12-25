package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/internal/template"
)

type templateDestination struct {
	io.Writer
	closeErr error
	closes   int
}

func (d *templateDestination) Close() error {
	d.closes++
	return d.closeErr
}

func TestWriteTemplateFileClosesOnceAndPreservesFirstFailure(t *testing.T) {
	const body = "version: 1\nimage: local\n"
	for _, tc := range []struct {
		name     string
		limit    int
		closeErr error
		want     error
	}{
		{"complete", len(body), nil, nil},
		{"partial write", 5, nil, io.ErrShortWrite},
		{"close after full write", len(body), io.ErrClosedPipe, io.ErrClosedPipe},
		{"write and close", 5, io.ErrClosedPipe, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			dst := &templateDestination{Writer: limitedOutput{&buf, tc.limit}, closeErr: tc.closeErr}
			err := writeTemplateFile(dst, []byte(body))
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, body[:tc.limit], buf.String())
			require.Equal(t, 1, dst.closes)
		})
	}
}

func TestTemplateInitAndValidateOffline(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ADDR", "invalid")
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"template", "init", "--json"}, nil, &out, io.Discard))
	require.JSONEq(t, `{"path":"opensbx.yaml"}`, out.String())
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"template", "validate", "opensbx.yaml"}, nil, &out, io.Discard))
	require.Equal(t, "Valid template for node:22-alpine\n", out.String())
	out.Reset()
	path := writeTemplate(t, "version: 1\nsnapshot: stable\n")
	require.NoError(t, Run(t.Context(), []string{"template", "validate", path, "--json"}, nil, &out, io.Discard))
	require.JSONEq(t, `{"valid":true,"snapshot":"stable"}`, out.String())
}

func TestTemplateEgressOverridesByRuleGroup(t *testing.T) {
	path := writeTemplate(t, `version: 1
image: node:24
security:
  network: allowlist
  allow_domains: [a.example]
  deny_domains: [bad.example]
  allow_cidrs: [1.1.1.1/32]
  deny_cidrs: [8.8.8.0/24]
  block_private_networks: true
`)
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Security json.RawMessage `json:"security"`
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.JSONEq(t, `{"network":"allowlist","allow_domains":["b.example","c.example"],"deny_domains":["bad.example"],"allow_cidrs":["1.1.1.1/32"],"deny_cidrs":["8.8.8.0/24"],"block_private_networks":true}`, string(body.Security))
		_, _ = io.WriteString(w, `{"action":"created","sandbox":{"id":"sbx-new"}}`)
	})
	require.NoError(t, Run(t.Context(), []string{"template", "validate", path}, nil, io.Discard, io.Discard))
	require.NoError(t, Run(t.Context(), []string{"create", "--template", path, "--allow-domain", "b.example", "--allow-domain", "c.example"}, nil, io.Discard, io.Discard))
}

func TestTemplateCreateTranslatesLimitsAndSecurity(t *testing.T) {
	path := writeTemplate(t, `version: 1
image: node:22
ttl: 3m
resources: {cpus: 1.25, memory: 1GiB, pids: 32, storage: 2GiB}
ports: [8080/tcp, 53/udp]
security: {profile: compatible, network: default, read_only: false, drop_all_capabilities: true, no_new_privileges: true}
env: {B: original, A: keep}
`)
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST /v1/sandboxes", r.Method+" "+r.RequestURI)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{
			"image":"node:22","name":"demo","tags":{"team":"api","env":"dev"},"timeout":180,"ports":["8080/tcp","53/udp"],"env":["A=keep","B=new"],
			"resources":{"cpus":1.25,"memory":1024,"pids":32,"storage_mib":2048},
			"security":{"profile":"compatible","network":"default","read_only":false,"drop_all_capabilities":true,"no_new_privileges":true}
		}`, string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"action":"created","sandbox":{"id":"sbx-new"}}`)
	})
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"create", "--template", path, "-e", "B=new", "--name", "demo", "--tag", "team=api", "--tag", "env=dev", "-q"}, nil, &out, io.Discard))
	require.Equal(t, "sbx-new\n", out.String())
}

func TestTemplateValidationAndCreateRejectInvalidFilesOffline(t *testing.T) {
	t.Setenv("ADDR", "invalid")
	const header = "version: 1\nimage: node\n"
	for _, tc := range []struct{ contents, want string }{
		{"version: 2\nimage: node", "version must be 1"},
		{header + `ttl: ""`, "nonempty duration"},
		{header + `resources: {storage: 512KiB}`, "resources.storage"},
		{header + `env: {VALUE: "a\0b"}`, "must not contain NUL"},
		{header + "ports: [80]\nsecurity: {network: none}", "isolated networking"},
		{strings.Repeat("x", template.MaxBytes+1), "1 MiB"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			path := writeTemplate(t, tc.contents)
			for _, args := range [][]string{{"template", "validate", path}, {"create", "--template", path}} {
				var out bytes.Buffer
				err := Run(t.Context(), args, nil, &out, io.Discard)
				require.ErrorContains(t, err, tc.want)
				require.Empty(t, out.String())
			}
		})
	}
	dir := t.TempDir()
	_, err := readTemplate(dir)
	require.Error(t, err)
	err = Run(t.Context(), []string{"create", "--template", filepath.Join(dir, "missing")}, nil, io.Discard, io.Discard)
	require.ErrorIs(t, err, os.ErrNotExist)
	err = Run(t.Context(), []string{"create", "--template", writeTemplate(t, header), "-e", "BAD"}, nil, io.Discard, io.Discard)
	require.ErrorContains(t, err, "KEY=VALUE")
	require.Nil(t, templateStorage("2"))
}

func TestEmptyFlagsCannotSilentlyResetTemplateLimits(t *testing.T) {
	t.Setenv("ADDR", "invalid")
	path := writeTemplate(t, "version: 1\nimage: node\nttl: 1h\nresources: {cpus: 4, memory: 4GiB}\n")
	for _, flag := range []string{"--ttl", "--memory", "--cpus"} {
		for _, args := range [][]string{
			{"create", "--template", path, flag + "="},
			{"run", "--template", path, flag, "", "--", "node"},
			{"clone", "demo", flag + "="},
		} {
			err := Run(t.Context(), args, nil, io.Discard, io.Discard)
			require.ErrorContains(t, err, flag, "%q", args)
		}
	}
}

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
	const edited = "version: 1\nimage: custom\n"
	require.NoError(t, os.WriteFile(path, []byte(edited), 0600))
	out.Reset()
	err = Run(t.Context(), []string{"template", "init", path, "--json"}, nil, &out, io.Discard)
	require.ErrorIs(t, err, os.ErrExist)
	require.Empty(t, out.String())
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, edited, string(got))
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
