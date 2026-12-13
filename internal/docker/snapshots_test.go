package docker

import (
	"bytes"
	"io"
	"net/http"
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestSnapshotExportsStoppedRootFSWithLimits(t *testing.T) {
	c, f := newOwnedFixture(t)
	f.running = false
	f.createHost.Runtime = "runc"
	body := []byte("guest\x00filesystem")
	f.handlers["GET /containers/container-1/export"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-tar")
		_, _ = w.Write(body)
	}
	var out bytes.Buffer
	limits, err := c.ExportRootFS(t.Context(), f.containerID, &out)
	require.NoError(t, err)
	require.Equal(t, sandbox.ResourceLimits{MemoryMB: 1024, CPUs: 1}, limits)
	require.Equal(t, body, out.Bytes())
}

func TestSnapshotRejectsMissingContainerAndMountedStorage(t *testing.T) {
	for _, stage := range []string{"inspect", "mounts", "export"} {
		t.Run(stage, func(t *testing.T) {
			c, f := newOwnedFixture(t)
			f.running, f.createHost.Runtime = false, "runc"
			want := sandbox.ErrNotFound
			switch stage {
			case "inspect":
				f.fail["GET /containers/container-1/json"] = 404
			case "mounts":
				f.handlers["GET /containers/container-1/json"] = dockerJSON(`{"Id":"container-1","Config":{"Labels":{"io.opensbx.attempt":"attempt"},"Volumes":{"/data":{}}},"State":{"Status":"exited"},"HostConfig":{"Runtime":"runc"}}`)
				want = sandbox.ErrUnsupported
			case "export":
				f.fail["GET /containers/container-1/export"] = 404
			}
			_, err := c.ExportRootFS(t.Context(), f.containerID, io.Discard)
			require.ErrorIs(t, err, want)
			if stage != "export" {
				require.NotContains(t, f.requests, "GET /containers/container-1/export")
			}
		})
	}
}

func TestSnapshotRejectsUnconfirmedSourceBeforeExport(t *testing.T) {
	const id = "container-1"
	for _, tc := range []struct {
		name, token, runtime string
		want                 error
	}{
		{"label mismatch", "replacement", "runc", sandbox.ErrNotFound},
		{"running", "owner", "runc", sandbox.ErrSnapshotConflict},
		{"paused", "owner", "runc", sandbox.ErrSnapshotConflict},
		{"pending delete", "owner", "runc", sandbox.ErrSnapshotConflict},
		{"overlay", "owner", "runsc", sandbox.ErrUnsupported},
		{"policy drift", "owner", "runc", sandbox.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			f.running, f.paused = tc.name == "running", tc.name == "paused"
			f.createHost.Runtime = tc.runtime
			f.containerLabels = map[string]string{ownerLabel: tc.token}
			require.NoError(t, c.repo.CreateOwnership(database.Sandbox{
				ID: id, NativeID: id, AttemptToken: "owner", RuntimeKind: "docker",
				Security: &sandbox.SecurityPolicy{ReadOnly: tc.name == "policy drift"},
			}))
			if tc.name == "pending delete" {
				_, err := c.repo.BeginOperation("docker", id, "delete", nil)
				require.NoError(t, err)
			}
			_, err := c.ExportRootFS(t.Context(), id, io.Discard)
			require.ErrorIs(t, err, tc.want)
			f.mu.Lock()
			defer f.mu.Unlock()
			require.NotContains(t, f.requests, "GET /containers/"+id+"/export")
		})
	}
}
