//go:build e2e

package e2e_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/models"

	"github.com/stretchr/testify/require"
)

func (h *harness) prewarming(t *testing.T) {
	cli := func(args ...string) string {
		t.Helper()
		out, stderr, err := h.commandCLI(t, nil, args...)
		require.NoError(t, err, "%v: %s", args, stderr)
		return strings.TrimSpace(string(out))
	}
	idle := func(count int) []database.Sandbox {
		t.Helper()
		eventually(t, 30*time.Second, "replenish single-use reserve", func() (bool, string) {
			var targets []models.WarmStatus
			b := h.api(t, "GET", "/v1/warm", nil, 200, &targets)
			return len(targets) == 1 && targets[0].Ready == count, string(b)
		})
		db, closeDB, err := h.database()
		require.NoError(t, err)
		defer closeDB()
		var rows []database.Sandbox
		require.NoError(t, db.Where("warm = ?", true).Find(&rows).Error)
		require.Len(t, rows, count)
		require.NoError(t, h.captureOwnership())
		return rows
	}
	status, _, err := h.request("GET", "/v1/warm", nil, "", nil)
	require.NoError(t, err)
	require.Equal(t, 401, status)
	h.api(t, "DELETE", "/v1/warm", map[string]any{}, 400, nil)
	var target models.WarmStatus
	require.NoError(t, json.Unmarshal([]byte(cli("warm", importedImage, "--count", "2", "--json")), &target))
	require.Equal(t, "manual", target.Mode)
	ready := idle(2)
	elastic := false
	if h.runtime == "docker" {
		for _, limits := range []models.ResourceLimits{{CPUs: 1e-10}, {CPUs: 0.001}, {CPUs: 0.009}, {Memory: 1}, {Memory: 5}} {
			body := h.api(t, "POST", "/v1/sandboxes", map[string]any{"image": importedImage, "resources": limits}, 400, nil)
			require.Contains(t, string(body), "BAD_REQUEST")
		}
		require.ElementsMatch(t, ready, idle(2))
		var minimum models.CreateSandboxResponse
		h.api(t, "POST", "/v1/sandboxes", map[string]any{"image": importedImage, "resources": models.ResourceLimits{CPUs: 0.01, Memory: 128}}, 201, &minimum)
		require.NoError(t, h.captureOwnership())
		require.Equal(t, 0.01, h.inspect(t, minimum.ID).Resources.CPUs)
		// Read the actual quota through a direct session. At 1 ms per period
		// the tracked command's identity probe can exceed its five-second limit.
		require.Equal(t, "1000 100000", cli("exec", "-i", minimum.ID, "--", "sh", "-c", `if test -f /sys/fs/cgroup/cpu.max; then cat /sys/fs/cgroup/cpu.max; else cd /sys/fs/cgroup/cpu && echo "$(cat cpu.cfs_quota_us) $(cat cpu.cfs_period_us)"; fi`))
		h.remove(t, minimum.ID)
		info, err := h.native("info", "--format", `{{.DefaultRuntime}} {{.MemoryLimit}} {{.SwapLimit}} {{.CPUCfsQuota}} {{.CPUCfsPeriod}}`)
		require.NoError(t, err)
		config := strings.TrimSpace(string(info))
		elastic = config == "runc true true true true" || config == "io.containerd.runc.v2 true true true true"
		if elastic {
			size, err := h.native("inspect", "--format", `{{.HostConfig.NanoCPUs}} {{.HostConfig.Memory}}`, ready[0].NativeID)
			require.NoError(t, err)
			require.Equal(t, "250000000 268435456", strings.TrimSpace(string(size)))
		}
	}
	for _, row := range ready {
		require.True(t, row.Ephemeral)
		require.NotContains(t, cli("ls", "--json"), row.ID)
		h.api(t, "GET", "/v1/sandboxes/"+row.ID, nil, 404, nil)
		h.api(t, "DELETE", "/v1/sandboxes/"+row.ID, nil, 404, nil)
	}
	// Creation overrides bypass the reserve, leaving both slots untouched.
	require.Equal(t, "custom", cli("run", importedImage, "-e", "MODE=custom", "--", "printenv", "MODE"))
	require.ElementsMatch(t, ready, idle(2))
	before := time.Now()
	claimed := h.createWithTimeout(t, nil, 120)
	require.Contains(t, []string{ready[0].ID, ready[1].ID}, claimed.ID)
	detail := h.inspect(t, claimed.ID)
	require.EqualValues(t, 1024, detail.Resources.Memory)
	require.EqualValues(t, 1, detail.Resources.CPUs)
	require.NotNil(t, detail.ExpiresAt)
	require.WithinRange(t, *detail.ExpiresAt, before.Add(120*time.Second), time.Now().Add(120*time.Second))
	h.remove(t, claimed.ID)
	other := ready[0]
	if other.ID == claimed.ID {
		other = ready[1]
	}
	require.Equal(t, "ok", cli("run", importedImage, "--", "echo", "ok"))
	states, err := h.inventory()
	require.NoError(t, err)
	require.NotContains(t, states, other.NativeID, "run must destroy the original idle instance")
	idle(2)
	cli("warm", "rm", importedImage)
	require.NoError(t, h.emptyDB())

	// A manual selective reserve stays private across policy misses and
	// the matching claim must wake its relay with the new deadline.
	cli("warm", importedImage, "--network", "allowlist", "--allow-domain", "Packages.Example.")
	reserve := idle(1)[0]
	require.Equal(t, "allowlist", reserve.Security.Network)
	require.Equal(t, "packages.example", reserve.Security.Egress.AllowDomains)
	require.Equal(t, "ok", cli("run", importedImage, "--network", "allowlist", "--allow-domain", "other.example", "--", "echo", "ok"))
	require.Equal(t, reserve.ID, idle(1)[0].ID)
	before = time.Now()
	id := cli("create", importedImage, "--network", "allowlist", "--allow-domain", "packages.example", "--ttl", "120s", "--quiet")
	require.Equal(t, reserve.ID, id)
	detail = h.inspect(t, id)
	require.WithinRange(t, *detail.ExpiresAt, before.Add(120*time.Second), time.Now().Add(120*time.Second))
	require.Equal(t, "403", cli("exec", id, "--", "node", "-e", `
const req = require("node:http").request({hostname:"127.0.0.1",port:18080,method:"CONNECT",path:"other.example:443"});
req.on("connect", (res,socket)=>{console.log(res.statusCode);socket.destroy()});
req.setTimeout(5000,()=>process.exit(2));
req.end();`))
	h.remove(t, id)
	require.NotEqual(t, reserve.ID, idle(1)[0].ID)
	cli("warm", "rm", importedImage)
	require.NoError(t, h.emptyDB())

	require.NoError(t, h.stop())
	h.start(t, "--prewarm")
	// Under real host pressure an automatic target is intentionally empty.
	// Confirm its presence before explicitly promoting it for the native checks.
	automatic := func() database.Sandbox {
		t.Helper()
		var targets []models.WarmStatus
		h.api(t, "GET", "/v1/warm", nil, 200, &targets)
		require.Len(t, targets, 1)
		require.Equal(t, "auto", targets[0].Mode)
		if targets[0].Paused {
			require.Zero(t, targets[0].Ready)
			require.Contains(t, cli("warm", "ls"), "memory pressure")
			cli("warm", importedImage)
		}
		return idle(1)[0]
	}
	limits := &models.ResourceLimits{CPUs: 1, Memory: 1024}
	if elastic || h.runtime == "container" || h.runtime == "firecracker" {
		limits.CPUs, limits.Memory = 2, 768
	}
	require.Equal(t, "ok", cli("run", importedImage, "--cpus", fmt.Sprint(limits.CPUs), "--memory", fmt.Sprintf("%dMiB", limits.Memory), "--", "echo", "ok"))
	previous := automatic()
	require.Contains(t, cli("warm", "history", "ls"), importedImage)
	require.NoError(t, h.crash())
	h.start(t, "--prewarm")
	restored := automatic()
	require.NotEqual(t, previous.NativeID, restored.NativeID)
	states, err = h.inventory()
	require.NoError(t, err)
	require.NotContains(t, states, previous.NativeID)
	var sized models.CreateSandboxResponse
	h.api(t, "POST", "/v1/sandboxes/ensure", models.EnsureSandboxRequest{
		SandboxOptions: models.SandboxOptions{Image: importedImage, Resources: limits},
		Name:           "warm-app", Tags: map[string]string{"source": "reserve"},
	}, 201, &sized)
	require.Equal(t, restored.ID, sized.ID)
	detail = h.inspect(t, sized.ID)
	require.Equal(t, "warm-app", detail.Name)
	require.Equal(t, "reserve", detail.Tags["source"])
	require.Equal(t, limits.Memory, detail.Resources.Memory)
	require.Equal(t, limits.CPUs, detail.Resources.CPUs)
	h.remove(t, sized.ID)
	idle(1)
	cli("warm", "history", "off")
	require.NoError(t, h.stop())
	require.NoError(t, h.emptyDB())
	h.start(t, "--prewarm")
	require.JSONEq(t, "[]", cli("warm", "ls", "--json"))
	cli("warm", "history", "clear")
	require.Equal(t, "ok", cli("run", importedImage, "--", "echo", "ok"))
	automatic()
	require.JSONEq(t, `{"enabled":false,"images":[]}`, cli("warm", "history", "ls", "--json"))
	cli("warm", "history", "on")
	cli("warm", "rm", "--all")
	require.NoError(t, h.stop())
	h.start(t)
}
