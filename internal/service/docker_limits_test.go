package service

import (
	"math"
	"testing"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestDockerLimitsBeforeProvisioning(t *testing.T) {
	ctx := t.Context()
	s, engine, cache, _, _, _, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "docker", FractionalCPU: true})
	for _, limits := range []sandbox.ResourceLimits{
		{CPUs: 0.0000000001}, {CPUs: 0.001}, {CPUs: 0.009}, {CPUs: math.Nextafter(0.01, 0)},
		{MemoryMB: 1}, {MemoryMB: 5},
	} {
		_, err := s.Create(ctx, sandbox.CreateOptions{Image: warmRef, Resources: limits})
		require.ErrorIs(t, err, sandbox.ErrInvalidInput, "limits: %+v", limits)
	}
	require.Zero(t, cache.materializations)
	require.Empty(t, engine.calls)
	_, err := s.Create(ctx, sandbox.CreateOptions{Image: warmRef, Resources: sandbox.ResourceLimits{CPUs: 0.01, MemoryMB: 6}})
	require.NoError(t, err)
}

func TestDockerLimitsOnRestore(t *testing.T) {
	ctx := t.Context()
	s, engine, cache, _, _, _, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "docker", FractionalCPU: true})
	image, err := s.images.ResolveImage(ctx, warmRef, s.caps.Platform)
	require.NoError(t, err)
	snap := sandbox.Snapshot{ID: "base", Resources: sandbox.ResourceLimits{CPUs: 0.001, MemoryMB: 5},
		Security: sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "default"}}
	for _, override := range []sandbox.ResourceLimits{{CPUs: 1}, {MemoryMB: 512}} {
		restore := s.restore(ctx, "snapshot:", sandbox.CreateOptions{Resources: override})
		_, err := restore(snap, image, "")
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	require.Zero(t, cache.materializations)
	require.Empty(t, engine.calls)
	restore := s.restore(ctx, "snapshot:", sandbox.CreateOptions{Resources: sandbox.ResourceLimits{CPUs: 1, MemoryMB: 512}})
	_, err = restore(snap, image, "")
	require.NoError(t, err)
}

func TestDockerLimitsDoNotApplyToOtherRuntimes(t *testing.T) {
	s, _, _, _, _, _, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "container"})
	_, err := s.Create(t.Context(), sandbox.CreateOptions{Image: warmRef, Resources: sandbox.ResourceLimits{MemoryMB: 5}})
	require.NoError(t, err)
}
