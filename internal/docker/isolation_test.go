package docker

import (
	"net/http"
	"testing"
	"time"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
)

func TestDockerIsolationSelectionAndSnapshots(t *testing.T) {
	for _, tc := range []struct {
		requested, runtime string
		registered         bool
		want               string
		snapshots          bool
	}{
		{"default", "runc", false, "default", true},
		{"default", "runc", true, "default", true},
		{"default", "io.containerd.runc.v2", true, "default", true},
		{"default", "", false, "default", false},
		{"default", "custom", true, "default", false},
		{"default", "runsc", true, "gvisor", false},
		{"default", "runsc", false, "", false},
		{"gvisor", "runc", false, "", false},
		{"gvisor", "runc", true, "gvisor", false},
		{"gvisor", "io.containerd.runc.v2", true, "gvisor", false},
		{"unknown", "runc", true, "", false},
	} {
		t.Run(tc.requested+"/"+tc.runtime, func(t *testing.T) {
			c, f := newDockerFixture(t)
			f.defaultRuntime, f.runscRegistered = tc.runtime, tc.registered
			f.xfsQuota = true
			err := c.configureIsolation(t.Context(), tc.requested)
			if tc.want == "" {
				require.ErrorIs(t, err, sandbox.ErrUnsupported)
				return
			}
			require.NoError(t, err)
			caps, err := c.Capabilities(t.Context())
			require.NoError(t, err)
			require.Equal(t, tc.want, caps.Isolation)
			require.Equal(t, tc.snapshots, caps.Snapshots)
			require.Equal(t, sandbox.VolumeCapabilities{Enabled: tc.snapshots, Versions: tc.snapshots}, caps.Volumes)
			require.Equal(t, tc.want != "gvisor", caps.Security.Storage)
			created, err := c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
			require.NoError(t, err)
			row := adoptFixtureCreation(t, t.Context(), c, created.ID)
			require.Equal(t, "docker", row.RuntimeKind)
			require.Equal(t, tc.want, row.Isolation)
			require.Equal(t, "compatible", row.Security.Profile)
			f.mu.Lock()
			defer f.mu.Unlock()
			if tc.want == "gvisor" {
				require.Equal(t, "runsc", f.createHost.Runtime)
			} else {
				require.Empty(t, f.createHost.Runtime)
			}
		})
	}
}

func TestGVisorCreateRejectsUnconfirmedRuntimeBeforeAndAfterStart(t *testing.T) {
	require.ErrorIs(t, verifyIsolation(container.InspectResponse{}, "gvisor"), sandbox.ErrUnsupported)
	for _, tc := range []struct {
		name                   string
		runtimes               []string
		started, rollbackFails bool
	}{
		{"missing", []string{""}, false, false},
		{"wrong-before", []string{"runc"}, false, false},
		{"wrong-after", []string{"runsc", "runc"}, true, false},
		{"failed-rollback", []string{"runsc", "runc"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			c.startup.Isolation, f.inspectRuntimes = "gvisor", tc.runtimes
			if tc.rollbackFails {
				f.fail["DELETE /containers/container-1"] = http.StatusInternalServerError
			}
			_, err := c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
			require.ErrorIs(t, err, sandbox.ErrUnsupported)
			row, err := c.repo.FindByNativeID("container-1")
			require.NoError(t, err)
			if tc.rollbackFails {
				require.NotNil(t, row)
				require.Equal(t, "gvisor", row.Isolation)
			} else {
				require.Nil(t, row)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			require.Nil(t, f.createHost.Init)
			require.Equal(t, tc.started, containsString(f.requests, "POST /containers/container-1/start"))
			require.Contains(t, f.requests, "DELETE /containers/container-1")
		})
	}
}

func TestGVisorStartAndRestartVerifyCompatibleRuntime(t *testing.T) {
	const id = "container-1"
	for _, operation := range []string{"start", "restart"} {
		for _, phase := range []string{"before", "after"} {
			t.Run(operation+"/"+phase, func(t *testing.T) {
				c, f := newDockerFixture(t)
				c.startup.Isolation = "gvisor"
				row := fixtureOwner("public", id, "demo")
				row.Isolation = "gvisor"
				require.NoError(t, c.repo.CreateOwnership(row))
				f.running = operation == "restart"
				if operation == "start" {
					f.inspectRuntimes = append(f.inspectRuntimes, "runsc") // Current state check.
				}
				if phase == "after" {
					f.inspectRuntimes = append(f.inspectRuntimes, "runsc")
				}
				f.inspectRuntimes = append(f.inspectRuntimes, "runc")
				do := c.Start
				if operation == "restart" {
					do = c.Restart
				}
				_, err := do(t.Context(), id)
				require.ErrorIs(t, err, sandbox.ErrUnsupported)
				f.mu.Lock()
				defer f.mu.Unlock()
				require.Equal(t, phase == "after", containsString(f.requests, "POST /containers/"+id+"/"+operation))
				if phase == "after" {
					require.False(t, f.running)
				}
			})
		}
	}
}

func TestGVisorDriftBlocksGuestAccessDespiteCompatibleProfile(t *testing.T) {
	c, f := newDockerFixture(t)
	c.startup.Isolation, f.createHost.Runtime = "gvisor", "runc"
	const id = "container-1"
	row := fixtureOwner("public", id, "demo")
	row.Isolation = "gvisor"
	require.NoError(t, c.repo.CreateOwnership(row))
	_, err := c.ExecCommand(t.Context(), id, runtimeio.ExecCommandRequest{Command: "true"})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.ErrorIs(t, c.WriteFile(t.Context(), id, "/tmp/file", "x"), sandbox.ErrUnsupported)
	_, err = c.Routing(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Empty(t, f.execCreates)
}

func TestDockerRecoveryRejectsIncompatibleRowsBeforeNativeWork(t *testing.T) {
	for _, pair := range [][2]string{{"gvisor", ""}, {"gvisor", "default"}, {"default", "gvisor"}, {"default", "unknown"}} {
		t.Run(pair[0]+"/"+pair[1], func(t *testing.T) {
			c, f := newDockerFixture(t)
			c.startup.Isolation = pair[0]
			row := fixtureOwner("public", f.containerID, "demo")
			row.Isolation = pair[1]
			if row.Isolation == "" || row.Isolation == "unknown" {
				require.ErrorContains(t, c.repo.CreateOwnership(row), "chk_sandboxes_isolation")
				require.ErrorContains(t, c.checkIsolation(&row), "incompatible isolation")
			} else {
				require.NoError(t, c.repo.CreateOwnership(row))
				require.ErrorContains(t, c.Recover(t.Context()), "incompatible isolation")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			require.Empty(t, f.requests)
		})
	}
}

func TestGVisorRecoveryRefusesDriftAndStopsUnconfirmedRestart(t *testing.T) {
	for _, mode := range []string{"stopped", "running", "pending"} {
		t.Run(mode, func(t *testing.T) {
			c, f := newDockerFixture(t)
			c.startup.Isolation = "gvisor"
			f.running = mode != "stopped"
			f.createHost.Runtime = "runc"
			const id = "container-1"
			row := fixtureOwner("public", id, "demo")
			row.Isolation = "gvisor"
			require.NoError(t, c.repo.CreateOwnership(row))
			if mode == "pending" {
				deadline := time.Now().Add(time.Hour)
				_, err := c.repo.BeginOperation("docker", id, "restart", &deadline)
				require.NoError(t, err)
			}
			require.ErrorIs(t, c.Recover(t.Context()), sandbox.ErrUnsupported)
			f.mu.Lock()
			defer f.mu.Unlock()
			require.NotContains(t, f.requests, "POST /containers/container-1/restart")
			if mode == "pending" {
				require.False(t, f.running)
			}
		})
	}
}
