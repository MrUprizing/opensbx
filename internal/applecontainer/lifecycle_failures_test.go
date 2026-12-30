package applecontainer

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCanceledLifecycleRequestsNeverReachRuntime(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t))
	row := fixtureOwner()
	require.NoError(t, repo.CreateOwnership(row))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, call := range []func(context.Context, string) error{c.Stop, c.Remove} {
		require.ErrorIs(t, call(ctx, fixtureID), context.Canceled)
	}
	require.ErrorIs(t, c.AdoptCreation(ctx, row), context.Canceled)
	require.ErrorIs(t, c.HandleWarm(ctx, fixtureID, runtimeio.WarmAction{}), context.Canceled)
	require.ErrorIs(t, c.RenewExpiration(ctx, fixtureID, 60), context.Canceled)
	_, err := c.Start(ctx, fixtureID)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Restart(ctx, fixtureID)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Create(ctx, appleCreateRequest("node:24"))
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Inspect(ctx, fixtureID)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.List(ctx)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.GetNetwork(ctx, fixtureID)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.ExportRootFS(ctx, fixtureID, io.Discard)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.ExecCommand(ctx, fixtureID, runtimeio.ExecCommandRequest{Command: "true"})
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.KillCommand(ctx, fixtureID, "cmd", 15)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Session(ctx, fixtureID, sandbox.ProcessRequest{Command: "true"}, sandbox.Session{})
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, repo.RequireIdle("container", fixtureID))
}

func TestForeignRuntimeRejectedBeforeNativeCalls(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t))
	row := fixtureOwner()
	row.RuntimeKind, row.Isolation = "docker", "default"
	require.NoError(t, repo.CreateOwnership(row))
	ctx := t.Context()
	for _, call := range []func(context.Context, string) error{c.Stop, c.Remove, c.Pause, c.Resume} {
		require.ErrorIs(t, call(ctx, fixtureID), sandbox.ErrNotFound)
	}
	require.ErrorIs(t, c.RenewExpiration(ctx, fixtureID, 60), sandbox.ErrNotFound)
	_, err := c.GetNetwork(ctx, fixtureID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.ExportRootFS(ctx, fixtureID, io.Discard)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.Stats(ctx, fixtureID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.ReadFile(ctx, fixtureID, "/tmp/file")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, _, err = c.ListCommands(ctx, fixtureID, sandbox.CommandPage{Limit: 50})
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.ExecCommand(ctx, fixtureID, runtimeio.ExecCommandRequest{Command: "true"})
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	c.Shutdown(ctx)
	stored, err := repo.FindByID(row.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
}

func TestRenewStoppedSandboxDoesNotScheduleExpiration(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t, inventoryStep(listJSON(fixtureID, "stopped", "[]"))))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	require.ErrorIs(t, c.RenewExpiration(t.Context(), fixtureID, 60), sandbox.ErrNotRunning)
	require.Nil(t, c.getTimerEntry(fixtureID))
}

func TestPendingStartBlocksOtherMutations(t *testing.T) {
	list := inventoryStep(listJSON(fixtureID, "stopped", "[]"))
	c, repo, _ := lifecycleFixture(t, expectCLI(t, list, list, list, inventoryStep(listJSON(fixtureID, "running", "[]"))))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	op, err := repo.BeginOperation("container", fixtureID, "start", timePointer(c.now().Add(time.Hour)))
	require.NoError(t, err)
	ctx := t.Context()
	require.ErrorContains(t, c.Stop(ctx, fixtureID), "pending start")
	require.ErrorContains(t, c.Remove(ctx, fixtureID), "pending start")
	require.ErrorContains(t, c.RenewExpiration(ctx, fixtureID, 60), "pending start")
	_, err = c.Start(ctx, fixtureID)
	require.ErrorContains(t, err, "pending start")
	_, err = c.Restart(ctx, fixtureID)
	require.ErrorContains(t, err, "pending start")
	// Native start may have succeeded even though its confirmation is pending.
	require.ErrorContains(t, c.RenewExpiration(ctx, fixtureID, 60), "pending start")
	pending, err := repo.Pending("container", fixtureID)
	require.NoError(t, err)
	require.Equal(t, op, pending)
	require.Nil(t, c.getTimerEntry(fixtureID))
}

func TestStartAndRestartRequireOwnershipAndReadableInventoryBeforeIntent(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t, inventoryStep("null"), inventoryStep("[]")))
	_, err := c.Start(t.Context(), fixtureID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	_, err = c.Restart(t.Context(), fixtureID)
	require.ErrorContains(t, err, "invalid container list")
	_, err = c.Start(t.Context(), fixtureID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.NoError(t, repo.RequireIdle("container", fixtureID))
	require.Nil(t, c.getTimerEntry(fixtureID))
}

func TestLifecyclePersistenceFailureRetainsIntentForReconciliation(t *testing.T) {
	running := inventoryStep(listJSON(fixtureID, "running", "[]"))
	stopped := inventoryStep(listJSON(fixtureID, "stopped", "[]"))
	missing := inventoryStep("[]")
	for _, tc := range []struct {
		name, kind string
		steps      []cliStep
	}{
		{"missing", "stop", []cliStep{missing, missing}},
		{"already stopped", "stop", []cliStep{stopped, stopped}},
		{"stopped by request", "stop", []cliStep{running, {argv: "stop " + fixtureID}, stopped}},
		{"started", "start", []cliStep{stopped, {argv: "start " + fixtureID}, running, running}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Fail retirement after the state update, then retry without repeating native effects.
			c, repo, db := lifecycleFixture(t, expectCLI(t, append(tc.steps, tc.steps[len(tc.steps)-1])...))
			row := fixtureOwner()
			row.ExpiresAt = timePointer(c.now().Add(time.Hour))
			require.NoError(t, repo.CreateOwnership(row))
			c.scheduleDeadline(fixtureID, *row.ExpiresAt, time.Hour)
			require.NoError(t, db.Exec(`CREATE TRIGGER block_retire BEFORE DELETE ON operations
				BEGIN SELECT RAISE(ABORT, 'retirement failed'); END`).Error)
			var err error
			if tc.kind == "start" {
				_, err = c.Start(t.Context(), fixtureID)
			} else {
				err = c.Stop(t.Context(), fixtureID)
			}
			require.ErrorContains(t, err, "retirement failed")
			require.ErrorContains(t, c.reconcileResource(t.Context(), fixtureID), "retirement failed")
			stored, err := repo.FindByID(row.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, row.ExpiresAt, stored.ExpiresAt)
			op, err := repo.Pending("container", fixtureID)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.Equal(t, tc.kind, op.Kind)
			require.NoError(t, db.Exec(`DROP TRIGGER block_retire`).Error)
			require.NoError(t, c.recovery.Run(t.Context(), op.ID))
			require.NoError(t, repo.RequireIdle("container", fixtureID))
			stored, err = repo.FindByID(row.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, op.Deadline, stored.ExpiresAt)
			if op.Deadline == nil {
				require.Nil(t, c.getTimerEntry(fixtureID))
			} else {
				require.Equal(t, *op.Deadline, expirationDeadline(c.getTimerEntry(fixtureID)))
			}
		})
	}
}

func TestStopMissingGuestClearsStaleDeadline(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t, inventoryStep("[]")))
	row := fixtureOwner()
	row.ExpiresAt = timePointer(c.now().Add(time.Hour))
	require.NoError(t, repo.CreateOwnership(row))
	c.scheduleDeadline(fixtureID, *row.ExpiresAt, time.Hour)
	require.ErrorIs(t, c.Stop(t.Context(), fixtureID), sandbox.ErrNotFound)
	require.Nil(t, c.getTimerEntry(fixtureID))
	require.NoError(t, repo.RequireIdle("container", fixtureID))
	stored, err := repo.FindByID(row.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Nil(t, stored.ExpiresAt)
}

func TestAmbiguousLifecycleFailuresKeepPendingWork(t *testing.T) {
	for _, tc := range []struct {
		kind, message string
		steps         []cliStep
	}{
		{"stop", "list failed", []cliStep{{argv: "list --all --format json", err: errors.New("offline")}}},
		{"restart", "stop failed", []cliStep{inventoryStep(listJSON(fixtureID, "running", "[]")), {argv: "stop " + fixtureID, err: errors.New("offline")}}},
		{"start", "published port", []cliStep{inventoryStep(listJSON(fixtureID, "stopped", "[]")), {argv: "start " + fixtureID}, inventoryStep(listJSON(fixtureID, "running", "[{}]"))}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			c, repo, _ := lifecycleFixture(t, expectCLI(t, tc.steps...))
			require.NoError(t, repo.CreateOwnership(fixtureOwner()))
			var err error
			switch tc.kind {
			case "stop":
				err = c.Stop(t.Context(), fixtureID)
			case "restart":
				_, err = c.Restart(t.Context(), fixtureID)
			case "start":
				_, err = c.Start(t.Context(), fixtureID)
			}
			require.ErrorContains(t, err, tc.message)
			op, err := repo.Pending("container", fixtureID)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.Equal(t, tc.kind, op.Kind)
		})
	}
}

func TestStartAndRestartRequireConfirmedRunningConfiguration(t *testing.T) {
	running := listJSON(fixtureID, "running", "[]")
	for _, kind := range []string{"start", "restart"} {
		for name, after := range map[string]string{
			"missing":   "[]",
			"stopped":   listJSON(fixtureID, "stopped", "[]"),
			"stopping":  listJSON(fixtureID, "stopping", "[]"),
			"unknown":   listJSON(fixtureID, "unknown", "[]"),
			"ownership": strings.Replace(running, ownerLabel, "other", 1),
			"image":     strings.Replace(running, "node:24", "node:25", 1),
			"memory":    strings.Replace(running, "1073741824", "536870912", 1),
			"CPU":       strings.Replace(running, `"CPUs":1`, `"CPUs":2`, 1),
			"ports":     listJSON(fixtureID, "running", `[{"HostPort":43210,"ContainerPort":80,"Proto":"tcp"}]`),
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				steps := []cliStep{inventoryStep(listJSON(fixtureID, "stopped", "[]"))}
				if kind == "restart" {
					steps = []cliStep{inventoryStep(running), {argv: "stop " + fixtureID}}
				}
				steps = append(steps, cliStep{argv: "start " + fixtureID}, inventoryStep(after))
				c, repo, _ := lifecycleFixture(t, expectCLI(t, steps...))
				row := fixtureOwner()
				row.NativeImage = "node:24"
				require.NoError(t, repo.CreateOwnership(row))
				call := c.Start
				if kind == "restart" {
					call = c.Restart
				}
				result, err := call(t.Context(), fixtureID)
				require.Error(t, err)
				require.Zero(t, result)
				op, err := repo.Pending("container", fixtureID)
				require.NoError(t, err)
				require.NotNil(t, op)
				require.Equal(t, kind, op.Kind)
				stored, err := repo.FindByID(row.ID)
				require.NoError(t, err)
				require.NotNil(t, stored)
				require.Nil(t, stored.ExpiresAt)
				require.Empty(t, stored.Ports)
			})
		}
	}
}

func TestStartRejectsImageMismatchBeforeMutation(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t, inventoryStep(listJSON(fixtureID, "stopped", "[]"))))
	row := fixtureOwner()
	row.NativeImage = "node:25"
	require.NoError(t, repo.CreateOwnership(row))
	_, err := c.Start(t.Context(), fixtureID)
	require.ErrorContains(t, err, "image identity mismatch")
	require.NoError(t, repo.RequireIdle("container", fixtureID))
}

func TestExpiryRetriesOwnershipReadFailureWithoutStopping(t *testing.T) {
	c, repo, db := lifecycleFixture(t, expectCLI(t))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	// Simulate a read failure between the pending-operation check and TTL lookup.
	checked := false
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:ttl-read", func(tx *gorm.DB) {
		if tx.Statement.Table == "operations" {
			checked = true
		} else if checked && tx.Statement.Table == "sandboxes" {
			tx.AddError(errors.New("read failed"))
		}
	}))
	c.scheduleDeadline(fixtureID, c.now(), time.Hour)
	old := c.getTimerEntry(fixtureID)
	c.expireLocked(t.Context(), fixtureID, old)
	current := c.getTimerEntry(fixtureID)
	require.True(t, checked)
	require.NotSame(t, old, current)
	require.Equal(t, old.at, expirationDeadline(current))
}

func TestShutdownSkipsUnresolvedWorkAndDeletesEphemeralGuest(t *testing.T) {
	c, repo, _ := lifecycleFixture(t, expectCLI(t, inventoryStep(listJSON(fixtureID, "running", "[]")),
		cliStep{argv: "delete --force " + fixtureID}))
	row, _ := warmFixture(c.now())
	require.NoError(t, repo.CreateOwnership(row))
	const other = "opensbx-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	op := database.Operation{CreatedAt: c.now().UnixMilli(), ID: "container:" + other, PublicID: other, PublicName: other, NativeID: other, RuntimeKind: "container", Token: other, Kind: "create"}
	require.NoError(t, repo.BeginCreate(op))
	require.NoError(t, repo.CommitCreation(op, appleOwner(other)))
	c.Shutdown(t.Context())
	stored, err := repo.FindByID(row.ID)
	require.NoError(t, err)
	require.Nil(t, stored)
	pending, err := repo.Pending("container", other)
	require.NoError(t, err)
	require.Equal(t, &op, pending)
}

func TestShutdownCanResumeAfterDrainTimeoutAndRepositoryFailure(t *testing.T) {
	c, _, db := lifecycleFixture(t, expectCLI(t))
	c.scheduleDeadline(fixtureID, c.now().Add(time.Hour), time.Hour)
	unlock, err := c.lifecycle.Lock(t.Context(), fixtureID)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.Shutdown(ctx)
	unlock()
	require.True(t, c.lifecycle.Closing())
	require.NotNil(t, c.getTimerEntry(fixtureID))
	require.NoError(t, db.Migrator().DropTable(&database.Sandbox{}))
	c.Shutdown(t.Context())
	require.Nil(t, c.getTimerEntry(fixtureID))
	require.ErrorContains(t, c.Stop(t.Context(), fixtureID), "shutting down")
}
