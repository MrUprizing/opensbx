package service

import (
	"context"
	"testing"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

func TestWarmStartupFailuresLeaveServiceUnavailable(t *testing.T) {
	ctx := t.Context()
	s, _, _, _, _, _, _ := openPreparedService(t, sandbox.Capabilities{Runtime: "fake"})
	_, err := (&Service{}).StartWarming(ctx, false)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	s.minimum = "restricted"
	_, err = s.StartWarming(ctx, true)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	s.minimum = ""
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.StartWarming(canceled, true)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, s.ListWarm())
	_, err = s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.ErrorIs(t, s.RemoveWarm(ctx, warmRef), sandbox.ErrUnsupported)
	_, _, err = s.WarmHistory(ctx, "ls")
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
}

func TestManualOfflineReserveRequiresMatchingPolicy(t *testing.T) {
	s, _ := warmFixture(t, true, false)
	ctx := t.Context()
	opts := createOptions(warmRef)
	opts.Security.Network = "none"
	target, err := s.WarmWithSecurity(ctx, warmRef, 1, opts.Security)
	require.NoError(t, err)
	require.Equal(t, "none", target.Network)
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.True(t, rows[0].Warm)
	require.Equal(t, "none", rows[0].Security.Network)

	_, err = s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{Network: "allowlist"})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	other, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	require.NotEqual(t, rows[0].ID, string(other.ID))
	require.Equal(t, []sandbox.WarmStatus{target}, s.ListWarm())

	claimed, err := s.Create(ctx, opts)
	require.NoError(t, err)
	require.Equal(t, rows[0].ID, string(claimed.ID))
	require.NoError(t, s.RemoveWarm(ctx, ""))
	_, entries, err := s.WarmHistory(ctx, "ls")
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestVMWarmReplaySkipsStaleImagesInRecencyOrder(t *testing.T) {
	for _, runtime := range []string{"container", "firecracker"} {
		t.Run(runtime, func(t *testing.T) {
			ctx := t.Context()
			s, _ := warmFixture(t, false, false)
			s.warm.stop()
			s.caps.Runtime = runtime
			stop, err := s.startWarming(ctx, true, func() bool { return true })
			require.NoError(t, err)
			t.Cleanup(stop)
			archive, platform := testsupport.OCIArchive(t)
			for _, ref := range []string{"retagged:local", "removed:local"} {
				require.NoError(t, s.images.Import(ctx, archive, ref, platform))
			}
			for _, ref := range []string{warmRef, "retagged:local", "removed:local"} {
				_, err := s.Create(ctx, createOptions(ref))
				require.NoError(t, err)
			}
			stop()
			history, err := s.repo.LoadWarmHistory(runtime)
			require.NoError(t, err)
			incompatible := history.Recent[0]
			incompatible.Image.Isolation = "other"
			history.Recent = append([]sandbox.WarmUsage{incompatible}, history.Recent...)
			require.NoError(t, s.repo.SaveWarmHistory(history))
			require.NoError(t, s.images.Remove(ctx, "removed:local", false))
			replacement, _ := testsupport.OCIArchive(t)
			require.NoError(t, s.images.Import(ctx, replacement, "retagged:local", platform))

			stop, err = s.startWarming(ctx, true, func() bool { return false })
			require.NoError(t, err)
			t.Cleanup(stop)
			require.Eventually(t, func() bool {
				items := s.ListWarm()
				return len(items) == 1 && items[0].Image == warmRef && items[0].Ready == 1
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
}

func TestWarmHistoryChangesAreDurableAndIsolatedFromCallers(t *testing.T) {
	s, _ := warmFixture(t, true, false)
	ctx := t.Context()
	s.warm.setPressure(true)
	history := func(action string, wantEnabled bool) []sandbox.WarmUsage {
		t.Helper()
		enabled, entries, err := s.WarmHistory(ctx, action)
		require.NoError(t, err)
		require.Equal(t, wantEnabled, enabled)
		saved, err := s.repo.LoadWarmHistory("fake")
		require.NoError(t, err)
		require.Equal(t, !wantEnabled, saved.Disabled)
		require.Equal(t, entries, saved.Recent)
		return entries
	}
	_, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	entries := history("off", false)
	require.Len(t, entries, 1)
	require.Equal(t, warmRef, entries[0].Image.Ref)
	original := entries[0]
	entries[0].Image.Ref = "modified"
	_, err = s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	require.Equal(t, []sandbox.WarmUsage{original}, history("ls", false))
	metrics, err := s.ImageMetrics(ctx)
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	require.EqualValues(t, 1, metrics[0].Creations)
	require.EqualValues(t, 1, metrics[0].WarmMisses)
	_, _, err = s.WarmHistory(ctx, "invalid")
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = s.WarmHistory(canceled, "clear")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []sandbox.WarmUsage{original}, history("on", true))
	require.Empty(t, history("clear", true))
	metrics, err = s.ImageMetrics(ctx)
	require.NoError(t, err)
	require.Empty(t, metrics)

	// Automatic updates are best effort. A failed write must not advance
	// the in-memory history ahead of what a restart would observe.
	repo := s.repo
	s.repo = repo.WithContext(canceled)
	s.warm.remember(original.Image)
	s.repo = repo
	require.Empty(t, history("ls", true))
	s.warm.stop()
	s.warm.used(original.Image)
	require.Empty(t, history("ls", true))
	require.Empty(t, s.ListWarm())
	_, err = s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestElasticWarmRespectsIdleResourceFloor(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	s.caps.ElasticWarm, s.caps.FractionalCPU = true, true
	ctx := t.Context()
	for _, count := range []int{0, maxWarm + 1} {
		_, err := s.WarmWithSecurity(ctx, warmRef, count, sandbox.SecurityOptions{})
		require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	}
	_, err := s.WarmWithSecurity(ctx, "missing:local", 1, sandbox.SecurityOptions{})
	require.ErrorIs(t, err, sandbox.ErrImageNotFound)
	require.Empty(t, s.ListWarm())
	_, err = s.WarmWithSecurity(ctx, warmRef, 1, sandbox.SecurityOptions{})
	require.NoError(t, err)
	rows, err := s.repo.FindAll()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	for _, limits := range []sandbox.ResourceLimits{{CPUs: 0.125}, {MemoryMB: 128}} {
		cold, err := s.Create(ctx, sandbox.CreateOptions{Image: warmRef, Resources: limits})
		require.NoError(t, err)
		require.NotEqual(t, rows[0].ID, string(cold.ID))
	}
	claim, err := s.Create(ctx, sandbox.CreateOptions{Image: warmRef, Resources: sandbox.ResourceLimits{CPUs: 2, MemoryMB: 2048}})
	require.NoError(t, err)
	require.Equal(t, rows[0].ID, string(claim.ID))
}
