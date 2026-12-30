package firecracker

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"opensbx/internal/database"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestCanceledOperationsDoNotReachGuestOrMutateState(t *testing.T) {
	c, id := runningClient(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	p := sandbox.ProcessRequest{Command: "echo"}
	_, err := c.Create(ctx, testRequest())
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, c.AdoptCreation(ctx, database.Sandbox{NativeID: id}), context.Canceled)
	_, err = c.Restart(ctx, id)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, c.Stop(ctx, id), context.Canceled)
	require.ErrorIs(t, c.Remove(ctx, id), context.Canceled)
	require.ErrorIs(t, c.Pause(ctx, id), context.Canceled)
	require.ErrorIs(t, c.RenewExpiration(ctx, id, 100), context.Canceled)
	require.ErrorIs(t, c.HandleWarm(ctx, id, runtimeio.WarmAction{}), context.Canceled)
	require.ErrorIs(t, c.expire(ctx, id, time.Now()), context.Canceled)
	_, err = c.ExportRootFS(ctx, id, io.Discard)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Inspect(ctx, id)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.List(ctx)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Stats(ctx, id)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Session(ctx, id, p, sandbox.Session{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.ExecCommand(ctx, id, runtimeio.ExecCommandRequest(p))
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.KillCommand(ctx, id, "cmd", 1)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.GetCommand(ctx, id, "cmd")
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = c.ListCommands(ctx, id, sandbox.CommandPage{Limit: 50})
	require.ErrorIs(t, err, context.Canceled)
	g, peer := guestPipe(t, t.Context())
	_, err = c.registerCommand(ctx, g, id, p)
	require.ErrorIs(t, err, context.Canceled)
	_, err = gp.Read(peer)
	require.ErrorIs(t, err, io.EOF)
	rows, _, err := c.ListCommands(t.Context(), id, sandbox.CommandPage{Limit: 50})
	require.NoError(t, err)
	require.Empty(t, rows)
	d, err := c.Inspect(t.Context(), id)
	require.NoError(t, err)
	require.True(t, d.Running)
	require.NoError(t, c.repo.RequireIdle(kind, id))
}

func TestUnknownSandboxCannotAccessRuntime(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	id := randomID()
	_, err := c.Start(ctx, id)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, c.Pause(ctx, id), sandbox.ErrNotFound)
	require.ErrorIs(t, c.Stop(ctx, id), sandbox.ErrNotFound)
	require.ErrorIs(t, c.RenewExpiration(ctx, id, 0), sandbox.ErrInvalidInput)
	require.ErrorIs(t, c.RenewExpiration(ctx, id, 10), sandbox.ErrNotFound)
	_, err = c.Routing(ctx, id)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.ExportRootFS(ctx, id, io.Discard)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.WaitCommand(ctx, id, "cmd")
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	_, err = c.load(&database.Sandbox{RuntimeKind: "other", NativeID: id})
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestMetadataAndNativeIdentityGateAccess(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createTestSandbox(t, c, testRequest()).ID
	row, err := c.owned(id)
	require.NoError(t, err)
	m, err := c.load(row)
	require.NoError(t, err)
	check := func(want string) {
		t.Helper()
		_, err := c.guestSocket(ctx, id)
		require.ErrorContains(t, err, want)
		_, err = c.Inspect(ctx, id)
		require.ErrorContains(t, err, want)
		_, err = c.List(ctx)
		require.ErrorContains(t, err, want)
		_, err = c.Routing(ctx, id)
		require.ErrorContains(t, err, want)
		_, err = c.Restart(ctx, id)
		require.ErrorContains(t, err, want)
		_, err = c.ExportRootFS(ctx, id, io.Discard)
		require.ErrorContains(t, err, want)
		require.ErrorContains(t, c.Pause(ctx, id), want)
		require.Equal(t, 1, v.starts)
	}
	v.tokens[id] = randomID()
	check("foreign VMM")
	require.ErrorContains(t, c.Stop(ctx, id), "foreign VMM")
	v.tokens[id] = row.AttemptToken
	path := filepath.Join(c.path(id), "metadata.json")
	require.NoError(t, os.Remove(path))
	check("metadata.json")
	require.NoError(t, os.WriteFile(path, []byte("{"), 0600))
	_, err = c.load(row)
	require.ErrorContains(t, err, "unexpected end")
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0700))
	require.Error(t, c.save(m))
	require.NoError(t, os.Remove(path))
	require.NoError(t, c.save(m))
	require.NoError(t, c.Stop(ctx, id))
	require.NoError(t, os.Remove(c.disk(id)))
	limits, err := c.ExportRootFS(ctx, id, io.Discard)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Equal(t, sandbox.ResourceLimits{}.WithDefaults(), limits)
}

func TestMetadataSyncFailurePreservesPreviousBoot(t *testing.T) {
	c, id := runningClient(t)
	row, err := c.owned(id)
	require.NoError(t, err)
	m, err := c.load(row)
	require.NoError(t, err)
	previous := m.BootOperation
	m.BootOperation = "interrupted"
	// A private FIFO accepts the write but rejects fsync.
	tmp := filepath.Join(c.path(id), ".metadata")
	require.NoError(t, syscall.Mkfifo(tmp, 0600))
	defer os.Remove(tmp)
	reader, err := os.OpenFile(tmp, os.O_RDWR, 0)
	require.NoError(t, err)
	defer reader.Close()
	require.ErrorIs(t, c.save(m), syscall.EINVAL)
	saved, err := c.load(row)
	require.NoError(t, err)
	require.Equal(t, previous, saved.BootOperation)
}

func TestWarmOwnershipRevalidationAndDiscard(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	req := testRequest()
	req.PublicID = "reserve"
	req.Ports, req.Warm, req.Ephemeral = nil, true, true
	id := createTestSandbox(t, c, req).ID
	limits := sandbox.ResourceLimits{}.WithDefaults()
	action := runtimeio.WarmAction{ID: "reserve", Claim: true, TTL: time.Minute, Resources: limits,
		Image: sandbox.WarmImage{Root: req.ImageRoot, Manifest: "manifest", Policy: req.Security, Resources: limits}}
	token := v.tokens[id]
	v.tokens[id] = randomID()
	require.ErrorContains(t, c.HandleWarm(ctx, id, action), "foreign VMM")
	v.tokens[id] = token
	allow := blockWrites(t, v, "UPDATE OF warm ON sandboxes")
	require.ErrorContains(t, c.HandleWarm(ctx, id, action), "write blocked")
	allow()
	row, err := c.owned(id)
	require.NoError(t, err)
	require.True(t, row.Warm)
	require.NoError(t, os.Remove(filepath.Join(c.path(id), "metadata.json")))
	require.ErrorIs(t, c.HandleWarm(ctx, id, action), os.ErrNotExist)
	require.NoError(t, c.HandleWarm(ctx, id, runtimeio.WarmAction{ID: "reserve", Discard: true}))
	require.NoDirExists(t, c.path(id))
	require.Empty(t, v.tokens)
}

func TestStaleAndPendingExpiration(t *testing.T) {
	c, id := runningClient(t)
	ctx := t.Context()
	row, err := c.owned(id)
	require.NoError(t, err)
	c.clearTimer(id)
	require.NoError(t, c.expire(ctx, id, *row.ExpiresAt))
	require.Contains(t, c.timers, id)
	expired := time.Now().Add(-time.Minute)
	require.NoError(t, c.expire(ctx, id, expired))
	require.NoError(t, c.repo.SetDeadline(id, kind, &expired))
	_, err = c.guestSocket(ctx, id)
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	op, err := c.repo.BeginOperation(kind, id, "stop", nil)
	require.NoError(t, err)
	require.ErrorContains(t, c.expire(ctx, id, expired), "pending stop")
	require.ErrorContains(t, c.RenewExpiration(ctx, id, 60), "pending stop")
	require.ErrorContains(t, c.Pause(ctx, id), "pending stop")
	_, err = c.guestSocket(ctx, id)
	require.ErrorContains(t, err, "pending stop")
	_, err = c.Restart(ctx, id)
	require.ErrorContains(t, err, "pending stop")
	require.ErrorContains(t, c.Remove(ctx, id), "pending stop")
	require.NoError(t, c.reconcile(ctx, *op))
	require.NoError(t, c.expire(ctx, id, expired))
	d, err := c.Inspect(ctx, id)
	require.NoError(t, err)
	require.False(t, d.Running)
	require.Nil(t, d.ExpiresAt)
}

// Inject failures at the SQLite transaction boundary, after native effects.
func blockWrites(t *testing.T, v *testMachine, event string) func() {
	t.Helper()
	_, err := v.db.Exec(`CREATE TRIGGER reject_write BEFORE ` + event + ` BEGIN SELECT RAISE(ABORT,'write blocked'); END`)
	require.NoError(t, err)
	return func() {
		t.Helper()
		_, err := v.db.Exec("DROP TRIGGER reject_write")
		require.NoError(t, err)
	}
}

func TestListSurvivesPendingAndCompletedDelete(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	keep := createTestSandbox(t, c, testRequest()).ID
	id := createTestSandbox(t, c, testRequest()).ID
	// The adapter pins its inventory before asking Firecracker to enrich it.
	pinned, rows, err := c.repo.ListInventory(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	check := func(ctx context.Context) {
		t.Helper()
		items, err := c.List(ctx)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, keep, items[0].ID)
		require.Equal(t, "running", items[0].State)
	}

	allow := blockWrites(t, v, "DELETE ON operations")
	require.ErrorContains(t, c.Remove(ctx, id), "write blocked")
	require.NoDirExists(t, c.path(id))
	op, err := c.repo.Pending(kind, id)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, "delete", op.Kind)
	check(ctx)
	allow()
	require.NoError(t, c.recovery.Run(ctx, op.ID))
	_, err = c.owned(id)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	check(pinned)
}

func TestListDoesNotHideInvalidMetadataOrUnrelatedIntent(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createTestSandbox(t, c, testRequest()).ID
	row, err := c.owned(id)
	require.NoError(t, err)
	m, err := c.load(row)
	require.NoError(t, err)
	path := filepath.Join(c.path(id), "metadata.json")
	require.NoError(t, os.Remove(path))
	stop, err := c.repo.BeginOperation(kind, id, "stop", nil)
	require.NoError(t, err)
	_, err = c.List(ctx)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, c.repo.ClearOperation(*stop))

	_, err = c.repo.BeginOperation(kind, id, "delete", nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("{"), 0600))
	_, err = c.List(ctx)
	require.ErrorContains(t, err, "unexpected end")
	m.Request.Token = randomID()
	require.NoError(t, c.save(m))
	_, err = c.List(ctx)
	require.ErrorContains(t, err, "ownership or configuration mismatch")

	require.NoError(t, os.Remove(path))
	pinned, _, err := c.repo.ListInventory(ctx)
	require.NoError(t, err)
	// The intent matches the pinned row, but no longer matches the live owner.
	_, err = v.db.Exec("UPDATE sandboxes SET attempt_token = ? WHERE id = ?", randomID(), row.ID)
	require.NoError(t, err)
	_, err = c.List(pinned)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = c.List(ctx)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = v.db.Exec("UPDATE sandboxes SET attempt_token = ? WHERE id = ?", row.AttemptToken, row.ID)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(pinned)
	cancel()
	_, err = c.List(canceled)
	require.ErrorIs(t, err, context.Canceled)
}

func TestListSurvivesInterruptedCreationRollback(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	created, err := c.Create(ctx, testRequest())
	require.NoError(t, err)
	op, err := c.repo.Pending(kind, created.ID)
	require.NoError(t, err)
	require.NotNil(t, op)
	allow := blockWrites(t, v, "DELETE ON operations")
	require.ErrorContains(t, c.reconcile(ctx, *op), "write blocked")
	items, err := c.List(ctx)
	require.NoError(t, err)
	require.Empty(t, items)
	row, err := c.owned(created.ID)
	require.NoError(t, err)
	removed, err := c.removedFromInventory(ctx, row)
	require.NoError(t, err)
	require.True(t, removed)

	// Public inventory excludes unadopted creates even if the directory
	// reappears. Native recovery must still distinguish missing metadata
	// from a fully removed instance.
	require.NoError(t, os.Mkdir(c.path(created.ID), 0700))
	items, err = c.List(ctx)
	require.NoError(t, err)
	require.Empty(t, items)
	removed, err = c.removedFromInventory(ctx, row)
	require.NoError(t, err)
	require.False(t, removed)
	_, err = c.load(row)
	require.ErrorIs(t, err, os.ErrNotExist)
	allow()
	require.NoError(t, c.reconcile(ctx, *op))
}

func TestCreationFailuresReleaseOnlyTheirOwnAttempt(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	req := testRequest()
	req.PublicID = "fixed"
	instances := filepath.Join(c.dir, "instances")
	require.NoError(t, os.Remove(instances))
	_, err := c.Create(ctx, req)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.Mkdir(instances, 0700))
	v.startError = errors.New("launch failed")
	_, err = c.Create(ctx, req)
	require.ErrorIs(t, err, v.startError)
	v.startError = nil
	allow := blockWrites(t, v, "INSERT ON sandboxes")
	_, err = c.Create(ctx, req)
	require.ErrorContains(t, err, "write blocked")
	allow()
	dirs, err := os.ReadDir(instances)
	require.NoError(t, err)
	require.Empty(t, dirs)
	require.Empty(t, v.tokens)
	created := createTestSandbox(t, c, req)
	req.Name = "another-name"
	_, err = c.Create(ctx, req)
	require.ErrorContains(t, err, "already has ownership")
	require.Contains(t, v.tokens, created.ID)
	require.NoError(t, c.repo.RequireIdle(kind, created.ID))
}

type fixtureCache struct{ *Client }

func (fixtureCache) Materialize(context.Context, sandbox.Image) (string, error) {
	return "verified", nil
}

func TestProvisioningCompensationAndRollback(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	a := runtimeio.New(c, fixtureCache{c}, c.repo)
	image, err := a.Materialize(ctx, sandbox.Image{RootDigest: "root", ManifestDigest: "manifest"})
	require.NoError(t, err)
	opts := sandbox.RunOptions{ID: "private", Image: image, Resources: sandbox.ResourceLimits{}.WithDefaults(), Security: testRequest().Security}
	lease, err := a.Create(ctx, opts)
	require.NoError(t, err)
	ops, err := c.repo.Operations(kind)
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.ErrorContains(t, lease.Adopt(ctx, sandbox.Provenance{Root: "other"}), "identity mismatch")
	require.NoError(t, c.recovery.Run(ctx, ops[0].ID))
	require.Empty(t, v.tokens)
	require.NoDirExists(t, c.path(ops[0].NativeID))
	lease, err = a.Create(ctx, opts)
	require.NoError(t, err)
	require.NoError(t, lease.Rollback(ctx))
	require.Empty(t, v.tokens)
	ops, err = c.repo.Operations(kind)
	require.NoError(t, err)
	require.Empty(t, ops)
}

func TestRestartRollbackAtNativeBoundaries(t *testing.T) {
	for _, stage := range []string{"revoke", "remove", "open", "launch", "configure"} {
		t.Run(stage, func(t *testing.T) {
			c, v := testClient(t)
			ctx := t.Context()
			id := createTestSandbox(t, c, testRequest()).ID
			disk := c.disk(id)
			injected := errors.New("host error")
			switch stage {
			case "revoke":
				require.NoError(t, os.Link(disk, disk+".other"))
			case "remove":
				v.removeError = injected
			case "open":
				require.NoError(t, os.Remove(disk))
			case "launch":
				v.startError = injected
			case "configure":
				v.bootError = injected
			}
			_, err := c.Restart(ctx, id)
			switch stage {
			case "revoke":
				require.ErrorContains(t, err, "private Firecracker disk")
				require.Contains(t, v.tokens, id)
				require.NoError(t, os.Remove(disk+".other"))
			case "open":
				require.ErrorIs(t, err, os.ErrNotExist)
			default:
				require.ErrorIs(t, err, injected)
			}
			op, err := c.repo.Pending(kind, id)
			require.NoError(t, err)
			require.NotNil(t, op)
			v.removeError = nil
			require.NoError(t, c.recovery.Run(ctx, op.ID))
			require.NoError(t, c.repo.RequireIdle(kind, id))
			require.Empty(t, v.tokens)
			d, err := c.Inspect(ctx, id)
			require.NoError(t, err)
			require.False(t, d.Running)
			require.Nil(t, d.ExpiresAt)
		})
	}
}

func TestOperationCommitFailuresRetainRecovery(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createTestSandbox(t, c, testRequest()).ID
	allow := blockWrites(t, v, "DELETE ON operations")
	_, err := c.Restart(ctx, id)
	require.ErrorContains(t, err, "write blocked")
	op, err := c.repo.Pending(kind, id)
	require.NoError(t, err)
	require.NotNil(t, op)
	token := v.tokens[id]
	v.tokens[id] = randomID()
	require.True(t, runtimeio.IsDeferredRecovery(c.reconcile(ctx, *op)))
	v.tokens[id] = token
	require.ErrorContains(t, c.reconcile(ctx, *op), "write blocked")
	allow()
	require.NoError(t, c.recovery.Run(ctx, op.ID))
	require.Equal(t, 2, v.starts)
	d, err := c.Inspect(ctx, id)
	require.NoError(t, err)
	require.True(t, d.Running)
	require.True(t, d.ExpiresAt.Equal(*op.Deadline))
	allow = blockWrites(t, v, "DELETE ON operations")
	require.ErrorContains(t, c.Stop(ctx, id), "write blocked")
	require.Empty(t, v.tokens)
	allow()
	require.NoError(t, c.Recover(ctx))
	require.NoError(t, c.repo.RequireIdle(kind, id))
	allow = blockWrites(t, v, "DELETE ON operations")
	require.ErrorContains(t, c.Remove(ctx, id), "write blocked")
	require.NoDirExists(t, c.path(id))
	allow()
	require.NoError(t, c.Recover(ctx))
	_, err = c.owned(id)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestReconcileRequiresCurrentIntentAndValidMetadata(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	id := createTestSandbox(t, c, testRequest()).ID
	row, err := c.owned(id)
	require.NoError(t, err)
	m, err := c.load(row)
	require.NoError(t, err)
	v.states[id] = "paused"
	require.ErrorIs(t, c.finishBoot(ctx, m, nil), sandbox.ErrNotRunning)
	v.tokens[id] = randomID()
	require.ErrorContains(t, c.finishBoot(ctx, m, nil), "foreign VMM")
	v.tokens[id] = row.AttemptToken
	op, err := c.repo.BeginOperation(kind, id, "stop", nil)
	require.NoError(t, err)
	require.ErrorContains(t, c.reconcile(ctx, database.Operation{}), "intent identity")
	changed := *op
	changed.Token = randomID()
	require.ErrorContains(t, c.reconcile(ctx, changed), "changed")
	require.NoError(t, os.Remove(filepath.Join(c.path(id), "metadata.json")))
	require.ErrorIs(t, c.reconcile(ctx, *op), os.ErrNotExist)
	require.Contains(t, v.tokens, id)
	require.NoError(t, c.save(m))
	tmp := filepath.Join(c.path(id), ".metadata")
	require.NoError(t, os.Mkdir(tmp, 0700))
	require.ErrorIs(t, c.reconcile(ctx, *op), syscall.EISDIR)
	require.Empty(t, v.tokens)
	require.NoError(t, os.Remove(tmp))
	// The failed save follows durable running evidence. Retry from the
	// current intent, as the recovery queue does, not its stale copy.
	require.ErrorContains(t, c.reconcile(ctx, *op), "changed")
	op, err = c.repo.FindOperation(op.ID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.True(t, op.StopObserved)
	require.NoError(t, c.reconcile(ctx, *op))
	require.NoError(t, c.repo.RequireIdle(kind, id))
}

func TestDatabaseRejectsLegacyRowWithoutNativeBinding(t *testing.T) {
	c, v := testClient(t)
	id, token := randomID(), randomID()
	req := testRequest()
	err := c.repo.CreateOwnership(database.Sandbox{ID: id, AttemptToken: token, RuntimeKind: kind,
		Security: &req.Security, ImageRoot: req.ImageRoot, NativeImage: req.Image})
	require.ErrorContains(t, err, "native_id")
	v.tokens[id] = token
	_, err = c.repo.BeginOperation(kind, id, "stop", nil)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.ErrorIs(t, c.Stop(t.Context(), id), sandbox.ErrNotFound)
	require.Equal(t, token, v.tokens[id])
}

func TestShutdownDrainsPendingWorkAndKeepsOtherRuntimes(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	req := testRequest()
	require.NoError(t, c.repo.CreateOwnership(database.Sandbox{ID: "foreign", NativeID: randomID(), RuntimeKind: "docker",
		Isolation: "default", AttemptToken: randomID(), Security: &req.Security, ImageRoot: req.ImageRoot, NativeImage: req.Image}))
	persistent := createTestSandbox(t, c, testRequest())
	req.Ephemeral = true
	run := createTestSandbox(t, c, req)
	items, err := c.List(ctx)
	require.NoError(t, err)
	require.Len(t, items, 2)
	_, err = c.repo.BeginOperation(kind, persistent.ID, "stop", nil)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	unlock, err := c.lifecycle.Lock(ctx, persistent.ID)
	require.NoError(t, err)
	c.Shutdown(canceled)
	unlock()
	require.Len(t, v.tokens, 2)
	c.Shutdown(canceled)
	require.Len(t, v.tokens, 2)
	c.schedule(run.ID, time.Now(), 0)
	require.Empty(t, c.timers)
	c.Shutdown(ctx)
	require.Empty(t, v.tokens)
	require.NoDirExists(t, c.path(run.ID))
	require.FileExists(t, c.disk(persistent.ID))
	require.NoError(t, c.repo.RequireIdle(kind, persistent.ID))
	other, err := c.repo.PublicView().FindByID("foreign")
	require.NoError(t, err)
	require.NotNil(t, other)
}

func TestShutdownWithUnavailableHostAndStore(t *testing.T) {
	c, v := testClient(t)
	ctx := t.Context()
	created := createTestSandbox(t, c, testRequest())
	v.removeError = errors.New("host unavailable")
	c.Shutdown(ctx)
	op, err := c.repo.Pending(kind, created.ID)
	require.NoError(t, err)
	require.Equal(t, "stop", op.Kind)
	require.NoError(t, v.db.Close())
	_, err = c.owned(created.ID)
	require.ErrorContains(t, err, "closed")
	row := &database.Command{ID: "cmd"}
	require.ErrorContains(t, c.recordResult(row, &gp.Result{Code: 0, FinishedAt: 1}), "closed")
	require.Nil(t, row.ExitCode)
	c.Shutdown(ctx)
	require.Contains(t, v.tokens, created.ID)
}
