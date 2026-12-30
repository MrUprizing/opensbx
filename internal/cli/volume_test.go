package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func TestVolumeCommands(t *testing.T) {
	const item = `{"id":"vol-1","name":"npm-cache","runtime":"docker","size_mib":5120,"capacity_mib":5120,"created_at":"2026-02-01T12:00:00Z","attachments":["sbx-1"]}`
	const version = `{"id":"vol-2","name":"stable","parent_id":"vol-1","runtime":"docker","size_mib":0,"capacity_mib":4096,"created_at":"2026-02-02T12:00:00Z","attachments":[]}`
	for _, tc := range []struct{ args, operation, body, reply, want string }{
		{"create npm-cache --size 5GiB -q", "POST /v1/volumes", `{"name":"npm-cache","size_mib":5120}`, item, "vol-1\n"},
		{"create npm-cache", "POST /v1/volumes", `{"name":"npm-cache"}`, item, "size_mib: 5120\n"},
		{"ls", "GET /v1/volumes", "", "[" + item + "]", "vol-1\tnpm-cache\tdocker\t5120\t5120\t1\t2026-02-01T12:00:00Z\n"},
		{"list --json", "GET /v1/volumes", "", "[" + item + "]", "[" + item + "]"},
		{"inspect npm-cache", "GET /v1/volumes/npm-cache", "", item, "capacity_mib: 5120\n"},
		{"rm vol-1 --json", "DELETE /v1/volumes/vol-1", "", "", `{"id":"vol-1","status":"removed"}`},
		{"version create npm-cache --name stable --json", "POST /v1/volumes/npm-cache/versions", `{"name":"stable"}`, version, version},
		{"version ls npm-cache -q", "GET /v1/volumes/npm-cache/versions", "", "[" + version + "]", "vol-2\n"},
		{"version inspect vol-1 stable --json", "GET /v1/volumes/vol-1/versions/stable", "", version, version},
		{"version remove npm-cache stable", "DELETE /v1/volumes/npm-cache/versions/stable", "", `{"status":"removed"}`, "id: stable\nstatus: removed\n"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			var calls atomic.Int32
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, tc.operation, r.Method+" "+r.RequestURI)
				assert.Equal(t, "Bearer cli-fixture-key", r.Header.Get("Authorization"))
				data, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				if tc.body != "" {
					assert.JSONEq(t, tc.body, string(data))
				} else {
					assert.Empty(t, data)
				}
				if tc.reply == "" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			})
			var out bytes.Buffer
			require.NoError(t, Run(t.Context(), strings.Fields("volume "+tc.args), nil, &out, io.Discard))
			require.Equal(t, int32(1), calls.Load())
			switch {
			case strings.Contains(tc.args, "--json"):
				require.JSONEq(t, tc.want, out.String())
			case strings.HasPrefix(tc.args, "inspect "), tc.args == "create npm-cache":
				require.Contains(t, out.String(), tc.want)
			default:
				require.Equal(t, tc.want, out.String())
			}
		})
	}
}

func TestVolumeCommandsReturnServerErrors(t *testing.T) {
	for _, args := range []string{
		"create cache",
		"version create cache --name stable",
		"ls",
		"version ls cache",
		"inspect cache",
		"version inspect cache stable",
		"rm cache",
		"version rm cache stable",
	} {
		t.Run(args, func(t *testing.T) {
			useCLI(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"code":"conflict","message":"volume is attached"}`)
			})

			err := Run(t.Context(), strings.Fields("volume "+args), nil, io.Discard, io.Discard)
			require.Error(t, err)
			require.Contains(t, err.Error(), "409")
		})
	}
}

func TestVolumeAndMountValidationIsOffline(t *testing.T) {
	useCLI(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
	})
	for _, args := range []string{
		"volume create ../bad", "volume create cache --size=", "volume create cache --size 1",
		"volume create cache --size 0MiB", "volume create cache --size 2.5MiB",
		"volume version create cache", "volume version create cache --name=",
		"volume version create cache --name x --size 5GiB", "volume version inspect cache",
		"volume version rm cache ../bad", "volume ls --json -q", "volume inspect cache -q",
		"snapshot restore base --yes --mount x:/cache", "clone dev --mount x:/cache",
		"snapshot create dev --mount x:/cache", "warm local --mount x:/cache",
		"create local --mount=", "create local --mount cache", "create local --mount cache:relative",
		"create local --mount cache@:/app", "create local --mount cache@stable:/app",
		"create local --mount cache@stable:/app:rw", "create local --mount cache:/app:ro",
		"create local --mount cache:/app:", "create local --mount cache:/proc/data",
		"create local --mount cache:/app --mount other:/app/nested",
		"create local --mount cache:/app --mount cache:/data",
		"create local --copy . --mount cache:/workspace/deps --dry-run",
		"sandbox ensure dev --image local --mount cache:/app --read-only",
		"run local --profile restricted --mount x:/app -- sh", "run local --mount -- --help",
	} {
		require.Error(t, Run(t.Context(), strings.Fields(args), nil, io.Discard, io.Discard), args)
	}
	path := writeTemplate(t, `{"version":1,"snapshot":"base"}`)
	require.ErrorContains(t, Run(t.Context(), []string{"snapshot", "restore", "--yes", "--template", path, "--mount", "x:/cache"}, nil, io.Discard, io.Discard), "--mount")
	var out bytes.Buffer
	require.NoError(t, Complete([]string{"run", "local", "--", "sh", "--mount", "n"}, &out))
	require.NotContains(t, out.String(), "npm-cache")
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"volume", "version"}, nil, &out, io.Discard))
	require.Contains(t, out.String(), "opensbx volume version create npm-cache --name stable")
}

func TestVolumeMountsOnCreateAndInspect(t *testing.T) {
	const mounts = `[{"volume":"npm-cache","destination":"/root/.npm"},{"volume":"npm-cache","version":"stable","destination":"/cache","read_only":true}]`
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.RequestURI {
		case "POST /v1/sandboxes":
			var req models.CreateSandboxRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			data, err := json.Marshal(req.Mounts)
			assert.NoError(t, err)
			assert.JSONEq(t, mounts, string(data))
		case "GET /v1/sandboxes/sbx-123":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"sbx-123","mounts":`+mounts+`}`)
			return
		case "GET /v1/sandboxes/resolve?target=demo":
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
		}
		serveCLIResponse(w, r)
	})
	args := []string{"create", "local", "--mount", "npm-cache:/root/.npm", "--mount", "npm-cache@stable:/cache:ro"}
	require.NoError(t, Run(t.Context(), args, nil, io.Discard, io.Discard))
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"inspect", "demo"}, nil, &out, io.Discard))
	for _, want := range []string{"mounts:", "destination: /root/.npm", "volume: npm-cache", "version: stable", "read_only: true"} {
		require.Contains(t, out.String(), want)
	}
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"inspect", "demo", "--json"}, nil, &out, io.Discard))
	require.JSONEq(t, `{"id":"sbx-123","mounts":`+mounts+`}`, out.String())
	out.Reset()
	require.NoError(t, Run(t.Context(), append(args, "--copy", t.TempDir(), "--dry-run", "--json"), nil, &out, io.Discard))
	var preview struct{ Mounts json.RawMessage }
	require.NoError(t, json.Unmarshal(out.Bytes(), &preview))
	require.JSONEq(t, mounts, string(preview.Mounts))
}

func TestVolumeCompletions(t *testing.T) {
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.RequestURI {
		case "GET /v1/volumes":
			_, _ = io.WriteString(w, `[{"id":"vol-1","name":"npm-cache"},{"id":"vol-2","name":"n/bad"}]`)
		case "GET /v1/volumes/npm-cache/versions":
			_, _ = io.WriteString(w, `[{"id":"vol-3","name":"stable"}]`)
		default:
			t.Errorf("unexpected completion: %s %s", r.Method, r.RequestURI)
		}
	})
	for args, want := range map[string]string{
		"volume create n":                    ":4\n",
		"volume inspect n":                   "npm-cache\n:4\n",
		"volume version ls n":                "npm-cache\n:4\n",
		"volume version rm npm-cache st":     "stable\n:4\n",
		"create --mount n":                   "npm-cache\n:6\n",
		"run local --mount npm-cache@st":     "npm-cache@stable\n:6\n",
		"sandbox ensure dev --mount x:/dest": ":6\n",
	} {
		var out bytes.Buffer
		require.NoError(t, Complete(strings.Fields(args), &out))
		require.Equal(t, want, out.String(), args)
	}
}
