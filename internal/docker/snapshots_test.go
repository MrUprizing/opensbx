package docker

import (
	"io"
	"testing"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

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
