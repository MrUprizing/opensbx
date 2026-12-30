//go:build e2e

package e2e_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"opensbx/models"

	"github.com/stretchr/testify/require"
)

func (h *harness) automaticSnapshots(t *testing.T) {
	cli := func(args ...string) []byte {
		t.Helper()
		out, stderr, err := h.commandCLI(t, nil, args...)
		require.NoError(t, err, "%s", stderr)
		return out
	}
	id := strings.TrimSpace(string(cli("create", importedImage, "--network", "none", "--snapshot-on-stop",
		"--keep-last-snapshots", "1", "--snapshot-expiration", "7d", "--quiet")))
	require.NoError(t, h.captureOwnership())
	path := "/v1/sandboxes/" + id
	policy := &models.SnapshotPolicy{OnStop: true, KeepLast: 1, ExpirationSeconds: 604800}
	require.Equal(t, policy, h.inspect(t, id).SnapshotPolicy)
	run := func(target, script string) {
		t.Helper()
		cmd := h.command(t, target, "sh", "-ec", script)
		require.Zero(t, *h.waitCommand(t, target, cmd.ID).ExitCode)
	}
	run(id, `rm -rf /usr/local/bin/node /usr/local/include/node /usr/local/lib/node_modules /opt/yarn-v*
echo first >/version`)
	require.NoError(t, h.stop())
	h.start(t)
	detail := h.inspect(t, id)
	require.Equal(t, policy, detail.SnapshotPolicy)
	require.Empty(t, detail.SnapshotStatus, "daemon shutdown must not request a capture")
	h.api(t, "POST", path+"/start", nil, 200, nil)
	h.api(t, "POST", path+"/stop", nil, 200, nil)
	wait := func(trigger, previous string) models.Snapshot {
		t.Helper()
		var d models.SandboxDetail
		eventually(t, 2*time.Minute, "waiting for automatic "+trigger+" snapshot", func() (bool, string) {
			d = h.inspect(t, id)
			require.NotEqual(t, "failed", d.SnapshotStatus, d.SnapshotError)
			return d.SnapshotStatus == "ready" && d.LastSnapshotID != previous, d.SnapshotStatus
		})
		require.False(t, d.Running)
		require.Nil(t, d.ExpiresAt)
		require.Equal(t, trigger, d.SnapshotTrigger)
		var snap models.Snapshot
		h.api(t, "GET", "/v1/snapshots/"+d.LastSnapshotID, nil, 200, &snap)
		require.Equal(t, id, snap.SandboxID)
		require.Equal(t, trigger, snap.Trigger)
		require.Equal(t, 1, snap.KeepLast)
		require.Equal(t, snap.CreatedAt.Add(7*24*time.Hour), *snap.ExpiresAt)
		require.Equal(t, "none", snap.Security.Network)
		require.NoError(t, h.trackSnapshotCache(snap.Digest))
		return snap
	}
	first := wait("stop", "")
	h.api(t, "POST", path+"/stop", nil, 409, nil)
	var manual models.Snapshot
	h.api(t, "POST", path+"/snapshots", nil, 201, &manual)
	require.Equal(t, "manual", manual.Trigger)
	require.Nil(t, manual.ExpiresAt)
	h.api(t, "POST", "/v1/snapshots/"+first.ID+"/restore", nil, 400, nil)
	copyID := strings.TrimSpace(string(cli("snapshot", "restore", first.ID, "--yes", "--quiet")))
	require.NotEqual(t, id, copyID)
	require.NoError(t, h.captureOwnership())
	require.Equal(t, first.ID, h.inspect(t, copyID).ParentSnapshotID)
	h.api(t, "POST", path+"/start", nil, 200, nil)
	run(id, "echo second >/version")
	h.api(t, "POST", path+"/renew-expiration", map[string]int{"timeout": 2}, 200, nil)
	second := wait("ttl", first.ID)
	require.Greater(t, second.SourceGeneration, first.SourceGeneration)
	h.api(t, "GET", "/v1/snapshots/"+first.ID, nil, 404, nil)
	run(copyID, `test "$(cat /version)" = first`)
	var tree models.SnapshotTree
	require.NoError(t, json.Unmarshal(cli("snapshot", "tree", "--json"), &tree))
	require.Len(t, tree.Nodes, 2)
	var report models.PruneReport
	require.NoError(t, json.Unmarshal(cli("snapshot", "prune", "--dry-run", "--json"), &report))
	require.True(t, report.DryRun)
	require.Equal(t, second.Size, report.UsedBytes)
	require.Empty(t, report.Candidates)
	cli("snapshot", "prune", "--yes")
	h.remove(t, copyID)
	h.api(t, "DELETE", "/v1/snapshots/"+second.ID, nil, 204, nil)
	detail = h.inspect(t, id)
	require.Empty(t, detail.LastSnapshotID)
	require.Empty(t, detail.SnapshotStatus)
	h.remove(t, id)
	h.api(t, "DELETE", "/v1/snapshots/"+manual.ID, nil, 204, nil)
}
