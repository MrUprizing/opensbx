package runtimeio

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"
)

func TestStartupRollsBackInterruptedWorkspaceBeforePublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox.db")
	db := database.New(path)
	r := database.NewRepository(db)
	until := time.Now().Add(time.Minute)
	op := database.Operation{RuntimeKind: "fake", ID: "attempt", PublicID: "public", PublicName: "project",
		NativeID: "native", Token: "token", Kind: "create", Deadline: &until}
	require.NoError(t, r.BeginCreate(op))
	require.NoError(t, r.CommitCreation(op, database.Sandbox{
		ID: op.PublicID, RuntimeKind: op.RuntimeKind, Name: op.PublicName, NativeID: op.NativeID,
		AttemptToken: op.Token, Security: testsupport.CompatiblePolicy(), ExpiresAt: &until,
	}))
	pool, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())

	db = database.New(path)
	pool, err = db.DB()
	require.NoError(t, err)
	defer pool.Close()
	r = database.NewRepository(db)
	_, err = r.PublishedOwner(op.PublicID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	var pending database.Operation
	startup := StartupRecovery{
		Runtime: "fake", Now: time.Now,
		Validate: r.ValidateOperation,
		Retry:    func(o database.Operation) { pending = o },
		Schedule: func(id string, deadline time.Time, _ time.Duration) {
			require.Equal(t, op.NativeID, id)
			require.True(t, deadline.Equal(until))
		},
		Reconcile: func(ctx context.Context, o database.Operation) error {
			require.Equal(t, pending, o)
			require.Equal(t, op.Token, o.Token)
			return r.WithContext(ctx).DeleteOperation(o)
		},
	}
	require.NoError(t, startup.Run(t.Context(), &Lifecycle{}, r))
	require.Equal(t, op.ID, pending.ID)
	owner, err := r.NamedOwner("fake", "project")
	require.NoError(t, err)
	require.Nil(t, owner)
}

func TestWorkspaceSessionRequiresLiveMatchingCreation(t *testing.T) {
	a, _, _, r := newAdapterFixture(t)
	ctx := t.Context()
	now := time.Now()
	until := now.Add(time.Minute)
	op := database.Operation{RuntimeKind: "fake", ID: "attempt", PublicID: "public", PublicName: "project",
		NativeID: "native", Token: "token", Kind: "create", Deadline: &until}
	row := database.Sandbox{ID: op.PublicID, RuntimeKind: op.RuntimeKind, Name: op.PublicName,
		NativeID: op.NativeID, AttemptToken: op.Token, Security: testsupport.CompatiblePolicy(), ExpiresAt: &until}
	require.NoError(t, r.BeginCreate(op))
	var live sync.Map
	check := func(ctx context.Context) error {
		return RequireSession(ctx, r.NativeView(), "fake", "native", &live)
	}
	private := context.WithValue(ctx, workspaceKey{}, sandbox.SandboxID("public"))
	require.ErrorIs(t, check(private), sandbox.ErrConflict)
	live.Store("native", op)
	require.ErrorIs(t, check(private), sandbox.ErrConflict)
	require.NoError(t, r.CommitCreation(op, row))
	require.NoError(t, check(private))
	require.ErrorContains(t, check(ctx), "pending create")
	require.ErrorIs(t, check(context.WithValue(ctx, workspaceKey{}, sandbox.SandboxID("other"))), sandbox.ErrConflict)
	stale := op
	stale.Token = "other-token"
	live.Store("native", stale)
	require.Error(t, check(private))
	stale = op
	stale.Deadline = &now
	live.Store("native", stale)
	require.ErrorIs(t, check(private), context.DeadlineExceeded)
	later := until.Add(time.Minute)
	stale.Deadline = &later
	live.Store("native", stale)
	require.ErrorIs(t, check(private), sandbox.ErrConflict)
	live.Store("native", op)
	require.NoError(t, r.UpdateProvenance(row, true))
	require.Error(t, check(private))
	require.NoError(t, check(ctx))
	p := &provisioned{a: a, native: "native", public: "public"}
	require.ErrorIs(t, p.PrepareWorkspace(ctx, sandbox.Workspace{}), sandbox.ErrUnsupported)
}
