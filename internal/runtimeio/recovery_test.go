package runtimeio

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecoveryQueueAutomaticallyRetriesAfterThirtySeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var queue RecoveryQueue
		defer queue.Stop()
		completed := make(chan string, 2)
		keys := []string{"delayed-a", "delayed-b"}
		for _, key := range keys {
			queue.Schedule(key, func(context.Context) error {
				completed <- key
				return nil
			})
		}
		time.Sleep(30*time.Second - time.Nanosecond)
		synctest.Wait()
		require.Empty(t, completed)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Len(t, completed, 1)
		time.Sleep(recoveryYield)
		synctest.Wait()
		require.Len(t, completed, 2)
		require.ElementsMatch(t, keys, []string{<-completed, <-completed})
		require.Empty(t, queue.jobs)
	})
}

func TestRecoveryQueueRetriesFailuresAndCanceledWaitersWithFreshBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var queue RecoveryQueue
		defer queue.Stop()
		failure := errors.New("runtime unavailable")
		require.NoError(t, DeferRecovery(nil))
		var calls atomic.Int32
		queue.Schedule("failed", func(context.Context) error {
			if calls.Add(1) == 1 {
				return DeferRecovery(failure)
			}
			return nil
		})
		queue.Schedule("failed", func(context.Context) error {
			t.Error("duplicate registration replaced original work")
			return nil
		})
		budget := make(chan time.Duration, 1)
		queue.Schedule("waiting", func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			budget <- time.Until(deadline)
			return ctx.Err()
		})
		err := queue.Run(t.Context(), "failed")
		require.ErrorIs(t, err, failure)
		require.True(t, IsDeferredRecovery(err))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, queue.Run(ctx, "waiting"), context.Canceled)
		time.Sleep(RecoveryRetryDelay - time.Nanosecond)
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load())
		require.Empty(t, budget)
		time.Sleep(time.Nanosecond + recoveryYield)
		synctest.Wait()
		require.EqualValues(t, 2, calls.Load())
		require.Len(t, budget, 1)
		require.Equal(t, RecoveryAttemptBudget, <-budget)
		require.Empty(t, queue.jobs)
	})
}

func TestRecoveryQueueShutdownCancelsRunningAndQueuedJobsWithoutRevival(t *testing.T) {
	var queue RecoveryQueue
	entered := make(chan struct{})
	finished := make(chan error, 1)
	var once sync.Once
	queue.Schedule("active", func(ctx context.Context) error {
		once.Do(func() { close(entered) })
		<-ctx.Done()
		finished <- ctx.Err()
		return ctx.Err()
	})
	queue.Schedule("waiting", func(context.Context) error {
		t.Error("shutdown revived a queued recovery job")
		return nil
	})
	runDone := make(chan error, 1)
	go func() { runDone <- queue.Run(context.Background(), "active") }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("recovery work did not start")
	}
	queue.Stop()
	queue.Schedule("late", func(context.Context) error {
		t.Error("accepted work after shutdown")
		return nil
	})
	select {
	case err := <-finished:
		if err != context.Canceled {
			t.Fatalf("shutdown cancellation=%v; want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel active recovery work")
	}
	select {
	case <-runDone:
	case <-time.After(time.Second):
		t.Fatal("active recovery worker did not exit after shutdown")
	}
	if err := queue.Run(context.Background(), "waiting"); err != nil {
		t.Fatalf("Run() after Stop() = %v", err)
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if len(queue.jobs) != 0 {
		t.Fatalf("shutdown retained/revived queue jobs: %v", queue.jobs)
	}
}
