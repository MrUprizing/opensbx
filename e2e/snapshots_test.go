//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"opensbx/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func (h *harness) snapshots(t *testing.T) {
	var caps models.CapabilitiesResponse
	h.api(t, "GET", "/v1/capabilities", nil, 200, &caps)
	require.True(t, caps.Availability.Snapshots)
	var mounts []models.Mount
	if caps.Availability.Volumes {
		h.testVolume(t, "excluded")
		mounts = []models.Mount{{Volume: "excluded", Destination: "/cache"}}
	}
	var source models.CreateSandboxResponse
	h.api(t, "POST", "/v1/sandboxes", models.SandboxOptions{
		Mounts: mounts,
		Image:  importedImage, Security: &models.SecurityOptions{Network: "none"},
		Env: []string{"SNAP_SECRET=should-not-survive"}, Resources: &models.ResourceLimits{Memory: 512},
	}, 201, &source)
	require.NoError(t, h.captureOwnership())
	base := "/v1/sandboxes/" + source.ID
	t.Cleanup(func() { _, _, _ = h.request("DELETE", base, nil, h.key, nil) })
	h.api(t, "POST", base+"/snapshots", nil, 409, nil)
	// Only this sandbox needs a shell-only filesystem. Removing the Node
	// toolchain avoids repeatedly compressing it under -race and exercises
	// deletion of files inherited from the image, not just new files.
	cmd := h.command(t, source.ID, "sh", "-ec", `
		rm /usr/local/bin/node
		rm -rf /usr/local/include/node /usr/local/lib/node_modules /opt/yarn-v*
		mkdir /work
		printf '\000\377' >/work/data
		chmod 751 /work/data
		ln -s data /work/link
		echo "$1" >/work/id
	`, "sh", source.ID)
	require.Zero(t, *h.waitCommand(t, source.ID, cmd.ID).ExitCode)
	if len(mounts) > 0 {
		cmd = h.command(t, source.ID, "sh", "-ec", "echo private >/cache/marker")
		require.Zero(t, *h.waitCommand(t, source.ID, cmd.ID).ExitCode)
	}
	h.api(t, "POST", base+"/stop", nil, 200, nil)
	var snap models.Snapshot
	start := time.Now()
	h.api(t, "POST", base+"/snapshots", models.CreateSnapshotRequest{Name: "prepared"}, 201, &snap)
	t.Logf("snapshot capture=%s size=%d", time.Since(start), snap.Size)
	require.NoError(t, h.trackSnapshotCache(snap.Digest))
	require.Equal(t, source.ID, snap.SandboxID)
	require.Equal(t, "none", snap.Security.Network)
	require.EqualValues(t, 512, snap.Resources.Memory)
	t.Cleanup(func() {
		_, _, _ = h.request("DELETE", "/v1/snapshots/"+snap.ID, nil, h.key, nil)
	})
	h.api(t, "POST", base+"/snapshots", models.CreateSnapshotRequest{Name: "prepared"}, 409, nil)
	h.api(t, "POST", "/v1/snapshots/prepared/restore", models.RestoreRequest{Confirm: true, Security: &models.SecurityOptions{Network: "default"}}, 400, nil)
	h.api(t, "GET", "/v1/images/"+snap.Digest, nil, 404, nil)
	start = time.Now()
	var clone models.CreateSandboxResponse
	h.api(t, "POST", base+"/clone", nil, 201, &clone)
	t.Logf("direct clone=%s", time.Since(start))
	require.NoError(t, h.captureOwnership())
	h.remove(t, source.ID)
	if len(mounts) > 0 {
		h.api(t, "DELETE", "/v1/volumes/excluded", nil, 204, nil)
	}
	check := func(id string) {
		t.Helper()
		require.Empty(t, h.inspect(t, id).Mounts)
		command := h.command(t, id, "sh", "-ec", `
			test ! -e /cache/marker
			test ! -e /usr/local/bin/node
			test -z "${SNAP_SECRET+x}"
			test -L /work/link
			test -x /work/data
			test "$(cat /work/id)" = "$1"
			test "$(od -An -tx1 /work/link | tr -d ' ')" = 00ff
		`, "sh", source.ID)
		require.Zero(t, *h.waitCommand(t, id, command.ID).ExitCode)
	}
	check(clone.ID)
	cmd = h.command(t, clone.ID, "rm", "/work/data")
	require.Zero(t, *h.waitCommand(t, clone.ID, cmd.ID).ExitCode)
	h.remove(t, clone.ID)
	require.NoError(t, h.stop())
	h.start(t)
	var list []models.Snapshot
	h.api(t, "GET", "/v1/snapshots", nil, 200, &list)
	require.Len(t, list, 1)
	require.Equal(t, snap.ID, list[0].ID)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := mcp.NewClient(&mcp.Implementation{Name: "snapshot-e2e", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: h.endpoint + "/v1/mcp", MaxRetries: -1, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearerTransport{transport, h.key}, Timeout: 90 * time.Second},
	}, nil)
	require.NoError(t, err)
	defer session.Close()
	resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "opensbx://snapshots/" + snap.ID})
	require.NoError(t, err)
	require.Contains(t, resource.Contents[0].Text, snap.Digest)
	start = time.Now()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "snapshot_restore", Arguments: map[string]any{"id": snap.ID, "timeout": 180, "confirm": true}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	t.Logf("MCP restore=%s", time.Since(start))
	var restored models.CreateSandboxResponse
	raw, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &restored))
	require.NotEmpty(t, restored.ID)
	require.NoError(t, h.captureOwnership())
	out, stderr, err := h.commandCLI(t, nil, "snapshot", "restore", "prepared", "--yes", "--quiet")
	require.NoError(t, err, "%s", stderr)
	other := strings.TrimSpace(string(out))
	require.NotEqual(t, restored.ID, other)
	require.NoError(t, h.captureOwnership())
	h.api(t, "DELETE", "/v1/snapshots/"+snap.ID, nil, 204, nil)
	h.api(t, "GET", "/v1/snapshots/prepared", nil, 404, nil)
	for _, id := range []string{restored.ID, other} {
		detail := h.inspect(t, id)
		require.Equal(t, snap.Security, *detail.Security)
		require.EqualValues(t, 512, detail.Resources.Memory)
		check(id)
	}
	h.remove(t, other)

	// The parent snapshot is gone. Re-capture the descendant using the
	// original image's pinned config, not the removed private manifest.
	result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "command_run", Arguments: map[string]any{
		"sandbox_id": restored.ID, "command": "sh", "args": []string{"-ec", `echo second >/work/generation`},
	}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	require.JSONEq(t, `{"exit_code":0,"stdout":"","stderr":""}`, result.Content[0].(*mcp.TextContent).Text)
	h.api(t, "POST", "/v1/sandboxes/"+restored.ID+"/stop", nil, 200, nil)
	out, stderr, err = h.commandCLI(t, nil, "snapshot", "create", restored.ID, "--quiet")
	require.NoError(t, err, "%s", stderr)
	child := strings.TrimSpace(string(out))
	var next models.Snapshot
	h.api(t, "GET", "/v1/snapshots/"+child, nil, 200, &next)
	require.NoError(t, h.trackSnapshotCache(next.Digest))
	require.NotEqual(t, snap.Digest, next.Digest)
	h.remove(t, restored.ID)
	var last models.CreateSandboxResponse
	h.api(t, "POST", "/v1/snapshots/"+child+"/restore", models.RestoreRequest{
		Confirm:   true,
		Resources: &models.ResourceLimits{Memory: 768},
	}, 201, &last)
	require.NoError(t, h.captureOwnership())
	h.api(t, "DELETE", "/v1/snapshots/"+child, nil, 204, nil)
	detail := h.inspect(t, last.ID)
	require.Equal(t, snap.Security, *detail.Security)
	require.EqualValues(t, 768, detail.Resources.Memory)
	check(last.ID)
	cmd = h.command(t, last.ID, "grep", "-qx", "second", "/work/generation")
	require.Zero(t, *h.waitCommand(t, last.ID, cmd.ID).ExitCode)
	h.remove(t, last.ID)
}
