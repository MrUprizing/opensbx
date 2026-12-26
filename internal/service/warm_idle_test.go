package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

func TestWarmIdleTickReplacesOnlyExpiredGuestsAndRetiresRetag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := warmFixture(t, false, false)
		ctx := t.Context()
		_, err := s.WarmWithSecurity(ctx, warmRef, 2, sandbox.SecurityOptions{})
		require.NoError(t, err)
		rows, err := s.repo.FindAll()
		require.NoError(t, err)
		require.Len(t, rows, 2)
		expires := time.Now().Add(time.Second)
		rows[0].ExpiresAt = &expires
		require.NoError(t, s.repo.Save(rows[0]))
		tick := func() {
			time.Sleep(30 * time.Second)
			synctest.Wait()
		}
		tick()
		next, err := s.repo.FindAll()
		require.NoError(t, err)
		require.Len(t, next, 2)
		ids := []string{next[0].ID, next[1].ID}
		require.Contains(t, ids, rows[1].ID)
		require.NotContains(t, ids, rows[0].ID)
		require.Equal(t, 2, s.ListWarm()[0].Ready)

		archive, platform := testsupport.OCIArchive(t)
		require.NoError(t, s.images.Import(ctx, archive, warmRef, platform))
		tick()
		require.Empty(t, s.ListWarm())
		remaining, err := s.repo.FindAll()
		require.NoError(t, err)
		require.Empty(t, remaining)
	})
}

type warmChecks struct {
	sandbox.WarmRuntime
	check   func(context.Context, sandbox.SandboxID, sandbox.WarmImage) error
	discard func(context.Context, sandbox.SandboxID) error
}

func (r warmChecks) CheckWarm(ctx context.Context, id sandbox.SandboxID, key sandbox.WarmImage) error {
	if r.check != nil {
		return r.check(ctx, id, key)
	}
	return r.WarmRuntime.CheckWarm(ctx, id, key)
}

func (r warmChecks) DiscardWarm(ctx context.Context, id sandbox.SandboxID) error {
	if r.discard != nil {
		return r.discard(ctx, id)
	}
	return r.WarmRuntime.DiscardWarm(ctx, id)
}

func TestWarmIdleCheckDoesNotDiscardConcurrentClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := warmFixture(t, false, false)
		ctx := t.Context()
		native := s.warm.runtime
		var discarded []sandbox.SandboxID
		blockNext := make(chan struct{}, 1)
		entered := make(chan sandbox.SandboxID, 1)
		release := make(chan struct{})
		s.warm.runtime = warmChecks{
			WarmRuntime: native,
			check: func(ctx context.Context, id sandbox.SandboxID, key sandbox.WarmImage) error {
				select {
				case <-blockNext:
					entered <- id
					select {
					case <-release:
						return sandbox.ErrNotFound
					case <-ctx.Done():
						return ctx.Err()
					}
				default:
					return native.CheckWarm(ctx, id, key)
				}
			},
			discard: func(ctx context.Context, id sandbox.SandboxID) error {
				discarded = append(discarded, id)
				return native.DiscardWarm(ctx, id)
			},
		}
		_, err := s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
		require.NoError(t, err)
		blockNext <- struct{}{}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		require.Len(t, entered, 1)
		checked := <-entered
		claimed, err := s.Create(ctx, createOptions(warmRef))
		close(release)
		require.NoError(t, err)
		require.Equal(t, checked, claimed.ID)
		synctest.Wait()
		require.Empty(t, discarded)
		require.Equal(t, 1, s.ListWarm()[0].Ready)
		require.NoError(t, s.RemoveWarm(ctx, warmRef))
		require.Len(t, discarded, 1)
		require.NotContains(t, discarded, claimed.ID)
	})
}

func TestWarmIdleTimeoutDoesNotInvalidateGuests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := warmFixture(t, false, false)
		ctx := t.Context()
		native := s.warm.runtime
		slow := make(chan struct{})
		var checks int
		s.warm.runtime = warmChecks{WarmRuntime: native, check: func(ctx context.Context, id sandbox.SandboxID, key sandbox.WarmImage) error {
			select {
			case <-slow:
				checks++
				<-ctx.Done()
				return ctx.Err()
			default:
				return native.CheckWarm(ctx, id, key)
			}
		}}
		_, err := s.WarmWithSecurity(ctx, warmRef, 2, sandbox.SecurityOptions{})
		require.NoError(t, err)
		before, err := s.repo.FindAll()
		require.NoError(t, err)
		close(slow)
		time.Sleep(41 * time.Second)
		synctest.Wait()
		require.Equal(t, 1, checks, "the deadline applies to the entire sweep")
		require.Equal(t, 2, s.ListWarm()[0].Ready)
		after, err := s.repo.FindAll()
		require.NoError(t, err)
		require.ElementsMatch(t, before, after)
	})
}
