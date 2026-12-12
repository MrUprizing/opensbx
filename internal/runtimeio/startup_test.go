package runtimeio

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
)

func TestStartupRegistersDeadlinesBeforeNativeWorkAndSkipsPendingOwners(t *testing.T) {
	_, _, _, repo := newAdapterFixture(t)
	now := time.Now().UTC()
	old, future := now.Add(-time.Minute), now.Add(time.Hour)
	for _, row := range []database.Sandbox{
		{ID: "busy", RuntimeKind: "docker", ExpiresAt: &old},
		{ID: "due", RuntimeKind: "docker", ExpiresAt: &old},
		{ID: "future", RuntimeKind: "docker", ExpiresAt: &future},
		{ID: "other", RuntimeKind: "container", ExpiresAt: &old},
		{ID: "legacy", ExpiresAt: &old},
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

func TestRecoveryReloadsIntentAfterWaitingForOwnership(t *testing.T) {
	_, _, _, repo := newAdapterFixture(t)
	var lifecycle Lifecycle
	var attempts sync.Map
	var queue RecoveryQueue
	defer queue.Stop()
	op := database.Operation{ID: "create", Token: "first", RuntimeKind: "docker", Kind: "create", NativeID: "native"}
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
	op := database.Operation{ID: "unbound", RuntimeKind: "docker", Kind: "create", Token: "owner"}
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
