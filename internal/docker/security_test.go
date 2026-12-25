package docker

import (
	"net/http"
	"net/netip"
	"testing"
	"time"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	"github.com/stretchr/testify/require"
)

const offlineHostConfig = `{"Runtime":"runc","NetworkMode":"none","Memory":1073741824,"NanoCpus":1000000000}`

func TestAllowlistCreationFailureRollsBack(t *testing.T) {
	c, f := newDockerFixture(t)
	req := fixtureCreateRequest(t, "alpine:latest")
	req.Security.Network = "allowlist"
	req.Security.Egress.AllowDomains = "packages.example"
	req.Warm = true
	_, err := c.Create(t.Context(), req)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	req.Warm = false
	_, err = c.Create(t.Context(), req)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	c.startup.Security.NetworkAllowlist = true
	f.handlers["GET /containers/container-1/json"] = func(w http.ResponseWriter, _ *http.Request) {
		f.inspectWithHostConfig(w, offlineHostConfig)
	}
	f.fail["POST /containers/container-1/exec"] = 500
	_, err = c.Create(t.Context(), req)
	require.ErrorContains(t, err, "egress relay failed")
	op, err := c.repo.Pending("docker", f.containerID)
	require.NoError(t, err)
	require.Nil(t, op)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.True(t, f.createHost.NetworkMode.IsNone())
	require.Contains(t, f.requests, "DELETE /containers/container-1")
}

func TestAllowlistInterruptedStartStopsGuest(t *testing.T) {
	c, f := newDockerFixture(t)
	row := fixtureOwner("public", f.containerID, "demo")
	row.Security.Network = "allowlist"
	row.Security.Egress.AllowDomains = "packages.example"
	require.NoError(t, c.repo.CreateOwnership(row))
	end := time.Now().Add(time.Minute)
	op, err := c.repo.BeginOperation("docker", f.containerID, "start", &end)
	require.NoError(t, err)
	f.handlers["GET /containers/container-1/json"] = func(w http.ResponseWriter, _ *http.Request) {
		f.inspectWithHostConfig(w, offlineHostConfig)
	}
	require.NoError(t, c.reconcile(t.Context(), *op))
	owner, err := c.repo.FindByNativeID(f.containerID)
	require.NoError(t, err)
	require.Nil(t, owner.ExpiresAt)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Contains(t, f.requests, "POST /containers/container-1/stop")
}

func TestAllowlistResumeRequiresRelay(t *testing.T) {
	c, f := newDockerFixture(t)
	row := fixtureOwner("public", f.containerID, "demo")
	row.Security.Network = "allowlist"
	row.Security.Egress.AllowDomains = "packages.example"
	row.ExpiresAt = new(time.Now().Add(time.Minute))
	require.NoError(t, c.repo.CreateOwnership(row))
	f.handlers["GET /containers/container-1/json"] = dockerJSON(`{"Id":"container-1","Config":{"Labels":{"io.opensbx.attempt":"attempt-container-1"}},"State":{"Running":true,"Paused":true},"HostConfig":` + offlineHostConfig + `,"NetworkSettings":{"Ports":{}}}`)
	f.fail["POST /containers/container-1/exec"] = 500
	require.ErrorIs(t, c.Resume(t.Context(), f.containerID), sandbox.ErrUnsupported)
	require.False(t, c.EgressActive(f.containerID))
}

func TestAllowlistRequiresOfflineRunc(t *testing.T) {
	p := sandbox.SecurityPolicy{Network: "allowlist"}
	cfg := &container.HostConfig{Runtime: "runc"}
	applySecurity(cfg, p)
	info := container.InspectResponse{HostConfig: cfg}
	require.ErrorIs(t, verifySecurity(info, p), sandbox.ErrUnsupported)
	endpoints := map[string]*network.EndpointSettings{"none": {}}
	info.NetworkSettings = &container.NetworkSettings{Networks: endpoints}
	require.NoError(t, verifySecurity(info, p))
	endpoints["bridge"] = &network.EndpointSettings{}
	require.ErrorIs(t, verifySecurity(info, p), sandbox.ErrUnsupported)
	delete(endpoints, "bridge")
	endpoints["none"].IPv6Gateway = netip.MustParseAddr("fe80::1")
	require.ErrorIs(t, verifySecurity(info, p), sandbox.ErrUnsupported)
	endpoints["none"] = &network.EndpointSettings{}
	cfg.Runtime = "runsc"
	require.ErrorIs(t, verifySecurity(info, p), sandbox.ErrUnsupported)
}

func TestDockerRejectsPolicyDriftBeforeResumeOrExec(t *testing.T) {
	c, fixture := newDockerFixture(t)
	const id = "container-1"
	row := fixtureOwner("public", id, "demo")
	row.Security.PIDs = 128
	require.NoError(t, c.repo.CreateOwnership(row))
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
	req := fixtureCreateRequest(t, "alpine:latest")
	req.Security.ReadOnly = true
	_, err := c.Create(t.Context(), req)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	require.True(t, fixture.createHost.ReadonlyRootfs)
	require.NotContains(t, fixture.requests, "POST /containers/container-1/start")
	require.Contains(t, fixture.requests, "DELETE /containers/container-1")
}

func TestDockerInitDoesNotConsumeRequestedPIDBudget(t *testing.T) {
	c, fixture := newDockerFixture(t)
	req := fixtureCreateRequest(t, "alpine:latest")
	req.Security.PIDs = 1
	_, err := c.Create(t.Context(), req)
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
