package docker

import (
	"net/http"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestStopCaptureTriggers(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"explicit", "stop"},
		{"timer", "ttl"},
		{"overdue at startup", "ttl"},
		{"pending at shutdown", "stop"},
		{"fresh shutdown", ""},
		{"already stopped", ""},
		{"missing during stop", ""},
		{"restart", ""},
		{"failed start security check", ""},
		{"ephemeral", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			id := f.containerID
			ctx := t.Context()
			row := fixtureOwner("public", id, "demo")
			row.SnapshotPolicy = sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: time.Hour}
			row.Security.ReadOnly = tc.name == "failed start security check"
			row.Ephemeral = tc.name == "ephemeral"
			deadline := time.Now().Add(-time.Minute)
			row.ExpiresAt = &deadline
			require.NoError(t, c.repo.CreateOwnership(row))
			c.scheduleDeadline(id, deadline, time.Hour)
			switch tc.name {
			case "explicit":
				require.NoError(t, c.Stop(ctx, id))
				require.ErrorIs(t, c.Stop(ctx, id), sandbox.ErrSnapshotConflict)
			case "timer", "ephemeral":
				c.expireLocked(ctx, id, c.getTimerEntry(id))
			case "overdue at startup":
				require.NoError(t, c.Recover(ctx))
			case "pending at shutdown", "fresh shutdown":
				if tc.name == "pending at shutdown" {
					_, err := c.repo.BeginStop("docker", id, "stop")
					require.NoError(t, err)
				}
				c.Shutdown(ctx)
				require.Equal(t, []string{"GET /containers/container-1/json", "POST /containers/container-1/stop"}, f.requests)
			case "already stopped":
				f.running = false
				require.ErrorIs(t, c.Stop(ctx, id), sandbox.ErrAlreadyStopped)
			case "missing during stop":
				f.fail["POST /containers/container-1/stop"] = http.StatusNotFound
				require.ErrorIs(t, c.Stop(ctx, id), sandbox.ErrNotFound)
			case "restart":
				_, err := c.Restart(ctx, id)
				require.NoError(t, err)
			case "failed start security check":
				_, err := c.repo.BeginOperation("docker", id, "start", &deadline)
				require.NoError(t, err)
				require.NoError(t, c.reconcileResource(ctx, id))
				require.Contains(t, f.requests, "POST /containers/container-1/stop")
			}
			requireDockerCapture(t, c, id, tc.trigger, row.Ephemeral)
		})
	}
}

func TestStopCapturePersistsEvidenceBeforeMutation(t *testing.T) {
	c, f := newDockerFixture(t)
	id := f.containerID
	row := fixtureOwner("public", id, "demo")
	row.SnapshotPolicy = sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: time.Hour}
	deadline := time.Now().Add(-time.Minute)
	row.ExpiresAt = &deadline
	require.NoError(t, c.repo.CreateOwnership(row))
	require.NoError(t, f.db.Exec(`CREATE TRIGGER block_observation BEFORE UPDATE OF stop_observed ON operations
		BEGIN SELECT RAISE(ABORT, 'observation failed'); END`).Error)
	require.ErrorContains(t, c.Stop(t.Context(), id), "observation failed")
	require.Equal(t, []string{"GET /containers/container-1/json"}, f.requests)
	require.NoError(t, f.db.Exec("DROP TRIGGER block_observation").Error)
	require.NoError(t, c.Recover(t.Context()))
	requireDockerCapture(t, c, id, "stop", false)
}

func TestStopCaptureRecoveryAfterLostResponse(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"stopped", "stop"},
		{"missing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			id := f.containerID
			row := fixtureOwner("public", id, "demo")
			row.SnapshotPolicy = sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: time.Hour}
			require.NoError(t, c.repo.CreateOwnership(row))
			f.failAfterMutation = map[string]int{"POST /containers/container-1/stop": http.StatusInternalServerError}
			require.Error(t, c.Stop(t.Context(), id))
			op, err := c.repo.Pending("docker", id)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.True(t, op.StopObserved)
			if tc.name == "missing" {
				f.fail["GET /containers/container-1/json"] = http.StatusNotFound
			}
			require.NoError(t, c.recovery.Run(t.Context(), op.ID))
			requireDockerCapture(t, c, id, tc.trigger, false)
			require.Equal(t, []string{"GET /containers/container-1/json", "POST /containers/container-1/stop", "GET /containers/container-1/json"}, f.requests)
		})
	}
}

func requireDockerCapture(t *testing.T, c *Client, id, trigger string, ephemeral bool) {
	t.Helper()
	op, err := c.repo.Pending("docker", id)
	require.NoError(t, err)
	require.Nil(t, op)
	row, err := c.repo.FindByNativeID(id)
	require.NoError(t, err)
	if ephemeral {
		require.Nil(t, row)
		return
	}
	require.NotNil(t, row)
	require.Equal(t, trigger, row.SnapshotTrigger)
	if trigger == "" {
		require.Empty(t, row.SnapshotStatus)
	} else {
		require.Equal(t, "pending", row.SnapshotStatus)
		require.Nil(t, row.ExpiresAt)
		require.Nil(t, c.getTimerEntry(id))
	}
}
