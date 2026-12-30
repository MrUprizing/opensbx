package runtimeio

import (
	"context"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

func TestFinalSampleReservesCleanupTimeAndBindsSession(t *testing.T) {
	r, _ := runtimeRepository(t)
	now := time.Now()
	row := database.Sandbox{ID: "app", NativeID: "native", RuntimeKind: "docker", Warm: true, Ephemeral: true,
		AttemptToken: "token", Isolation: "default", Security: testsupport.CompatiblePolicy(), ExpiresAt: new(now.Add(time.Minute))}
	require.NoError(t, r.CreateOwnership(row))
	row.Publication = &sandbox.Publication{Started: now}
	require.NoError(t, r.ClaimWarm(row, false, now, now.Add(time.Hour)))
	op, err := r.BeginStop(row.RuntimeKind, row.NativeID, "stop")
	require.NoError(t, err)
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	SampleFinal(short, r, op, func(context.Context, string) (SandboxStats, error) {
		t.Fatal("short cleanup budget spent on stats")
		return SandboxStats{}, nil
	})
	require.Nil(t, op.FinalSample)
	for _, usage := range []uint64{41, 25} {
		SampleFinal(t.Context(), r, op, func(ctx context.Context, id string) (SandboxStats, error) {
			require.Equal(t, row.NativeID, id)
			_, ok := ctx.Deadline()
			require.True(t, ok)
			return SandboxStats{Memory: MemoryUsage{Usage: usage, Limit: 40}}, nil
		})
		if usage > 40 {
			require.Nil(t, op.FinalSample)
		}
	}
	require.NotNil(t, op.FinalSample)
	require.EqualValues(t, 1, op.FinalSample.SessionID)
	require.EqualValues(t, 25, op.FinalSample.Stats.Memory.Usage)
}
