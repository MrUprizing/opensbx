package runtimeio

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
)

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
	if err := e.repo.DeleteSandbox(rows[0].RuntimeID()); err != nil {
		return nil, err
	}
	return []SandboxSummary{{ID: rows[0].RuntimeID()}}, nil
}

func TestListRetainsPublicIdentityAcrossConcurrentRemoval(t *testing.T) {
	adapter, engine, _, repo := newAdapterFixture(t)
	require.NoError(t, repo.CreateOwnership(database.Sandbox{ID: "public", NativeID: engine.nativeID, Name: "demo"}))
	adapter.engine = removingInventory{engine}
	items, err := adapter.List(t.Context())
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, "public", string(items[0].ID))
	items, err = adapter.List(t.Context())
	require.NoError(t, err)
	require.Empty(t, items)
}
