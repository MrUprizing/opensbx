package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"
)

func TestPublicationAndStopMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox.db")
	r := executionRepo(t, path)
	now := time.Now().UTC()
	idle := now.Add(time.Hour)
	row := Sandbox{ID: "box", NativeID: "native", RuntimeKind: "docker", Isolation: "default", AttemptToken: "owner",
		Security: testsupport.CompatiblePolicy(), Warm: true, Ephemeral: true, ExpiresAt: &idle}
	require.NoError(t, r.CreateOwnership(row))
	row.Publication = &sandbox.Publication{Started: now.Add(-5 * time.Millisecond), TTL: time.Minute,
		Resources: sandbox.ResourceLimits{CPUs: 2, MemoryMB: 2048}}
	require.NoError(t, r.ClaimWarm(row, false, now, now.Add(time.Minute)))
	op, err := r.BeginStop("docker", row.NativeID, "ttl")
	require.NoError(t, err)
	require.NoError(t, r.ObserveRunning(op))
	pool, err := r.db.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())
	r = executionRepo(t, path)
	reloaded, err := r.FindOperation(op.ID)
	require.NoError(t, err)
	require.NoError(t, r.CompleteOperation(*reloaded, nil, nil))
	m, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.True(t, m.Prewarmed)
	require.Equal(t, now, *m.CreatedAt)
	require.Equal(t, row.Publication.Resources, m.InitialResources)
	require.EqualValues(t, 5, m.ProvisioningDurationMS)
	require.EqualValues(t, 60, m.InitialTTLSeconds)
	require.Equal(t, "ttl_expired", m.StopReason)
	require.NotNil(t, m.LastStoppedAt)
	op, err = r.BeginStop("docker", row.NativeID, "stop")
	require.NoError(t, err)
	require.NoError(t, r.CompleteOperation(*op, nil, nil))
	again, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.Equal(t, m, again)
	op, err = r.BeginOperation("docker", row.NativeID, "start", &idle)
	require.NoError(t, err)
	require.NoError(t, r.CompleteOperation(*op, nil, &idle))
	started, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.True(t, started.LastStartedAt.After(*m.LastStartedAt))
	require.NoError(t, r.DeleteSandbox(row.ID))
	empty, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.Empty(t, empty)
}
