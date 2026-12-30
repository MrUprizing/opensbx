package service

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

// Wait for every caller and worker to block before changing the reservation.
func requestWarm(ctx context.Context, s *Service, count int) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := s.WarmWithSecurity(ctx, warmRef, count, sandbox.SecurityOptions{})
		done <- err
	}()
	synctest.Wait()
	return done
}

func TestAutomaticReserveAvailableBeforeSiblingFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, engine := warmFixture(t, true, true)
		ctx := t.Context()
		p := s.warm
		p.beginRequest()
		_, err := s.Create(ctx, createOptions(warmRef))
		require.NoError(t, err)
		p.mu.Lock()
		g := p.targets[warmRef]
		g.desired = 2
		p.rebalanceLocked()
		p.mu.Unlock()
		p.endRequest()
		synctest.Wait()
		require.Len(t, p.fill, 2)
		engine.gate <- nil
		synctest.Wait()
		require.Equal(t, 1, s.ListWarm()[0].Ready)
		claimed, err := s.Create(ctx, createOptions(warmRef))
		require.NoError(t, err)
		engine.gate <- sandbox.ErrUnsupported
		synctest.Wait()
		require.Empty(t, s.ListWarm())
		m, err := s.repo.Metadata(string(claimed.ID))
		require.NoError(t, err)
		require.True(t, m.Prewarmed)
	})
}

func TestAutomaticFillDiscardedOnPressureAfterVerification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := warmFixture(t, true, false)
		p := s.warm
		native := p.runtime
		p.runtime = warmChecks{WarmRuntime: native, check: func(ctx context.Context, id sandbox.SandboxID, key sandbox.WarmImage) error {
			err := native.CheckWarm(ctx, id, key)
			p.setPressure(true)
			return err
		}}
		claimed, err := s.Create(t.Context(), createOptions(warmRef))
		require.NoError(t, err)
		synctest.Wait()
		status := s.ListWarm()[0]
		require.True(t, status.Paused)
		require.Zero(t, status.Ready)
		rows, err := s.repo.FindAll()
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, string(claimed.ID), rows[0].ID)
	})
}

func TestAutomaticDemandUsesSuccessfulArrivalRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := warmFixture(t, true, true)
		p := s.warm
		p.beginRequest()
		defer p.endRequest()
		_, err := s.Create(t.Context(), createOptions(warmRef))
		require.NoError(t, err)
		p.mu.Lock()
		g := p.targets[warmRef]
		g.refill.observe(100 * time.Millisecond)
		g.refill.observe(100 * time.Millisecond)
		p.mu.Unlock()
		request := func(gap time.Duration, success bool, want int) {
			t.Helper()
			time.Sleep(gap)
			p.beginDemand(g.key)
			p.endDemand(g.key, success, true, time.Millisecond)
			require.Equal(t, want, s.ListWarm()[0].Target)
		}
		request(20*time.Millisecond, true, 1)
		request(10*time.Millisecond, false, 1)
		request(10*time.Millisecond, true, 4)
		request(40*time.Millisecond, true, 3)
		request(time.Second, true, 2)
		request(time.Second, true, 1)
		p.setPressure(true)
		p.setPressure(false)
		request(time.Millisecond, true, 1)
	})
}

func TestWarmSharedWaitersKeepLastConfirmedReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, engine := warmFixture(t, false, true)
		ctx := t.Context()
		first, cancel := context.WithCancel(ctx)
		abandoned := requestWarm(first, s, 1)
		shared := requestWarm(ctx, s, 1)
		require.Len(t, s.warm.fill, 1)
		cancel()
		require.ErrorIs(t, <-abandoned, context.Canceled)
		engine.gate <- nil
		require.NoError(t, <-shared)

		increase := requestWarm(ctx, s, 2)
		engine.gate <- sandbox.ErrUnsupported
		require.ErrorIs(t, <-increase, sandbox.ErrUnsupported)
		synctest.Wait()
		require.Equal(t, []sandbox.WarmStatus{{Image: warmRef, Network: "default", Ready: 1, Target: 1, Manual: true}}, s.ListWarm())

		retry := requestWarm(ctx, s, 2)
		require.NoError(t, s.RemoveWarm(ctx, warmRef))
		require.ErrorIs(t, <-retry, sandbox.ErrInvalidInput)
		require.Empty(t, s.ListWarm())
		rows, err := s.repo.FindAll()
		require.NoError(t, err)
		require.Empty(t, rows)
	})
}

func TestQueuedWarmFillsYieldToForegroundAndRevalidateImage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := warmFixture(t, false, false)
		ctx := t.Context()
		p := s.warm
		image, err := s.images.ResolveImage(ctx, warmRef, s.caps.Platform)
		require.NoError(t, err)
		key := p.key(warmRef, image, sandbox.ResourceLimits{}, p.policy)
		p.beginRequest()
		prepare := func(ctx context.Context) <-chan error {
			result := make(chan error, 1)
			go func() {
				_, _, err := p.prepare(ctx, key)
				result <- err
			}()
			synctest.Wait()
			return result
		}
		one, cancel := context.WithCancel(ctx)
		first := prepare(one)
		second := prepare(ctx)
		require.Len(t, p.fill, maxFills)
		queued, stop := context.WithCancel(ctx)
		third := prepare(queued)
		stop()
		require.ErrorIs(t, <-third, context.Canceled)
		cancel()
		require.ErrorIs(t, <-first, context.Canceled)
		require.Len(t, p.fill, 1)

		manual := requestWarm(ctx, s, 1)
		archive, platform := testsupport.OCIArchive(t)
		require.NoError(t, s.images.Import(ctx, archive, warmRef, platform))
		p.endRequest()
		require.ErrorIs(t, <-second, sandbox.ErrImageNotFound)
		require.ErrorIs(t, <-manual, sandbox.ErrImageNotFound)
		require.Empty(t, p.fill)
		require.Empty(t, s.ListWarm())
		rows, err := s.repo.FindAll()
		require.NoError(t, err)
		require.Empty(t, rows)
	})
}

func TestFailedWarmValidationDiscardsBeforePublication(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	s.warm.runtime = warmChecks{WarmRuntime: s.warm.runtime, check: func(context.Context, sandbox.SandboxID, sandbox.WarmImage) error {
		return sandbox.ErrNotRunning
	}}
	_, err := s.WarmWithSecurity(t.Context(), warmRef, 1, sandbox.SecurityOptions{})
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	require.Empty(t, s.ListWarm())
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestRemoveWarmReportsCleanupErrorsButIgnoresExpiredGuests(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	cleanupErr := errors.New("runtime cleanup failed")
	var attempts int
	s.warm.runtime = warmChecks{WarmRuntime: s.warm.runtime, discard: func(context.Context, sandbox.SandboxID) error {
		attempts++
		if attempts == 1 {
			return sandbox.ErrNotFound
		}
		return cleanupErr
	}}
	_, err := s.WarmWithSecurity(ctx, warmRef, 2, sandbox.SecurityOptions{})
	require.NoError(t, err)
	err = s.RemoveWarm(ctx, warmRef)
	require.ErrorIs(t, err, cleanupErr)
	require.NotErrorIs(t, err, sandbox.ErrNotFound)
	require.Equal(t, 2, attempts)
	require.Empty(t, s.ListWarm())
}

type cancelClaimRuntime struct {
	sandbox.WarmRuntime
	cancel context.CancelFunc
}

func (r cancelClaimRuntime) ClaimWarm(ctx context.Context, _ sandbox.SandboxID, _ sandbox.WarmImage, _ sandbox.CreateOptions, _ bool) error {
	r.cancel()
	return ctx.Err()
}

func TestWarmCanceledClaimDoesNotFallBackToColdCreate(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.warm.runtime = cancelClaimRuntime{s.warm.runtime, cancel}
	_, err := s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	// Hold speculative refills so only foreground creates reach the spy.
	s.warm.beginRequest()
	defer s.warm.endRequest()
	runtime := &createOnlyRuntimeFake{Runtime: s.Runtime}
	s.Runtime = runtime
	_, err = s.Create(ctx, createOptions(warmRef))
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, runtime.creates)
	require.NoError(t, s.RemoveWarm(t.Context(), warmRef))
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestCanceledRemoveWarmDoesNotCancelDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := warmFixture(t, false, false)
		native := s.warm.runtime
		s.warm.runtime = warmChecks{WarmRuntime: native, discard: func(ctx context.Context, id sandbox.SandboxID) error {
			time.Sleep(2 * time.Second)
			return native.DiscardWarm(ctx, id)
		}}
		_, err := s.WarmWithSecurity(t.Context(), warmRef, 1, sandbox.SecurityOptions{})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.ErrorIs(t, s.RemoveWarm(ctx, warmRef), context.DeadlineExceeded)
		require.Empty(t, s.ListWarm())
		time.Sleep(time.Second)
		synctest.Wait()
		rows, err := s.repo.FindAll()
		require.NoError(t, err)
		require.Empty(t, rows)
	})
}
