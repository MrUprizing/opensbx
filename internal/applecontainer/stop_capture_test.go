package applecontainer

import (
	"errors"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestStopCaptureTriggers(t *testing.T) {
	running := inventoryStep(listJSON(fixtureID, "running", "[]"))
	stop := cliStep{argv: "stop " + fixtureID}
	for _, tc := range []struct {
		name, trigger string
		steps         []cliStep
	}{
		{"explicit", "stop", []cliStep{running, stop}},
		{"timer", "ttl", []cliStep{running, stop}},
		{"overdue at startup", "ttl", []cliStep{running, {argv: "stop --time 0 " + fixtureID}}},
		{"pending at shutdown", "stop", []cliStep{running, stop}},
		{"fresh shutdown", "", []cliStep{running, stop}},
		{"already stopped", "", []cliStep{inventoryStep(listJSON(fixtureID, "stopped", "[]"))}},
		{"unsettled", "", []cliStep{inventoryStep(listJSON(fixtureID, "stopping", "[]")), stop}},
		{"missing during stop", "", []cliStep{running, {argv: stop.argv, err: sandbox.ErrNotFound}}},
		{"restart", "", []cliStep{running, stop, {argv: "start " + fixtureID}, running}},
		{"failed start security check", "", []cliStep{running, stop}},
		{"ephemeral", "", []cliStep{running, {argv: "delete --force " + fixtureID}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, repo, _ := lifecycleFixture(t, expectCLI(t, tc.steps...))
			ctx := t.Context()
			row := fixtureOwner()
			row.SnapshotPolicy = sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: time.Hour}
			row.Security.ReadOnly = tc.name == "failed start security check"
			row.Ephemeral = tc.name == "ephemeral"
			row.ExpiresAt = timePointer(c.now().Add(-time.Minute))
			require.NoError(t, repo.CreateOwnership(row))
			c.scheduleDeadline(fixtureID, *row.ExpiresAt, time.Hour)
			switch tc.name {
			case "explicit", "unsettled":
				require.NoError(t, c.Stop(ctx, fixtureID))
				if tc.name == "explicit" {
					require.ErrorIs(t, c.Stop(ctx, fixtureID), sandbox.ErrSnapshotConflict)
					c.Shutdown(ctx)
				}
			case "timer", "ephemeral":
				c.expireLocked(ctx, fixtureID, c.getTimerEntry(fixtureID))
			case "overdue at startup":
				require.NoError(t, c.Recover(ctx))
			case "pending at shutdown", "fresh shutdown":
				if tc.name == "pending at shutdown" {
					_, err := repo.BeginStop("container", fixtureID, "stop")
					require.NoError(t, err)
				}
				c.Shutdown(ctx)
			case "already stopped":
				require.ErrorIs(t, c.Stop(ctx, fixtureID), sandbox.ErrAlreadyStopped)
			case "missing during stop":
				require.ErrorIs(t, c.Stop(ctx, fixtureID), sandbox.ErrNotFound)
			case "restart":
				_, err := c.Restart(ctx, fixtureID)
				require.NoError(t, err)
			case "failed start security check":
				_, err := repo.BeginOperation("container", fixtureID, "start", row.ExpiresAt)
				require.NoError(t, err)
				require.NoError(t, c.reconcileResource(ctx, fixtureID))
			}
			requireAppleCapture(t, repo, tc.trigger, row.Ephemeral)
		})
	}
}

func TestRestartRequiresDurableBootEvidence(t *testing.T) {
	c, repo, db := lifecycleFixture(t, expectCLI(t, inventoryStep(listJSON(fixtureID, "running", "[]"))))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	require.NoError(t, db.Exec(`CREATE TRIGGER reject BEFORE UPDATE OF previous_boot ON operations
		BEGIN SELECT RAISE(ABORT,'disk full'); END`).Error)
	_, err := c.Restart(t.Context(), fixtureID)
	require.ErrorContains(t, err, "disk full")
	op, err := repo.Pending("container", fixtureID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Empty(t, op.PreviousBoot)
}

func TestStopCapturePersistsEvidenceBeforeMutation(t *testing.T) {
	running := inventoryStep(listJSON(fixtureID, "running", "[]"))
	c, repo, db := lifecycleFixture(t, expectCLI(t, running, running, cliStep{argv: "stop --time 0 " + fixtureID}))
	row := fixtureOwner()
	row.SnapshotPolicy = sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: time.Hour}
	row.ExpiresAt = timePointer(c.now().Add(-time.Minute))
	require.NoError(t, repo.CreateOwnership(row))
	require.NoError(t, db.Exec(`CREATE TRIGGER block_observation BEFORE UPDATE OF stop_observed ON operations
		BEGIN SELECT RAISE(ABORT, 'observation failed'); END`).Error)
	require.ErrorContains(t, c.Stop(t.Context(), fixtureID), "observation failed")
	require.NoError(t, db.Exec("DROP TRIGGER block_observation").Error)
	require.NoError(t, c.Recover(t.Context()))
	requireAppleCapture(t, repo, "stop", false)
}

func TestStopCaptureRecoveryAfterLostResponse(t *testing.T) {
	for _, tc := range []struct{ name, inventory, trigger string }{
		{"stopped", listJSON(fixtureID, "stopped", "[]"), "stop"},
		{"missing", "[]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, repo, _ := lifecycleFixture(t, expectCLI(t,
				inventoryStep(listJSON(fixtureID, "running", "[]")),
				cliStep{argv: "stop " + fixtureID, err: errors.New("response lost")},
				inventoryStep(tc.inventory)))
			row := fixtureOwner()
			row.SnapshotPolicy = sandbox.SnapshotPolicy{OnStop: true, KeepLast: 3, Expiration: time.Hour}
			require.NoError(t, repo.CreateOwnership(row))
			require.Error(t, c.Stop(t.Context(), fixtureID))
			op, err := repo.Pending("container", fixtureID)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.True(t, op.StopObserved)
			require.NoError(t, c.recovery.Run(t.Context(), op.ID))
			requireAppleCapture(t, repo, tc.trigger, false)
		})
	}
}

func requireAppleCapture(t *testing.T, repo *database.Repository, trigger string, ephemeral bool) {
	t.Helper()
	op, err := repo.Pending("container", fixtureID)
	require.NoError(t, err)
	require.Nil(t, op)
	row, err := repo.FindByID(fixturePublicID)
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
	}
}
