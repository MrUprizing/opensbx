//go:build e2e && performance

package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"opensbx/internal/client"
	"opensbx/models"
)

// Use the same small project across transports. Client construction, snapshot
// preparation and native inventory checks are outside the workflow timers.
func measureAgents(t *testing.T, h *harness, r *performanceReport) {
	c, err := client.New(strings.TrimPrefix(h.endpoint, "http://"), h.key)
	require.NoError(t, err)
	defer c.Close()
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	m := mcp.NewClient(&mcp.Implementation{Name: "opensbx-benchmark", Version: "1"}, nil)
	session, err := m.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: h.endpoint + "/v1/mcp", MaxRetries: -1, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearerTransport{transport, h.key}, Timeout: 90 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil)
	require.NoError(t, err)
	defer session.Close()
	call := func(name string, args map[string]any, into any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(t, err)
		require.False(t, res.IsError, "%s failed: %v", name, res.Content)
		if into != nil {
			b, err := json.Marshal(res.StructuredContent)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(b, into))
		}
	}
	const path = "/tmp/answer.js"
	const source = `console.log(6*7)`
	id := createPerformanceSandbox(t, h, nil).ID
	h.api(t, "PUT", "/v1/sandboxes/"+id+"/files?path="+path, models.FileWriteRequest{Content: source}, 200, nil)
	h.api(t, "POST", "/v1/sandboxes/"+id+"/stop", nil, 200, nil)
	var snap models.Snapshot
	h.api(t, "POST", "/v1/sandboxes/"+id+"/snapshots", nil, 201, &snap)
	require.NoError(t, h.trackSnapshotCache(snap.Digest))
	h.remove(t, id)
	for _, mode := range []string{"rest", "cli", "mcp"} {
		for _, scenario := range []string{"execute", "edit_test", "reuse"} {
			start := time.Now()
			var sb models.CreateSandboxResponse
			switch mode {
			case "rest":
				if scenario == "reuse" {
					h.api(t, "POST", "/v1/snapshots/"+snap.ID+"/restore", models.RestoreRequest{Confirm: true}, 201, &sb)
				} else {
					h.api(t, "POST", "/v1/sandboxes", performanceRequest(nil), 201, &sb)
				}
			case "cli":
				args := []string{"create", importedImage, "--quiet"}
				if scenario == "reuse" {
					args = []string{"snapshot", "restore", snap.ID, "--yes", "--quiet"}
				}
				sb.ID = strings.TrimSpace(string(benchmarkCLI(t, h, nil, args...)))
			case "mcp":
				if scenario == "reuse" {
					call("snapshot_restore", map[string]any{"id": snap.ID, "confirm": true}, &sb)
				} else {
					call("sandbox_create", map[string]any{"image": importedImage}, &sb)
				}
			}
			elapsed := time.Since(start)
			verifyCreated(t, h, sb.ID)
			base := "/v1/sandboxes/" + sb.ID
			write := func(p, code string) {
				switch mode {
				case "rest":
					h.api(t, "PUT", base+"/files?path="+p, models.FileWriteRequest{Content: code}, 200, nil)
				case "cli":
					benchmarkCLI(t, h, []byte(code), "file", "write", sb.ID, p)
				case "mcp":
					call("file_write", map[string]any{"sandbox_id": sb.ID, "path": p, "content": code}, nil)
				}
			}
			read := func(p string) string {
				var data models.FileReadResponse
				switch mode {
				case "rest":
					h.api(t, "GET", base+"/files?path="+p, nil, 200, &data)
				case "cli":
					return string(benchmarkCLI(t, h, nil, "file", "read", sb.ID, p))
				case "mcp":
					call("file_read", map[string]any{"sandbox_id": sb.ID, "path": p}, &data)
				}
				return data.Content
			}
			start = time.Now()
			switch scenario {
			case "execute":
				write(path, source)
			case "edit_test":
				write("/tmp/lib.js", "module.exports=41")
				write(path, `const n=require("./lib");require("assert").equal(n,42);require("fs").writeFileSync("/tmp/result","ok");console.log(n)`)
				require.Equal(t, "module.exports=41", read("/tmp/lib.js"))
				write("/tmp/lib.js", "module.exports=42")
			}
			var stdout string
			switch mode {
			case "rest":
				cmd := h.command(t, sb.ID, "node", path)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				done, err := c.Wait(ctx, sb.ID, cmd.ID)
				cancel()
				require.NoError(t, err)
				require.Zero(t, *done.ExitCode)
				var logs models.CommandLogsResponse
				h.api(t, "GET", base+"/cmd/"+cmd.ID+"/logs", nil, 200, &logs)
				stdout = logs.Stdout
			case "cli":
				stdout = string(benchmarkCLI(t, h, nil, "exec", sb.ID, "--", "node", path))
			case "mcp":
				var result models.RunResult
				call("command_run", map[string]any{"sandbox_id": sb.ID, "command": "node", "args": []string{path}}, &result)
				require.Zero(t, result.ExitCode)
				stdout = result.Stdout
			}
			require.Equal(t, "42\n", stdout)
			if scenario == "edit_test" {
				require.Equal(t, "ok", read("/tmp/result"))
			}
			switch mode {
			case "rest":
				h.api(t, "DELETE", base, nil, 204, nil)
			case "cli":
				benchmarkCLI(t, h, nil, "rm", sb.ID)
			case "mcp":
				call("sandbox_delete", map[string]any{"id": sb.ID}, nil)
			}
			r.record("agent/"+scenario+"/"+mode, "create or restore through validated output and delete, excluding inventory checks", elapsed+time.Since(start))
			states, err := h.inventory()
			require.NoError(t, err)
			require.NotContains(t, states, h.owned[sb.ID])
		}
	}
	h.api(t, "DELETE", "/v1/snapshots/"+snap.ID, nil, 204, nil)
}
