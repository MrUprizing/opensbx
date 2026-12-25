package cli

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotAndCloneOperations(t *testing.T) {
	const item = `{"id":"snap-1","name":"Base_1.0","sandbox_id":"sbx-123","runtime":"docker","size":234,"created_at":"2026-02-01T12:00:00Z"}`
	const created = `{"action":"created","sandbox":{"id":"sbx-new","name":"new","image":"local","state":"running","ports":[],"url":"","tags":{"team":"api","env":"dev"}}}`
	path := writeTemplate(t, `version: 1
snapshot: Base_1.0
resources: {memory: 1GiB}
ttl: 20m
ports: [3000]
env: {BASE: template, OTHER: keep}
security: {read_only: true}
`)
	for _, tc := range []struct {
		args                   []string
		resolve                bool
		operation, body, reply string
		want                   string
	}{
		{[]string{"snapshot", "create", "demo", "--name", "Base_1.0", "-q"}, true,
			"POST /v1/sandboxes/sbx-123/snapshots", `{"name":"Base_1.0"}`, item, "snap-1\n"},
		{[]string{"snapshot", "create", "sbx-1", "--json"}, true,
			"POST /v1/sandboxes/sbx-123/snapshots", `{}`, item, `"id":"snap-1"`},
		{[]string{"snapshot", "ls"}, false,
			"GET /v1/snapshots", "", "[" + item + "]", "snap-1\tBase_1.0\tsbx-123\tdocker\t234\t2026-02-01T12:00:00Z\n"},
		{[]string{"snapshot", "ls", "--quiet"}, false,
			"GET /v1/snapshots", "", "[" + item + "]", "snap-1\n"},
		{[]string{"snapshot", "ls", "--json"}, false,
			"GET /v1/snapshots", "", "[]", "[]\n"},
		{[]string{"snapshot", "inspect", "Base_1.0"}, false,
			"GET /v1/snapshots/Base_1.0", "", item, "id: snap-1\n"},
		{[]string{"snapshot", "rm", "snap-1", "--json"}, false,
			"DELETE /v1/snapshots/snap-1", "", "", `{"id":"snap-1","status":"removed"}` + "\n"},
		{[]string{"clone", "demo", "-q"}, true,
			"POST /v1/sandboxes/sbx-123/clone", `{}`, created, "sbx-new\n"},
		{[]string{"sandbox", "clone", "sbx-123", "--name", "new", "--tag", "team=api", "--tag", "env=dev", "--ttl", "30m", "--cpus", "1.5", "--pids-limit", "64", "--network", "none", "--no-new-privileges", "--env", "K=v", "--json"}, true,
			"POST /v1/sandboxes/sbx-123/clone", `{"name":"new","tags":{"team":"api","env":"dev"},"timeout":1800,"resources":{"cpus":1.5,"pids":64},"security":{"network":"none","no_new_privileges":true},"env":["K=v"]}`, created, created + "\n"},
		{[]string{"create", "--snapshot", "Base_1.0", "--quiet"}, false,
			"POST /v1/snapshots/Base_1.0/restore", `{}`, created, "sbx-new\n"},
		{[]string{"sandbox", "create", "--snapshot", "snap-1", "--name", "new", "--tag", "team=api", "--storage", "2GiB", "--read-only=false", "-p", "8080/udp", "-e", "A=1,2"}, false,
			"POST /v1/snapshots/snap-1/restore", `{"name":"new","tags":{"team":"api"},"resources":{"storage_mib":2048},"security":{"read_only":false},"ports":["8080/udp"],"env":["A=1,2"]}`, created, "id: sbx-new\n"},
		{[]string{"create", "--template", path, "--name", "new", "--tag", "team=api", "--read-only=false", "-p", "8080", "--ttl", "1m", "-e", "BASE=flag", "-q"}, false,
			"POST /v1/snapshots/Base_1.0/restore", `{"name":"new","tags":{"team":"api"},"resources":{"memory":1024},"security":{"read_only":false},"ports":["8080"],"timeout":60,"env":["BASE=flag","OTHER=keep"]}`, created, "sbx-new\n"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var calls atomic.Int32
			_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 && tc.resolve {
					assert.Equal(t, "GET /v1/sandboxes/resolve", r.Method+" "+r.URL.Path)
					assert.NotEmpty(t, r.URL.Query().Get("target"))
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"sandboxes":[{"id":"sbx-123","name":"demo","ports":["127.0.0.1:4000:80"],"env":["SECRET=private"]}]}`)
					return
				}
				assert.Equal(t, tc.operation, r.Method+" "+r.RequestURI)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				if tc.body != "" {
					assert.JSONEq(t, tc.body, string(body))
				} else {
					assert.Empty(t, body)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case "POST":
					w.WriteHeader(http.StatusCreated)
				case "DELETE":
					w.WriteHeader(http.StatusNoContent)
				}
				_, _ = io.WriteString(w, tc.reply)
			})
			var out bytes.Buffer
			t.Setenv("ADDR", addr)
			require.NoError(t, Run(t.Context(), tc.args, strings.NewReader(""), &out, io.Discard))
			if tc.resolve {
				require.Equal(t, int32(2), calls.Load())
			} else {
				require.Equal(t, int32(1), calls.Load())
			}
			if strings.HasPrefix(tc.want, "id: ") || strings.HasPrefix(tc.want, `"id":`) {
				require.Contains(t, out.String(), tc.want)
			} else if strings.HasPrefix(tc.want, "{") {
				require.JSONEq(t, tc.want, out.String())
			} else {
				require.Equal(t, tc.want, out.String())
			}
		})
	}
}

func TestSnapshotValidationIsOffline(t *testing.T) {
	_, addr := cliFixture(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	})
	t.Setenv("ADDR", addr)
	path := writeTemplate(t, `{"version":1,"snapshot":"base"}`)
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"template", "validate", path, "--json"}, nil, &out, io.Discard))
	require.JSONEq(t, `{"valid":true,"snapshot":"base"}`, out.String())
	for _, args := range [][]string{
		{"snapshot", "create", "demo", "--name", "../base"},
		{"snapshot", "create", "demo", "--name="},
		{"snapshot", "create", "demo", "--cpus", "2"},
		{"snapshot", "inspect", "."}, {"snapshot", "rm", "x?y"},
		{"snapshot", "inspect", "base", "-q"}, {"snapshot", "ls", "-q", "--json"},
		{"create", "node", "--snapshot", "base"}, {"create", "--snapshot="},
		{"create", "--snapshot", "base", "--template", path},
		{"create", "--snapshot", "base", "--network", "none", "-p", "80"},
		{"run", "--snapshot", "base", "--", "sh"}, {"run", "--template", path, "--", "sh"},
		{"clone", "demo", "--memory", "2"}, {"clone", "demo", "--profile", "restricted", "-p", "80"},
		{"clone", "demo", "--json", "-q"}, {"clone", "demo", "--template", path},
	} {
		require.Error(t, Run(t.Context(), args, nil, io.Discard, io.Discard), "%q", args)
	}
}

func TestSnapshotCompletionsUseOnlyTheRelevantCollection(t *testing.T) {
	_, addr := cliFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.RequestURI == "/v1/snapshots" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"id":"snap-1","name":"base"},{"id":"snap-2","name":"bad/name"},{"id":"snap-3","name":"snap-3"}]`)
			return
		}
		serveCLIResponse(w, r)
	})
	t.Setenv("ADDR", addr)
	for _, args := range [][]string{{"snapshot", "inspect", "b"}, {"snapshot", "rm", "b"}, {"create", "--snapshot", "b"}} {
		var out bytes.Buffer
		require.NoError(t, Complete(args, &out))
		require.Equal(t, "base\n:4\n", out.String(), "%q", args)
	}
	var out bytes.Buffer
	require.NoError(t, Complete([]string{"snapshot", "create", "d"}, &out))
	require.Equal(t, "demo\n:4\n", out.String())
	out.Reset()
	require.NoError(t, Complete([]string{"snapshot", "inspect", "snap-3"}, &out))
	require.Equal(t, "snap-3\n:4\n", out.String())
}
