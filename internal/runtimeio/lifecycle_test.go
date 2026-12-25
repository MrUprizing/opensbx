package runtimeio

import (
	"context"
	"opensbx/internal/testsupport"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/database"

	"github.com/stretchr/testify/require"
)

func TestShutdownRejectsCreationAlreadyWaitingAtGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lifecycle
		release, err := l.Exclusive(t.Context())
		require.NoError(t, err)
		waiter := make(chan error, 1)
		go func() {
			leave, err := l.BeginCreate(t.Context())
			if leave != nil {
				leave()
			}
			waiter <- err
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = l.Shutdown(ctx)
		require.ErrorIs(t, err, context.Canceled)
		release()
		require.ErrorIs(t, <-waiter, errClosing)
		// A rejected waiter must return its admission weight for the next drain.
		drained, err := l.Shutdown(ctx)
		require.NoError(t, err)
		drained()
	})
}

func TestCanceledKeyWaitDoesNotBlockExclusiveDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lifecycle
		release, err := l.Lock(t.Context(), "native")
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err = l.Lock(ctx, "native")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, l.keys.References("native"))
		release()
		require.Zero(t, l.keys.References("native"))
		drained, err := l.Shutdown(ctx)
		require.NoError(t, err)
		drained()
	})
}

func TestLifecycleDrainsCreationAndRejectsWaitingMutationsOnShutdown(t *testing.T) {
	var l Lifecycle
	leave, err := l.BeginCreate(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err = l.Exclusive(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	release, err := l.Bind(t.Context(), "native")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		unlock, err := l.Lock(t.Context(), "native")
		if err == nil {
			unlock()
		}
		done <- err
	}()
	require.Eventually(t, func() bool { return l.keys.References("native") == 2 }, time.Second, time.Millisecond)
	_, err = l.Shutdown(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	release()
	leave()
	require.ErrorIs(t, <-done, errClosing)
	require.Zero(t, l.keys.References("native"))
	_, err = l.Lock(t.Context(), "other")
	require.ErrorIs(t, err, errClosing)
	drained, err := l.Shutdown(t.Context())
	require.NoError(t, err)
	drained()
}

type removingInventory struct{ *engineFake }

func (e removingInventory) List(ctx context.Context) ([]SandboxSummary, error) {
	_, rows, err := e.repo.ListInventory(ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if err := e.repo.DeleteSandbox(rows[0].NativeID); err != nil {
		return nil, err
	}
	return []SandboxSummary{{ID: rows[0].NativeID}}, nil
}

func TestListRetainsPublicIdentityAcrossConcurrentRemoval(t *testing.T) {
	adapter, engine, _, repo := newAdapterFixture(t)
	require.NoError(t, repo.CreateOwnership(database.Sandbox{RuntimeKind: "fake", AttemptToken: engine.nativeID, Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: engine.nativeID, Name: "demo"}))
	adapter.engine = removingInventory{engine}
	items, err := adapter.List(t.Context())
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "public", string(items[0].ID))
	items, err = adapter.List(t.Context())
	require.NoError(t, err)
	require.Empty(t, items)
}
