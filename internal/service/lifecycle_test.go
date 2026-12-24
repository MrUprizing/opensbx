package service

import (
	"context"
	"errors"
	"testing"

	"opensbx/internal/sandbox"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/require"
)

func TestDoctorOnlyReportsSuccessfullyAppliedMinimum(t *testing.T) {
	s, _, _, _, _, _, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "fake"})
	ctx := t.Context()
	require.NoError(t, s.RequireProfile(ctx, "compatible"))
	require.ErrorIs(t, s.RequireProfile(ctx, "unknown"), sandbox.ErrInvalidInput)
	require.ErrorIs(t, s.RequireProfile(ctx, "restricted"), sandbox.ErrUnsupported)
	s.caps.Security = allControls
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, s.RequireProfile(canceled, "restricted"), context.Canceled)
	caps, minimum := s.DoctorCapabilities()
	require.Equal(t, s.caps, caps)
	require.Equal(t, "compatible", minimum)
	require.NoError(t, s.RequireProfile(ctx, "restricted"))
	_, minimum = s.DoctorCapabilities()
	require.Equal(t, "restricted", minimum)
}

type unownedRuntime struct{ sandbox.Runtime }

func (unownedRuntime) List(context.Context) ([]sandbox.Summary, error) {
	return []sandbox.Summary{{ID: "gone", Name: "stale"}}, nil
}

func (unownedRuntime) Inspect(context.Context, sandbox.SandboxID) (sandbox.Detail, error) {
	return sandbox.Detail{Running: true}, nil
}

func TestServiceRequiresOwnershipEvenAfterSuccessfulRuntimeCalls(t *testing.T) {
	s, _, _, repo, _, _, _ := openPreparedService(t, sandbox.Capabilities{})
	ctx := t.Context()
	s.Runtime = unownedRuntime{}
	items, err := s.List(ctx)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
	require.Empty(t, items)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, unavailable := range []bool{false, true} {
		want := sandbox.ErrNotFound
		if unavailable {
			s.repo = repo.WithContext(canceled)
			want = context.Canceled
		}
		detail, err := s.Inspect(ctx, "gone")
		require.ErrorIs(t, err, want)
		require.Zero(t, detail)
		transaction := &provisionedResultFake{}
		s.Runtime = &createOnlyRuntimeFake{factory: func(opts sandbox.RunOptions) sandbox.Provisioned {
			transaction.result.ID = opts.ID
			return transaction
		}}
		created, err := s.Create(ctx, createOptions(warmRef))
		if unavailable {
			require.ErrorIs(t, err, context.Canceled)
		} else {
			require.ErrorContains(t, err, "lacks ownership metadata")
		}
		require.Zero(t, created)
		require.Equal(t, 1, transaction.adopted)
		require.Equal(t, 1, transaction.rolledBack)
		require.Zero(t, transaction.recovered)
		s.Runtime = unownedRuntime{}
	}
}

type unreadableConfig struct {
	v1.Image
	err error
}

func (i unreadableConfig) ConfigFile() (*v1.ConfigFile, error) { return nil, i.err }

func TestProvisionRejectsUnreadablePinnedConfigBeforeMaterialization(t *testing.T) {
	s, engine, cache, _, _, _, _ := openPreparedService(t, sandbox.Capabilities{Security: allControls})
	readErr := errors.New("missing image config")
	image := sandbox.Image{Content: unreadableConfig{err: readErr}}
	opts := sandbox.CreateOptions{Security: sandbox.SecurityOptions{Profile: "restricted"}}
	_, err := s.provision(t.Context(), opts, provisionRequest{pinned: &image})
	require.ErrorIs(t, err, readErr)
	require.Zero(t, cache.materializations)
	require.Empty(t, engine.calls)
}
