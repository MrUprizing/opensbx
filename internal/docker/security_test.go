package docker

import (
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestDockerRejectsPolicyDriftBeforeResumeOrExec(t *testing.T) {
	c, fixture := newDockerFixture(t)
	const id = "container-1"
	require.NoError(t, c.repo.Save(database.Sandbox{ID: id, Name: id, Security: &sandbox.SecurityPolicy{PIDs: 128}}))
	fixture.paused = true
	require.ErrorIs(t, c.Resume(t.Context(), id), sandbox.ErrUnsupported)
	_, err := c.Inspect(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = c.ExecCommand(t.Context(), id, runtimeio.ExecCommandRequest{Command: "echo"})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.ErrorIs(t, c.WriteFile(t.Context(), id, "/tmp/test", "value"), sandbox.ErrUnsupported)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.NotContains(t, fixture.requests, "POST /containers/container-1/unpause")
	require.Empty(t, fixture.execCreates)
}

func TestUnconfirmedDockerPolicyRollsBackBeforeStart(t *testing.T) {
	c, fixture := newDockerFixture(t)
	// Fixture inspect intentionally returns an ordinary writable root.
	_, err := c.Create(t.Context(), runtimeio.CreateSandboxRequest{
		Image: "alpine:latest", Security: sandbox.SecurityPolicy{ReadOnly: true},
	})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.True(t, fixture.createHost.ReadonlyRootfs)
	require.NotContains(t, fixture.requests, "POST /containers/container-1/start")
	require.Contains(t, fixture.requests, "DELETE /containers/container-1")
}

func TestDockerInitDoesNotConsumeRequestedPIDBudget(t *testing.T) {
	c, fixture := newDockerFixture(t)
	_, err := c.Create(t.Context(), runtimeio.CreateSandboxRequest{
		Image: "alpine:latest", Security: sandbox.SecurityPolicy{PIDs: 1},
	})
	// The fixture doesn't confirm the limit, so the sandbox must not start.
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.Nil(t, fixture.createHost.Init)
	require.Equal(t, new(int64(1)), fixture.createHost.PidsLimit)
	require.NotContains(t, fixture.requests, "POST /containers/container-1/start")
}

func TestQuotaRequiresSupportedStorageAndConfirmedSize(t *testing.T) {
	info := system.Info{Driver: "overlay2", DriverStatus: [][2]string{{"Backing Filesystem", "extfs"}}}
	require.False(t, securityCapabilities(info).Storage)
	info.DriverStatus[0][1] = "xfs"
	require.True(t, securityCapabilities(info).Storage)
	info.Driver = "overlayfs"
	require.False(t, securityCapabilities(info).Storage)
	p := sandbox.SecurityPolicy{StorageMiB: 2048}
	cfg := &container.HostConfig{}
	applySecurity(cfg, p)
	require.Equal(t, "2147483648", cfg.StorageOpt["size"])
	inspected := container.InspectResponse{HostConfig: cfg, Config: &container.Config{}}
	require.NoError(t, verifySecurity(inspected, p))
	cfg.StorageOpt = nil
	require.ErrorIs(t, verifySecurity(inspected, p), sandbox.ErrUnsupported)
}

func TestConstrainedGuestRequiresEveryRequestedSetting(t *testing.T) {
	policy := sandbox.SecurityPolicy{Network: "none", ReadOnly: true, DropAllCapabilities: true, NoNewPrivileges: true, TmpMiB: 16}
	cfg := &container.HostConfig{}
	applySecurity(cfg, policy)
	require.Equal(t, "rw,nosuid,nodev,noexec,size=16m,mode=1777", cfg.Tmpfs["/tmp"])
	require.Equal(t, []string{"ALL"}, cfg.CapDrop)
	require.Equal(t, []string{"no-new-privileges=true"}, cfg.SecurityOpt)
	require.True(t, cfg.NetworkMode.IsNone())
	for _, tc := range []struct {
		name   string
		change func(*container.HostConfig)
	}{
		{"privileged", func(h *container.HostConfig) { h.Privileged = true }},
		{"published ports", func(h *container.HostConfig) { h.PublishAllPorts = true }},
		{"capabilities", func(h *container.HostConfig) { h.CapDrop = nil }},
		{"privilege escalation", func(h *container.HostConfig) { h.SecurityOpt = nil }},
		{"temporary storage", func(h *container.HostConfig) { h.Tmpfs = nil }},
		{"bind mount", func(h *container.HostConfig) { h.Binds = []string{"/data:/data"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := *cfg
			info := container.InspectResponse{Config: &container.Config{}, HostConfig: &host}
			require.NoError(t, verifySecurity(info, policy))
			tc.change(&host)
			require.ErrorIs(t, verifySecurity(info, policy), sandbox.ErrUnsupported)
		})
	}
}
