package applecontainer

import (
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestStartupAndLiveRecoveryRejectInvalidIntentsBeforeInventory(t *testing.T) {
	for _, tc := range []struct {
		kind, native, token, message string
	}{
		{"stop", "invalid", fixtureID, "invalid recovery runtime or native identity"},
		{"create", fixtureID, "foreign", "recovery intent lacks exact ownership token"},
		{"delete", fixtureID, "foreign", "recovery intent lacks exact ownership token"},
		{"start", fixtureID, fixtureID, "start/restart intent lacks an absolute deadline"},
		{"restart", fixtureID, fixtureID, "start/restart intent lacks an absolute deadline"},
		{"unknown", fixtureID, fixtureID, `unknown pending operation "unknown"`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			c, repo, db := lifecycleFixture(t, expectCLI(t))
			// The stored owner agrees with the intent, but the intent itself is invalid.
			row := fixtureOwner()
			row.NativeID, row.AttemptToken = tc.native, tc.token
			require.NoError(t, repo.CreateOwnership(row))
			op := database.Operation{ID: "container:invalid", RuntimeKind: row.RuntimeKind, PublicID: row.ID,
				NativeID: tc.native, Token: tc.token, Kind: tc.kind}
			require.NoError(t, db.Create(&op).Error)
			require.EqualError(t, c.Recover(t.Context()), tc.message)
			require.EqualError(t, c.reconcile(t.Context(), op), tc.message)
			pending, err := repo.FindOperation(op.ID)
			require.NoError(t, err)
			require.Equal(t, &op, pending)
			require.Nil(t, c.getTimerEntry(tc.native))
		})
	}
}

func TestReconcileRejectsForeignOrSupersededIntentBeforeInventory(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t))
	row := fixtureOwner()
	require.NoError(t, repo.CreateOwnership(row))
	op, err := repo.BeginOperation("container", fixtureID, "stop", nil)
	require.NoError(t, err)
	foreign := *op
	foreign.RuntimeKind = "docker"
	require.EqualError(t, c.reconcile(t.Context(), foreign), "invalid recovery runtime or native identity")
	stale := *op
	stale.Kind = "delete"
	require.ErrorContains(t, c.reconcile(t.Context(), stale), "changed")
	pending, err := repo.Pending("container", fixtureID)
	require.NoError(t, err)
	require.Equal(t, op, pending)
}

func TestReconcileStartUsesObservedStateAndRetainsUnsettledIntent(t *testing.T) {
	const ports = `[{"ContainerPort":80,"HostPort":54321,"Proto":"tcp"}]`
	for _, tc := range []struct {
		name, inventory, failure string
		deferred                 bool
	}{
		{"missing", "[]", "", false},
		{"stopped", listJSON(fixtureID, "stopped", ports), "", false},
		{"stopping", listJSON(fixtureID, "stopping", "[]"), "not settled", true},
		{"malformed ports", listJSON(fixtureID, "running", "[{}]"), "published port", false},
		{"missing ports", listJSON(fixtureID, "running", "null"), "missing Apple published port", false},
		{"wrong image", listJSON(fixtureID, "running", "[]"), "image identity mismatch", false},
		{"invalid inventory", "{", "invalid container list", false},
		{"isolation drift", listJSON(fixtureID, "running", "[]"), "stop failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := fixtureOwner()
			steps := []cliStep{inventoryStep(tc.inventory)}
			if tc.name == "wrong image" {
				row.NativeImage = "node:25"
			}
			if tc.name == "isolation drift" {
				row.Security.ReadOnly = true
				steps = append(steps, cliStep{argv: "stop " + fixtureID, err: errors.New("unavailable")})
			}
			c, repo, _ := lifecycleFixture(t, expectCLI(t, steps...))
			row.Ports = database.JSONMap{"80/tcp": "55555"}
			row.ExpiresAt = timePointer(c.now().Add(time.Hour))
			require.NoError(t, repo.CreateOwnership(row))
			deadline := c.now().Add(10 * time.Minute)
			op, err := repo.BeginOperation("container", fixtureID, "restart", &deadline)
			require.NoError(t, err)
			c.scheduleDeadline(fixtureID, deadline, time.Hour)
			err = c.reconcileResource(t.Context(), fixtureID)
			require.Equal(t, tc.deferred, runtimeio.IsDeferredRecovery(err))
			stored, findErr := repo.FindByID(row.ID)
			require.NoError(t, findErr)
			require.NotNil(t, stored)
			pending, findErr := repo.Pending("container", fixtureID)
			require.NoError(t, findErr)
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				require.Equal(t, op, pending)
				require.Equal(t, row.Ports, stored.Ports)
				require.Equal(t, row.ExpiresAt, stored.ExpiresAt)
				require.Equal(t, deadline, expirationDeadline(c.getTimerEntry(fixtureID)))
				return
			}
			require.NoError(t, err)
			require.Nil(t, pending)
			require.Nil(t, stored.ExpiresAt)
			require.Nil(t, c.getTimerEntry(fixtureID))
			if tc.name == "stopped" {
				require.Equal(t, database.JSONMap{"80/tcp": "54321"}, stored.Ports)
			} else {
				require.Empty(t, stored.Ports)
			}
		})
	}
}

func TestReconcileRechecksOwnerAfterNativeInventory(t *testing.T) {
	for _, remove := range []bool{true, false} {
		row := fixtureOwner()
		r := expectCLI(t, inventoryStep(listJSON(fixtureID, "running", "[]")))
		c, repo, db := lifecycleFixture(t, r)
		require.NoError(t, repo.CreateOwnership(row))
		op, err := repo.BeginOperation("container", fixtureID, "start", timePointer(c.now().Add(time.Hour)))
		require.NoError(t, err)
		run := r.run
		r.run = func(args []string, in io.Reader, out, stderr io.Writer) error {
			if remove {
				require.NoError(t, repo.Delete(row.ID))
			} else {
				require.NoError(t, db.Exec(`UPDATE sandboxes SET ports = 'invalid'`).Error)
			}
			return run(args, in, out, stderr)
		}
		err = c.reconcile(t.Context(), *op)
		if remove {
			require.ErrorIs(t, err, sandbox.ErrNotFound)
		} else {
			require.ErrorContains(t, err, "invalid character")
		}
		pending, err := repo.FindOperation(op.ID)
		require.NoError(t, err)
		require.Equal(t, op, pending)
		require.Nil(t, c.getTimerEntry(fixtureID))
	}
}

func TestFailedCreationWaitsForExplicitRecovery(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t,
		inventoryStep(listJSON(fixtureID, "running", "[]")), cliStep{argv: "delete --force " + fixtureID}))
	row := fixtureOwner()
	op := database.Operation{ID: "container:" + fixtureID, Kind: "create", PublicID: row.ID, PublicName: row.Name,
		NativeID: fixtureID, Token: fixtureID, RuntimeKind: "container"}
	require.NoError(t, repo.BeginCreate(op))
	require.NoError(t, repo.CommitCreation(op, row))
	c.createAttempts.Store(fixtureID, op)
	require.True(t, runtimeio.IsDeferredRecovery(c.reconcileResource(t.Context(), fixtureID)))
	c.CreationFailed(fixtureID)
	require.NoError(t, c.recovery.Run(t.Context(), op.ID))
	_, tracked := c.createAttempts.Load(fixtureID)
	require.False(t, tracked)
	stored, err := repo.FindByID(row.ID)
	require.NoError(t, err)
	require.Nil(t, stored)
	pending, err := repo.FindOperation(op.ID)
	require.NoError(t, err)
	require.Nil(t, pending)
}

func TestExpirationReconcilesPendingWorkBeforeChoosingCleanup(t *testing.T) {
	list := inventoryStep(listJSON(fixtureID, "running", "[]"))
	failedStop := cliStep{argv: "stop " + fixtureID, err: errors.New("offline")}
	for _, tc := range []struct {
		name, pending string
		steps         []cliStep
	}{
		{"removed", "", nil},
		{"renewed", "", nil},
		{"ephemeral", "", []cliStep{list, {argv: "delete --force " + fixtureID}}},
		{"already stopped", "stop", []cliStep{inventoryStep(listJSON(fixtureID, "stopped", "[]"))}},
		{"stop failed", "", []cliStep{list, failedStop}},
		{"retry failed", "stop", []cliStep{list, failedStop}},
		{"delete failed", "delete", []cliStep{list, {argv: "delete --force " + fixtureID, err: errors.New("offline")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, repo, _ := lifecycleFixture(t, expectCLI(t, tc.steps...))
			deadline := c.now().Add(-time.Minute)
			row := fixtureOwner()
			row.ExpiresAt = &deadline
			row.Ephemeral = tc.name == "ephemeral"
			if tc.name == "renewed" {
				row.ExpiresAt = timePointer(c.now().Add(time.Hour))
			}
			if tc.name != "removed" {
				require.NoError(t, repo.CreateOwnership(row))
			}
			if tc.pending != "" {
				_, err := repo.BeginOperation("container", fixtureID, tc.pending, nil)
				require.NoError(t, err)
			}
			c.scheduleDeadline(fixtureID, deadline, time.Hour)
			old := c.getTimerEntry(fixtureID)
			c.expireLocked(t.Context(), fixtureID, old)
			current := c.getTimerEntry(fixtureID)
			require.NotSame(t, old, current)
			stored, err := repo.FindByID(row.ID)
			require.NoError(t, err)
			op, err := repo.Pending("container", fixtureID)
			require.NoError(t, err)
			switch tc.name {
			case "removed", "ephemeral":
				require.Nil(t, stored)
				require.Nil(t, current)
			case "already stopped":
				require.NotNil(t, stored)
				require.Nil(t, stored.ExpiresAt)
				require.Nil(t, current)
			case "renewed":
				require.Equal(t, *row.ExpiresAt, expirationDeadline(current))
			default:
				require.NotNil(t, stored)
				require.Equal(t, &deadline, stored.ExpiresAt)
				require.Equal(t, deadline, expirationDeadline(current))
				require.NotNil(t, op)
				want := "stop"
				if tc.pending == "delete" {
					want = "delete"
				}
				require.Equal(t, want, op.Kind)
				return
			}
			require.Nil(t, op)
		})
	}
}

func TestExpirationLockTimeoutRetainsDeadlineUntilShutdown(t *testing.T) {
	c, _ := testClient(t, expectCLI(t))
	synctest.Test(t, func(t *testing.T) {
		unlock, err := c.lifecycle.Lock(t.Context(), fixtureID)
		require.NoError(t, err)
		deadline := time.Now()
		c.scheduleDeadline(fixtureID, deadline, 0)
		time.Sleep(runtimeio.RecoveryAttemptBudget + time.Millisecond)
		unlock()
		require.Equal(t, deadline, expirationDeadline(c.getTimerEntry(fixtureID)))
		c.recovery.Stop()
		c.clearTimer(fixtureID)
	})
}
