package database

import (
	"fmt"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestImageMetricsRetentionAndScope(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC()
	row := Sandbox{RuntimeKind: "container", ImageRoot: "first"}
	require.NoError(t, recordCreation(r.db, row, now, 20, false, false))
	row.RuntimeKind = "docker"
	for i := range 65 {
		row.ImageRoot = fmt.Sprintf("digest-%02d", i)
		require.NoError(t, recordCreation(r.db, row, now.Add(time.Duration(i)), 40, false, true))
	}
	row.ImageRoot = "digest-01"
	require.NoError(t, recordCreation(r.db, row, now.Add(time.Second), 5, true, false))
	got, err := r.ImageMetrics("docker")
	require.NoError(t, err)
	require.Len(t, got, 64)
	require.Equal(t, sandbox.ImageMetrics{ImageRoot: row.ImageRoot, Runtime: "docker", Creations: 2, AverageMS: 22.5,
		WarmHits: 1, WarmMisses: 1, LastUsed: now.Add(time.Second)}, got[0])
	require.Equal(t, "digest-02", got[63].ImageRoot)
	require.NoError(t, r.ClearWarmHistory(WarmHistory{Runtime: "docker"}))
	other, err := r.ImageMetrics("container")
	require.NoError(t, err)
	require.Len(t, other, 1)
	require.Equal(t, "first", other[0].ImageRoot)
}

func TestActivityAcrossRestartsAndMissingStop(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC().Truncate(time.Millisecond)
	row := Sandbox{ID: "box", Publication: &sandbox.Publication{Started: now}}
	require.NoError(t, publishMetadata(r.db, row, false, now))
	for _, usage := range []int64{100, 500, 200} {
		require.NoError(t, r.ObserveMemory(row.ID, usage))
	}
	for _, id := range []string{"running", "success", "failed"} {
		require.NoError(t, r.SaveCommand(Command{ID: id, SandboxID: row.ID}))
	}
	require.NoError(t, r.UpdateCommandFinished("success", 0, 2))
	require.NoError(t, r.UpdateCommandFinished("failed", 7, 3))
	require.NoError(t, r.SaveCommand(Command{ID: "other", SandboxID: "other", ExitCode: new(7)}))
	op := Operation{PublicID: row.ID, Kind: "restart"}
	require.NoError(t, recordTransition(r.db, op, now.Add(time.Second), true, false))
	op.Kind = "stop"
	require.NoError(t, recordTransition(r.db, op, now.Add(4*time.Second), false, true))
	op.Kind = "start"
	require.NoError(t, recordTransition(r.db, op, now.Add(8*time.Second), true, false))
	op.Kind = "stop"
	require.NoError(t, recordTransition(r.db, op, now.Add(10*time.Second), false, false))
	m, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.Equal(t, sandbox.Activity{ActiveTimeMS: 4000, Commands: 3, FailedCommands: 1, PeakMemoryBytes: new(int64(500))}, m.Activity)
}
