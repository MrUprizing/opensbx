package runtimeio

import (
	"context"
	"errors"
	"opensbx/internal/testsupport"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func runtimeRepository(t *testing.T) (*database.Repository, *gorm.DB) {
	t.Helper()
	db := database.New(":memory:")
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return database.NewRepository(db), db
}

func TestStartupConvertsInterruptedRunToVerifiedDelete(t *testing.T) {
	r, _ := runtimeRepository(t)
	future := time.Now().Add(time.Hour)
	row := database.Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "run", NativeID: "native", RuntimeKind: "docker", Ephemeral: true,
		AttemptToken: "token", ExpiresAt: &future}
	require.NoError(t, r.CreateOwnership(row))
	var registered database.Operation
	startup := StartupRecovery{
		Runtime: "docker",
		Validate: func(op database.Operation) error {
			require.Equal(t, "delete", op.Kind)
			require.Equal(t, row.AttemptToken, op.Token)
			require.Equal(t, row.NativeID, op.NativeID)
			return nil
		},
		Retry: func(op database.Operation) { registered = op },
		Reconcile: func(_ context.Context, op database.Operation) error {
			require.Equal(t, registered, op)
			return r.DeleteOperation(op)
		},
	}
	require.NoError(t, startup.Run(t.Context(), &Lifecycle{}, r))
	require.NotEmpty(t, registered.ID)
	require.False(t, NeedsRetry(r, registered.ID))
	got, err := r.FindByID(row.ID)
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestStartupRejectsIncompleteOrChangedOwnershipBeforeRetry(t *testing.T) {
	r, _ := runtimeRepository(t)
	var lifecycle Lifecycle
	startup := StartupRecovery{Runtime: "docker"}
	run := func() error { return startup.Run(t.Context(), &lifecycle, r) }
	row := database.Sandbox{AttemptToken: "native", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native", RuntimeKind: "docker", Ephemeral: true}
	row.AttemptToken = ""
	require.Error(t, r.CreateOwnership(row))
	row.AttemptToken = "original"
	require.NoError(t, r.Save(row))
	op, err := r.BeginOperation("docker", "native", "delete", nil)
	require.NoError(t, err)
	row.AttemptToken = "replacement"
	require.NoError(t, r.Save(row))
	require.ErrorContains(t, run(), "ownership changed")
	row.Ephemeral = false
	require.NoError(t, r.Save(row))
	require.ErrorContains(t, run(), "ownership changed")
	row.AttemptToken = op.Token
	require.NoError(t, r.Save(row))
	invalid := errors.New("native labels changed")
	startup.Validate = func(database.Operation) error { return invalid }
	require.ErrorIs(t, run(), invalid)
	require.True(t, NeedsRetry(r, op.ID))
	drained, err := lifecycle.Shutdown(t.Context())
	require.NoError(t, err)
	drained()
	require.ErrorIs(t, run(), errClosing)
}

func TestStartupStopsOnFailedInventoryOrDeadlineRecheck(t *testing.T) {
	for _, table := range []string{"sandboxes", "operations"} {
		for _, phase := range []string{"inventory", "recheck"} {
			t.Run(phase+"/"+table, func(t *testing.T) {
				r, db := runtimeRepository(t)
				past := time.Now().Add(-time.Minute)
				require.NoError(t, r.CreateOwnership(database.Sandbox{NativeID: "due", AttemptToken: "due", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "due", RuntimeKind: "docker", ExpiresAt: &past}))
				drop := func() { require.NoError(t, db.Migrator().DropTable(table)) }
				if phase == "inventory" {
					drop()
				}
				startup := StartupRecovery{
					Runtime: "docker", Now: time.Now,
					Schedule: func(string, time.Time, time.Duration) { drop() },
					Stop: func(context.Context, string) error {
						t.Error("stopped a sandbox without rechecking its deadline and pending work")
						return nil
					},
				}
				require.ErrorContains(t, startup.Run(t.Context(), &Lifecycle{}, r), "no such table")
			})
		}
	}
}

func TestStartupRechecksRenewedDeadlineAndClassifiesStopFailures(t *testing.T) {
	r, _ := runtimeRepository(t)
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	for _, id := range []string{"renewed", "overdue"} {
		require.NoError(t, r.CreateOwnership(database.Sandbox{NativeID: id, AttemptToken: id, Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: id, RuntimeKind: "docker", ExpiresAt: &past}))
	}
	_, err := r.BeginOperation("docker", "renewed", "restart", &future)
	require.NoError(t, err)
	fatal := errors.New("invalid native owner")
	for _, stopErr := range []error{DeferRecovery(context.DeadlineExceeded), sandbox.ErrAlreadyStopped, sandbox.ErrNotFound, fatal} {
		var stopped []string
		startup := StartupRecovery{
			Runtime: "docker", Now: time.Now,
			Validate: func(database.Operation) error { return nil },
			Retry:    func(database.Operation) {},
			Schedule: func(string, time.Time, time.Duration) {},
			Reconcile: func(_ context.Context, op database.Operation) error {
				return r.CompleteOperation(op, nil, op.Deadline)
			},
			Stop: func(_ context.Context, id string) error {
				stopped = append(stopped, id)
				return stopErr
			},
		}
		err := startup.Run(t.Context(), &Lifecycle{}, r)
		if stopErr == fatal {
			require.ErrorIs(t, err, fatal)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, []string{"overdue"}, stopped)
	}
	require.NoError(t, r.RequireIdle("docker", "renewed"))
}

func TestStartupWarmupTimeoutLeavesAllWorkRegistered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _ := runtimeRepository(t)
		past := time.Now().Add(-time.Minute)
		require.NoError(t, r.CreateOwnership(database.Sandbox{NativeID: "overdue", AttemptToken: "overdue", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "overdue", RuntimeKind: "docker", ExpiresAt: &past}))
		for _, id := range []string{"a", "b"} {
			require.NoError(t, r.BeginCreate(database.Operation{PublicID: "public-" + id, ID: id, Kind: "create", RuntimeKind: "docker", Token: id}))
		}
		var retries, timers, reconciled []string
		startup := StartupRecovery{
			Runtime: "docker", Now: time.Now,
			Validate: func(database.Operation) error { return nil },
			Retry:    func(op database.Operation) { retries = append(retries, op.ID) },
			Schedule: func(id string, _ time.Time, _ time.Duration) { timers = append(timers, id) },
			Reconcile: func(ctx context.Context, op database.Operation) error {
				require.Equal(t, []string{"a", "b"}, retries)
				require.Equal(t, []string{"overdue"}, timers)
				reconciled = append(reconciled, op.ID)
				<-ctx.Done()
				return ctx.Err()
			},
		}
		require.NoError(t, startup.Run(t.Context(), &Lifecycle{}, r))
		require.Equal(t, []string{"a"}, reconciled)
		for _, id := range retries {
			require.True(t, NeedsRetry(r, id))
		}
	})
}

func TestRecoverySkipsIntentAlreadyCompletedByLiveOperation(t *testing.T) {
	r, _ := runtimeRepository(t)
	var queue RecoveryQueue
	defer queue.Stop()
	op := database.Operation{PublicID: "public-" + "attempt", ID: "attempt", Kind: "create", RuntimeKind: "docker", Token: "token"}
	require.NoError(t, r.BeginCreate(op))
	queue.ScheduleOperation(op, &Lifecycle{}, r, func(context.Context, database.Operation) error {
		t.Error("replayed an already completed operation")
		return nil
	}, &sync.Map{})
	require.NoError(t, r.ClearOperation(op))
	require.NoError(t, queue.Run(t.Context(), op.ID))
	require.False(t, NeedsRetry(r, op.ID))
}

func TestStartupRegistersDeadlinesBeforeNativeWorkAndSkipsPendingOwners(t *testing.T) {
	_, _, _, repo := newAdapterFixture(t)
	now := time.Now().UTC()
	old, future := now.Add(-time.Minute), now.Add(time.Hour)
	for _, row := range []database.Sandbox{
		{NativeID: "busy", AttemptToken: "busy", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "busy", RuntimeKind: "docker", ExpiresAt: &old},
		{NativeID: "due", AttemptToken: "due", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "due", RuntimeKind: "docker", ExpiresAt: &old},
		{NativeID: "future", AttemptToken: "future", Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "future", RuntimeKind: "docker", ExpiresAt: &future},
		{NativeID: "other", AttemptToken: "other", Security: testsupport.CompatiblePolicy(), ID: "other", RuntimeKind: "container", ExpiresAt: &old},
	} {
		require.NoError(t, repo.CreateOwnership(row))
	}
	op, err := repo.BeginOperation("docker", "busy", "restart", &future)
	require.NoError(t, err)
	var lifecycle Lifecycle
	var registered, stopped []string
	delays := map[string]time.Duration{}
	startup := StartupRecovery{
		Runtime:  "docker",
		Now:      func() time.Time { return now },
		Validate: func(database.Operation) error { return nil },
		Retry:    func(op database.Operation) { registered = append(registered, op.ID) },
		Schedule: func(id string, _ time.Time, delay time.Duration) { delays[id] = delay },
		Reconcile: func(context.Context, database.Operation) error {
			require.Equal(t, []string{op.ID}, registered)
			require.Equal(t, map[string]time.Duration{"busy": RecoveryRetryDelay, "due": RecoveryRetryDelay, "future": time.Hour}, delays)
			return DeferRecovery(context.DeadlineExceeded)
		},
		Stop: func(_ context.Context, id string) error {
			stopped = append(stopped, id)
			return nil
		},
	}
	require.NoError(t, startup.Run(t.Context(), &lifecycle, repo))
	require.Equal(t, []string{"due"}, stopped)
	require.True(t, NeedsRetry(repo, op.ID))

	ownership := errors.New("foreign label")
	startup.Reconcile = func(context.Context, database.Operation) error { return ownership }
	require.ErrorIs(t, startup.Run(t.Context(), &lifecycle, repo), ownership)
	require.Equal(t, []string{"due"}, stopped)
}

func TestUnavailableDiagnosticsPreserveRecoveryFailure(t *testing.T) {
	repo, db := runtimeRepository(t)
	op := database.Operation{ID: "create", Kind: "create", PublicID: "app", RuntimeKind: "docker", Token: "first"}
	require.NoError(t, repo.BeginCreate(op))
	require.NoError(t, db.Exec(`CREATE TRIGGER reject BEFORE UPDATE OF retry_count ON operations
		BEGIN SELECT RAISE(ABORT,'disk full'); END`).Error)
	var queue RecoveryQueue
	defer queue.Stop()
	offline := errors.New("offline")
	queue.ScheduleOperation(op, &Lifecycle{}, repo, func(context.Context, database.Operation) error { return offline }, &sync.Map{})
	require.ErrorIs(t, queue.Run(t.Context(), op.ID), offline)
	require.NoError(t, repo.ValidateOperation(op))
}

func TestRecoveryReloadsIntentAfterWaitingForOwnership(t *testing.T) {
	_, _, _, repo := newAdapterFixture(t)
	var lifecycle Lifecycle
	var attempts sync.Map
	var queue RecoveryQueue
	defer queue.Stop()
	op := database.Operation{PublicID: "public-" + "create", ID: "create", Token: "first", RuntimeKind: "docker", Kind: "create", NativeID: "native"}
	require.NoError(t, repo.BeginCreate(op))
	unlock, err := lifecycle.Lock(t.Context(), op.NativeID)
	require.NoError(t, err)
	queue.ScheduleOperation(op, &lifecycle, repo, func(context.Context, database.Operation) error {
		t.Error("recovery touched a replacement owner")
		return nil
	}, &attempts)
	done := make(chan error, 1)
	go func() { done <- queue.Run(t.Context(), op.ID) }()
	require.Eventually(t, func() bool { return lifecycle.keys.References(op.NativeID) == 2 }, time.Second, time.Millisecond)
	require.NoError(t, repo.ClearOperation(op))
	replacement := op
	replacement.Token = "replacement"
	require.NoError(t, repo.BeginCreate(replacement))
	unlock()
	require.ErrorContains(t, <-done, "identity changed")
	require.True(t, NeedsRetry(repo, op.ID))
}

func TestRecoveryDiscoversLostCreateOnlyAfterDrainingLiveCreations(t *testing.T) {
	_, _, _, repo := newAdapterFixture(t)
	var lifecycle Lifecycle
	var attempts sync.Map
	var queue RecoveryQueue
	defer queue.Stop()
	op := database.Operation{PublicID: "public-" + "unbound", ID: "unbound", RuntimeKind: "docker", Kind: "create", Token: "owner"}
	require.NoError(t, repo.BeginCreate(op))
	queue.ScheduleOperation(op, &lifecycle, repo, func(_ context.Context, current database.Operation) error {
		return repo.ClearOperation(current)
	}, &attempts)
	leave, err := lifecycle.BeginCreate(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, queue.Run(ctx, op.ID), context.DeadlineExceeded)
	require.True(t, NeedsRetry(repo, op.ID))
	leave()
	require.NoError(t, queue.Run(t.Context(), op.ID))
	require.False(t, NeedsRetry(repo, op.ID))
}
