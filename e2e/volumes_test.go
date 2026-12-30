//go:build e2e

package e2e_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func (h *harness) testVolume(t *testing.T, name string) models.Volume {
	t.Helper()
	var caps models.CapabilitiesResponse
	h.api(t, "GET", "/v1/capabilities", nil, 200, &caps)
	require.True(t, caps.Availability.Volumes)
	require.True(t, caps.Availability.VolumeVersions)
	body := models.CreateVolumeRequest{Name: name, SizeMiB: new(int64(128))}
	if !caps.Availability.VolumeQuota {
		h.api(t, "POST", "/v1/volumes", body, 400, nil)
		body.SizeMiB = nil
	}
	var v models.Volume
	h.api(t, "POST", "/v1/volumes", body, 201, &v)
	t.Cleanup(func() { _, _, _ = h.request("DELETE", "/v1/volumes/"+v.ID, nil, h.key, nil) })
	require.Equal(t, name, v.Name)
	if body.SizeMiB != nil {
		require.EqualValues(t, 128, v.CapacityMiB)
		require.Equal(t, v.SizeMiB, v.CapacityMiB)
	} else {
		require.Zero(t, v.SizeMiB)
	}
	return v
}

func (h *harness) volumes(t *testing.T) {
	if h.runtime == "container" {
		var caps models.CapabilitiesResponse
		h.api(t, "GET", "/v1/capabilities", nil, 200, &caps)
		if strings.HasPrefix(caps.Version, "1.4.1/") {
			require.False(t, caps.Availability.Volumes)
			h.api(t, "POST", "/v1/volumes", models.CreateVolumeRequest{Name: "unsupported"}, 400, nil)
			return
		}
	}
	v := h.testVolume(t, "cache")
	base := "/v1/volumes/" + v.ID
	const sb = "/v1/sandboxes"
	cli := func(args ...string) string {
		t.Helper()
		out, stderr, err := h.commandCLI(t, nil, args...)
		require.NoError(t, err, "%v: %s %s", args, out, stderr)
		return strings.TrimSpace(string(out))
	}
	tracked := func(id string) {
		t.Helper()
		t.Cleanup(func() { _, _, _ = h.request("DELETE", sb+"/"+id, nil, h.key, nil) })
		require.NoError(t, h.captureOwnership())
		require.Contains(t, h.owned, id)
	}
	writer := cli("create", importedImage, "--network", "none", "--mount", "cache:/root/.npm", "-q")
	tracked(writer)
	write := models.Mount{Volume: "cache", Destination: "/root/.npm"}
	require.Equal(t, []models.Mount{write}, h.inspect(t, writer).Mounts)
	opts := models.SandboxOptions{Image: importedImage, Mounts: []models.Mount{write}}
	h.api(t, "POST", sb, opts, 409, nil)
	opts.Security = &models.SecurityOptions{ReadOnly: new(true)}
	h.api(t, "POST", sb, opts, 400, nil)
	cli("exec", writer, "--", "sh", "-ec", `printf original >/root/.npm/data`)
	if v.SizeMiB > 0 {
		cli("exec", writer, "--", "sh", "-ec", `if dd if=/dev/zero of=/root/.npm/full bs=1M count=140 2>/dev/null; then exit 1; fi; test -s /root/.npm/full; rm /root/.npm/full`)
	}
	h.api(t, "POST", base+"/versions", map[string]string{"name": "stable"}, 409, nil)
	h.api(t, "POST", sb+"/"+writer+"/renew-expiration", map[string]int{"timeout": 1}, 200, nil)
	eventually(t, 55*time.Second, "expiration stops the writer", func() (bool, string) {
		detail := h.inspect(t, writer)
		return !detail.Running && detail.ExpiresAt == nil, "waiting for durable stop"
	})
	require.NoError(t, h.crash())
	h.start(t)
	h.api(t, "DELETE", base, nil, 409, nil)
	opts.Security = nil
	h.api(t, "POST", sb, opts, 409, nil)
	cli("volume", "version", "create", "cache", "--name", "stable")
	t.Cleanup(func() { _, _, _ = h.request("DELETE", base+"/versions/stable", nil, h.key, nil) })
	h.api(t, "POST", sb+"/"+writer+"/start", nil, 200, nil)
	cli("exec", writer, "--", "sh", "-ec", `test "$(cat /root/.npm/data)" = original; printf changed >/root/.npm/data`)
	h.remove(t, writer)
	// Provide the mounts in reverse path order to check disk-to-target mapping.
	require.Equal(t, "changed:original", cli("run", importedImage, "--network", "none",
		"--mount", "cache:/work", "--mount", "cache@stable:/cache:ro", "--", "sh", "-ec",
		`printf '%s:%s' "$(cat /work/data)" "$(cat /cache/data)"`))
	var info models.Volume
	h.api(t, "GET", base, nil, 200, &info)
	require.Empty(t, info.Attachments)
	readers := make([]string, 2)
	for i := range readers {
		readers[i] = cli("create", importedImage, "--network", "none", "--mount", "cache@stable:/opt:ro", "-q")
		tracked(readers[i])
	}
	h.api(t, "DELETE", base+"/versions/stable", nil, 409, nil)
	for _, id := range readers {
		cli("exec", id, "--", "sh", "-ec", `test "$(cat /opt/data)" = original; if touch /opt/new; then exit 1; fi`)
		h.remove(t, id)
	}
	h.api(t, "DELETE", base, nil, 409, nil)
	cli("volume", "version", "rm", "cache", "stable")
	cli("volume", "rm", "cache")
	h.api(t, "GET", base, nil, 404, nil)
	if v.SizeMiB != 0 {
		id := cli("volume", "create", "optional", "-q")
		t.Cleanup(func() { _, _, _ = h.request("DELETE", "/v1/volumes/"+id, nil, h.key, nil) })
		var optional models.Volume
		h.api(t, "GET", "/v1/volumes/"+id, nil, 200, &optional)
		require.Zero(t, optional.SizeMiB)
		require.Positive(t, optional.CapacityMiB)
		cli("volume", "rm", id)
	}
}
