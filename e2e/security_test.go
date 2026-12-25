//go:build e2e

package e2e_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

// Use a reserved name and local addresses. No external service is required to
// verify isolation, destination refusals or recovery of the relay.
func (h *harness) egressAllowlist(t *testing.T) {
	var caps models.CapabilitiesResponse
	h.api(t, "GET", "/v1/capabilities", nil, 200, &caps)
	require.True(t, caps.Security.NetworkAllowlist)
	out, stderr, err := h.commandCLI(t, nil, "create", importedImage, "--network", "allowlist", "--allow-domain", "Packages.Example.", "--allow-domain", "packages.example", "--allow-cidr", "0.0.0.0/0", "--quiet")
	require.NoError(t, err, "%s", stderr)
	id := strings.TrimSpace(string(out))
	require.NoError(t, h.captureOwnership())
	require.Contains(t, h.owned, id)
	path := "/v1/sandboxes/" + id
	verify := func() {
		t.Helper()
		d := h.inspect(t, id)
		require.Empty(t, d.URL)
		require.Equal(t, []string{"packages.example"}, d.Security.AllowDomains)
		require.True(t, d.Security.BlockPrivateNetworks)
		out, stderr, err := h.commandCLI(t, nil, "exec", id, "--", "node", "-e", `
const assert = require("node:assert/strict");
const http = require("node:http");
const ips = Object.values(require("node:os").networkInterfaces()).flat();
assert(ips.length && ips.every(ip => ip.internal));
const proxy = new URL(process.env.HTTPS_PROXY);
for (const name of ["other.example", "127.0.0.1", "169.254.169.254", "192.168.1.1", "[::1]"]) {
  const req = http.request({hostname: proxy.hostname, port: proxy.port, method:"CONNECT", path:name+":443"});
  req.on("connect", (res, socket) => {assert.equal(res.statusCode, 403);socket.destroy();});
  req.setTimeout(5000, () => process.exit(2));
  req.end();
}`)
		require.NoError(t, err, "%s %s", out, stderr)
	}
	verify()
	h.api(t, "POST", path+"/restart", nil, 200, nil)
	verify()
	require.NoError(t, h.crash())
	h.start(t)
	verify()
	h.api(t, "DELETE", path, nil, 204, nil)
}

func (h *harness) isolationPolicy(t *testing.T) {
	restricted := h.runtime == "docker" || h.runtime == "firecracker"
	h.api(t, "POST", "/v1/sandboxes", map[string]any{
		"image": importedImage, "security": map[string]string{"network": "none"}, "ports": []string{"8080"},
	}, 400, nil)
	args := []string{"create", importedImage, "--quiet"}
	if restricted {
		if h.runtime == "docker" {
			h.checkWritableQuota(t)
		} else {
			body := h.api(t, "POST", "/v1/sandboxes", map[string]any{
				"image": importedImage, "resources": map[string]int{"storage_mib": 32},
			}, 400, nil)
			require.Contains(t, string(body), "writable-layer quota")
		}
		args = append(args, "--profile", "restricted")
	} else {
		h.api(t, "POST", "/v1/sandboxes", map[string]any{
			"image": importedImage, "security": map[string]string{"profile": "restricted"},
		}, 400, nil)
		args = append(args, "--network", "none", "--drop-all-capabilities", "--read-only")
	}
	out, stderr, err := h.commandCLI(t, nil, args...)
	require.NoError(t, err, "constrained create: %s", stderr)
	id := strings.TrimSpace(string(out))
	require.NoError(t, h.captureOwnership())
	require.Contains(t, h.owned, id)
	path := "/v1/sandboxes/" + id
	detail := h.inspect(t, id)
	require.Empty(t, detail.URL)
	require.NotNil(t, detail.Security)
	require.Equal(t, "none", detail.Security.Network)
	require.True(t, detail.Security.ReadOnly && detail.Security.DropAllCapabilities)
	// Verify the guest's actual kernel state, including subsequent execs,
	// without depending on an external network or consuming the full quota.
	check := `set -eux
node -e 'const ips = Object.values(require("os").networkInterfaces()).flat(); if (!ips.length || ips.some(ip => !ip.internal)) process.exit(1)'
grep -Eq '^CapEff:[[:space:]]+0+$' /proc/self/status
grep -Eq '^CapBnd:[[:space:]]+0+$' /proc/self/status
grep -Eq '^[^ ]+ / [^ ]+ ro(,| )' /proc/mounts
grep -Eq ' /tmp tmpfs .*size=65536k' /proc/mounts
echo ok >/tmp/writable
`
	if restricted {
		require.Equal(t, "restricted", detail.Security.Profile)
		require.True(t, detail.Security.NoNewPrivileges)
		require.Equal(t, int64(64), detail.Security.TmpMiB)
		require.NotNil(t, detail.Resources.PIDs)
		require.Equal(t, int64(128), *detail.Resources.PIDs)
		check += `grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status
test "$(cat /sys/fs/cgroup/pids.max 2>/dev/null || cat /sys/fs/cgroup/pids/pids.max)" = 128
`
	}
	verify := func() {
		t.Helper()
		stdout, stderr, err := h.commandCLI(t, nil, "exec", id, "--", "/bin/sh", "-ec", check)
		require.NoError(t, err, "guest isolation check: %s %s", stdout, stderr)
	}
	verify()
	h.api(t, "POST", path+"/restart", nil, 200, nil)
	verify()
	if restricted {
		h.api(t, "POST", path+"/pause", nil, 200, nil)
		h.api(t, "POST", path+"/resume", nil, 200, nil)
		verify()
		require.NoError(t, h.stop())
		h.start(t, "--minimum-profile", "restricted")
		h.api(t, "POST", "/v1/sandboxes", map[string]any{
			"image": importedImage, "security": map[string]string{"profile": "compatible"},
		}, 400, nil)
		var inherited models.CreateSandboxResponse
		h.api(t, "POST", "/v1/sandboxes", map[string]any{"image": importedImage}, 201, &inherited)
		require.NoError(t, h.captureOwnership())
		require.Contains(t, h.owned, inherited.ID)
		require.Equal(t, detail.Security, h.inspect(t, inherited.ID).Security)
		h.api(t, "DELETE", "/v1/sandboxes/"+inherited.ID, nil, 204, nil)
		require.Equal(t, detail.Security, h.inspect(t, id).Security)
		h.api(t, "POST", path+"/start", nil, 200, nil)
		verify()
	}
	h.api(t, "DELETE", path, nil, 204, nil)
	if restricted {
		require.NoError(t, h.stop())
		h.start(t)
	}
}

func (h *harness) checkWritableQuota(t *testing.T) {
	t.Helper()
	request := map[string]any{"image": importedImage, "resources": map[string]int{"storage_mib": 32}}
	if os.Getenv("OPENSBX_E2E_XFS_QUOTA") != "1" {
		driver, err := h.native("info", "--format", "{{.Driver}}")
		require.NoError(t, err)
		if strings.TrimSpace(string(driver)) != "overlay2" {
			body := h.api(t, "POST", "/v1/sandboxes", request, 400, nil)
			require.Contains(t, string(body), "writable-layer quota")
		}
		return
	}
	var created models.CreateSandboxResponse
	h.api(t, "POST", "/v1/sandboxes", request, 201, &created)
	require.NoError(t, h.captureOwnership())
	require.Contains(t, h.owned, created.ID)
	detail := h.inspect(t, created.ID)
	require.NotNil(t, detail.Resources.StorageMiB)
	require.Equal(t, int64(32), *detail.Resources.StorageMiB)
	// A small write must succeed; a bounded write past the layer limit must fail.
	_, stderr, err := h.commandCLI(t, nil, "exec", created.ID, "--", "/bin/sh", "-ec",
		`echo ok >/tmp/check; if msg=$(dd if=/dev/zero of=/tmp/quota bs=1048576 count=40 2>&1); then exit 1; fi; echo "$msg" | grep -Ei 'quota exceeded|no space left'`)
	require.NoError(t, err, "%s", stderr)
	h.api(t, "DELETE", "/v1/sandboxes/"+created.ID, nil, 204, nil)
}
