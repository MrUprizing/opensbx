package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"opensbx/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnapshotPolicyValidationIsOffline(t *testing.T) {
	useCLI(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	})
	for _, args := range []string{
		"create local --keep-last-snapshots 2", "clone demo --snapshot-expiration 7d",
		"sandbox ensure dev --image local --snapshot-on-stop=false --keep-last-snapshots 2",
		"create local --snapshot-on-stop --keep-last-snapshots 0",
		"create local --snapshot-on-stop --keep-last-snapshots -1",
		"create local --snapshot-on-stop --keep-last-snapshots 2.5",
		"snapshot restore base --yes --snapshot-on-stop --snapshot-expiration=",
		"create local --snapshot-on-stop --snapshot-expiration 0d",
		"create local --snapshot-on-stop --snapshot-expiration 1.5d",
		"create local --snapshot-on-stop --snapshot-expiration 106752d",
		"create local --snapshot-on-stop --snapshot-expiration -1s",
		"create local --snapshot-on-stop --snapshot-expiration 1500ms",
		"run local --snapshot-on-stop -- sh", "sandbox run local --snapshot-expiration 7d -- sh",
		"warm local --snapshot-on-stop", "snapshot create demo --snapshot-on-stop",
		"snapshot prune --dry-run --keep-last-snapshots 2",
	} {
		err := Run(t.Context(), strings.Fields(args), nil, io.Discard, io.Discard)
		require.ErrorContains(t, err, "snapshot", args)
	}
}

func TestSnapshotTreePreservesPreorderAndBoundsIndentation(t *testing.T) {
	const reply = `{"nodes":[
		{"depth":-1,"missing_parent":true,"snapshot":{"id":"z","name":"base\n","sandbox_id":"sb-1","parent_snapshot_id":"gone\t","trigger":"manual","size":81}},
		{"depth":1,"snapshot":{"id":"b","sandbox_id":"sb-2\u001b","parent_snapshot_id":"z","cloned_from":"sb-0\r","trigger":"stop\n","size":45}},
		{"depth":2147483647,"snapshot":{"id":"a","sandbox_id":"sb-3","parent_snapshot_id":"b","trigger":"ttl","size":21}}
	]}`
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET /v1/snapshots?view=tree", r.Method+" "+r.RequestURI)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	})
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"snapshot", "tree"}, nil, &out, io.Discard))
	require.Equal(t, "z (base\\n) sandbox=sb-1 parent=gone\\t (missing parent) trigger=manual size=81 bytes\n"+
		"  b sandbox=sb-2\\x1b cloned_from=sb-0\\r parent=z trigger=stop\\n size=45 bytes\n"+
		strings.Repeat(" ", 64)+"a sandbox=sb-3 parent=b trigger=ttl size=21 bytes\n", out.String())
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"snapshot", "tree", "--json"}, nil, &out, io.Discard))
	var tree models.SnapshotTree
	require.NoError(t, json.Unmarshal(out.Bytes(), &tree))
	require.Len(t, tree.Nodes, 3)
	require.Equal(t, "base\n", tree.Nodes[0].Snapshot.Name)
	require.Equal(t, 2147483647, tree.Nodes[2].Depth)
	require.ErrorIs(t, Run(t.Context(), []string{"snapshot", "tree"}, nil, closedOutput{}, io.Discard), io.ErrClosedPipe)
}

func TestSnapshotPrune(t *testing.T) {
	const report = `{"dry_run":false,"budget_bytes":150,"used_bytes":300,"reclaimable_bytes":100,"over_budget_bytes":50,
		"candidates":[{"id":"snap-1","sandbox_id":"sb-1","size":100,"reason":"expired\n"}],
		"protected":[{"id":"snap-2","sandbox_id":"sb-2","size":200,"reason":"last-valid\u001b"}],
		"deferred":["snap-1\t"]}`
	useCLI(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST /v1/snapshots/prune", r.Method+" "+r.RequestURI)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		if string(body) == `{"dry_run":true}` {
			_, _ = io.WriteString(w, `{"dry_run":true,"candidates":[],"protected":[],"deferred":[]}`)
			return
		}
		assert.JSONEq(t, `{"confirm":true}`, string(body))
		_, _ = io.WriteString(w, report)
	})
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"snapshot", "prune", "--dry-run"}, nil, &out, io.Discard))
	require.Contains(t, out.String(), "dry_run: true")
	require.Contains(t, out.String(), "candidates: 0")
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"snapshot", "prune", "--yes"}, nil, &out, io.Discard))
	require.Equal(t, "dry_run: false\nbudget_bytes: 150\nused_bytes: 300\nreclaimable_bytes: 100\nover_budget_bytes: 50\n"+
		"candidates: 1\n  snap-1 sandbox=sb-1 size=100 bytes reason=expired\\n\n"+
		"protected: 1\n  snap-2 sandbox=sb-2 size=200 bytes reason=last-valid\\x1b\ndeferred: 1\n  snap-1\\t\n", out.String())
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"snapshot", "prune", "--yes", "--json"}, nil, &out, io.Discard))
	require.JSONEq(t, report, out.String())
	require.ErrorIs(t, Run(t.Context(), []string{"snapshot", "prune", "--dry-run"}, nil, closedOutput{}, io.Discard), io.ErrClosedPipe)
}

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
		{[]string{"snapshot", "restore", "Base_1.0", "--yes", "--quiet"}, false,
			"POST /v1/snapshots/Base_1.0/restore", `{"confirm":true}`, created, "sbx-new\n"},
		{[]string{"snapshot", "restore", "snap-1", "--yes", "--name", "new", "--tag", "team=api", "--storage", "2GiB", "--read-only=false", "-p", "8080/udp", "-e", "A=1,2"}, false,
			"POST /v1/snapshots/snap-1/restore", `{"confirm":true,"name":"new","tags":{"team":"api"},"resources":{"storage_mib":2048},"security":{"read_only":false},"ports":["8080/udp"],"env":["A=1,2"]}`, created, "id: sbx-new\n"},
		{[]string{"snapshot", "restore", "--template", path, "--yes", "--name", "new", "--tag", "team=api", "--read-only=false", "-p", "8080", "--ttl", "1m", "-e", "BASE=flag", "-q"}, false,
			"POST /v1/snapshots/Base_1.0/restore", `{"confirm":true,"name":"new","tags":{"team":"api"},"resources":{"memory":1024},"security":{"read_only":false},"ports":["8080"],"timeout":60,"env":["BASE=flag","OTHER=keep"]}`, created, "sbx-new\n"},
		{[]string{"snapshot", "restore", "base", "--yes", "--snapshot-on-stop", "--keep-last-snapshots", "4", "--snapshot-expiration", "7d", "--json"}, false,
			"POST /v1/snapshots/base/restore", `{"confirm":true,"snapshot_policy":{"on_stop":true,"keep_last":4,"expiration_seconds":604800}}`, created, created},
		{[]string{"clone", "demo", "--snapshot-on-stop", "--snapshot-expiration", "2h30m", "-q"}, true,
			"POST /v1/sandboxes/sbx-123/clone", `{"snapshot_policy":{"on_stop":true,"expiration_seconds":9000}}`, created, "sbx-new\n"},
		{[]string{"create", "local", "--snapshot-on-stop", "-q"}, false,
			"POST /v1/sandboxes", `{"image":"local","ports":null,"timeout":0,"resources":null,"env":null,"snapshot_policy":{"on_stop":true}}`, created, "sbx-new\n"},
		{[]string{"sandbox", "ensure", "dev", "--image", "local", "--snapshot-on-stop", "--keep-last-snapshots", "5", "-q"}, false,
			"POST /v1/sandboxes/ensure", `{"name":"dev","image":"local","ports":null,"timeout":0,"resources":null,"env":null,"snapshot_policy":{"on_stop":true,"keep_last":5}}`, created, "sbx-new\n"},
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
			var out, stderr bytes.Buffer
			t.Setenv("ADDR", addr)
			require.NoError(t, Run(t.Context(), tc.args, strings.NewReader(""), &out, &stderr))
			if strings.HasSuffix(tc.operation, "/restore") {
				require.Contains(t, stderr.String(), "files may contain secrets")
			} else {
				require.Empty(t, stderr.String())
			}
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
	imagePath := writeTemplate(t, `{"version":1,"image":"local"}`)
	var out bytes.Buffer
	require.NoError(t, Run(t.Context(), []string{"template", "validate", path, "--json"}, nil, &out, io.Discard))
	require.JSONEq(t, `{"valid":true,"snapshot":"base"}`, out.String())
	out.Reset()
	require.NoError(t, Run(t.Context(), []string{"snapshot", "restore", "--help"}, nil, &out, io.Discard))
	require.Contains(t, out.String(), "files may contain secrets")
	require.ErrorIs(t, Run(t.Context(), []string{"snapshot", "restore", "base", "--yes"}, nil, io.Discard, closedOutput{}), io.ErrClosedPipe)
	for _, args := range [][]string{
		{"snapshot", "restore", "base"}, {"snapshot", "restore", "base", "--yes=false"},
		{"snapshot", "restore", "--template", path, "-q"},
	} {
		err := Run(t.Context(), args, nil, io.Discard, io.Discard)
		require.ErrorContains(t, err, "files may contain secrets")
		require.ErrorContains(t, err, "--yes")
	}
	for _, args := range [][]string{
		{"snapshot", "create", "demo", "--name", "../base"},
		{"snapshot", "create", "demo", "--name="},
		{"snapshot", "create", "demo", "--cpus", "2"},
		{"snapshot", "inspect", "."}, {"snapshot", "rm", "x?y"},
		{"snapshot", "inspect", "base", "-q"}, {"snapshot", "ls", "-q", "--json"},
		{"create", "--snapshot", "base"}, {"sandbox", "create", "--snapshot", "base"},
		{"create", "--template", path}, {"sandbox", "create", "--template", path},
		{"snapshot", "restore", "--yes"}, {"snapshot", "restore", "base", "other", "--yes"},
		{"snapshot", "restore", "base", "--yes", "--template", path},
		{"snapshot", "restore", "--yes", "--template", imagePath},
		{"snapshot", "restore", "../base", "--yes"}, {"snapshot", "restore", "base", "--yes", "--json", "-q"},
		{"snapshot", "restore", "base", "--yes", "--network", "none", "-p", "80"},
		{"snapshot", "tree", "-q"}, {"snapshot", "prune", "--dry-run", "-q"},
		{"snapshot", "prune"}, {"snapshot", "prune", "--dry-run=false"}, {"snapshot", "prune", "--yes=false"},
		{"snapshot", "prune", "--yes", "--dry-run"}, {"clone", "demo", "--yes"},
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
	for _, args := range [][]string{{"snapshot", "inspect", "b"}, {"snapshot", "rm", "b"}, {"snapshot", "restore", "b"}, {"snapshot", "restore", "--yes", "b"}} {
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
	out.Reset()
	require.NoError(t, Complete([]string{"snapshot", "restore", "--template", "base.yaml", "b"}, &out))
	require.Equal(t, ":4\n", out.String())
}
