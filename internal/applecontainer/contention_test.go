package applecontainer

import (
	"context"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/testsupport"
)

func TestRenewalsProgressIndependentlyAndRejectStaleExpiry(t *testing.T) {
	const first = "opensbx-11111111111111111111111111111111"
	const second = "opensbx-22222222222222222222222222222222"
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c := renewalClient(t, []string{first, second}, func() {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	})
	done := make(chan error, 1)
	go func() { done <- c.RenewExpiration(t.Context(), first, 60) }()
	defer func() {
		close(release)
		require.NoError(t, <-done)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first renewal did not reach inventory")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, c.RenewExpiration(ctx, second, 60))
	stale := c.getTimerEntry(second)
	require.NoError(t, c.RenewExpiration(ctx, second, 120))
	current := c.getTimerEntry(second)
	c.expireLocked(ctx, second, stale)
	require.Same(t, current, c.getTimerEntry(second))
	wait, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer stop()
	require.ErrorIs(t, c.Remove(wait, first), context.DeadlineExceeded)
	require.Equal(t, int32(3), calls.Load())
}

type inventoryRunner struct {
	Runner
	inventory  string
	beforeList func()
}

func (r inventoryRunner) Run(_ context.Context, _ []string, _ io.Reader, out, _ io.Writer) error {
	r.beforeList()
	_, err := io.WriteString(out, r.inventory)
	return err
}

func renewalClient(t testing.TB, ids []string, beforeList func()) *Client {
	t.Helper()
	db := database.New(":memory:")
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	repo := database.NewRepository(db)
	var entries []string
	for _, id := range ids {
		require.NoError(t, repo.CreateOwnership(database.Sandbox{ID: id, Name: id}))
		entries = append(entries, strings.Trim(listJSON(id, "running", "[]"), "[]"))
	}
	c := New(repo, inventoryRunner{inventory: "[" + strings.Join(entries, ",") + "]", beforeList: beforeList}, nil)
	t.Cleanup(func() {
		for _, id := range ids {
			c.clearTimer(id)
		}
	})
	return c
}

func BenchmarkLifecycleRenew(b *testing.B) {
	testsupport.BenchmarkRenewal(b, func(b *testing.B, ids []string) func(string) error {
		c := renewalClient(b, ids, func() { time.Sleep(2 * time.Millisecond) })
		return func(id string) error { return c.RenewExpiration(b.Context(), id, 600) }
	})
}
