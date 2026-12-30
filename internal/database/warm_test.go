package database

import (
	"opensbx/internal/testsupport"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestWarmHistoryReopensByRuntime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	r := executionRepo(t, path)
	history := WarmHistory{Runtime: "docker", Disabled: true, Recent: []sandbox.WarmUsage{
		{Image: sandbox.WarmImage{Ref: "latest", Manifest: "manifest"}, LastUsed: time.Now().UTC()},
		{Image: sandbox.WarmImage{Ref: "older", Resources: sandbox.ResourceLimits{CPUs: 2}}},
	}}
	require.NoError(t, r.SaveWarmHistory(history))
	pool, err := r.db.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())
	r = executionRepo(t, path)
	got, err := r.LoadWarmHistory("docker")
	require.NoError(t, err)
	require.Equal(t, history, got)
	other, err := r.LoadWarmHistory("container")
	require.NoError(t, err)
	require.Equal(t, WarmHistory{Runtime: "container"}, other)
	require.NoError(t, r.SaveWarmHistory(WarmHistory{Runtime: "docker"}))
	reset, err := r.LoadWarmHistory("docker")
	require.NoError(t, err)
	require.Equal(t, WarmHistory{Runtime: "docker"}, reset)
}

func TestWarmClaimFailureKeepsReservePrivate(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token",
		Ephemeral: true, Warm: true, ExpiresAt: &expires}
	require.NoError(t, r.CreateOwnership(row))
	_, err := r.BeginOperation("docker", row.NativeID, "restart", nil)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_claim BEFORE UPDATE OF warm ON sandboxes
		BEGIN SELECT RAISE(ABORT, 'claim failed'); END`).Error)
	require.ErrorContains(t, r.ClaimWarm(row, false, now, now.Add(time.Minute)), "claim failed")
	_, err = r.BeginOperation("docker", row.NativeID, "delete", nil)
	require.NoError(t, err)
	require.ErrorContains(t, r.ClaimWarm(row, false, now, now.Add(time.Minute)), "pending delete")
	got, err := r.FindByID(row.ID)
	require.NoError(t, err)
	require.Equal(t, &row, got)
}

func TestWarmClaimIsExclusiveAndResetsDeadline(t *testing.T) {
	repo := executionRepo(t, ":memory:")
	now := time.Now()
	expires := now.Add(time.Hour)
	row := Sandbox{Isolation: "default", Security: testsupport.CompatiblePolicy(), ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token",
		Warm: true, Ephemeral: true, ImageRoot: "root", ImageManifest: "manifest", ExpiresAt: &expires}
	require.NoError(t, repo.CreateOwnership(row))
	_, list, err := repo.ListInventory(t.Context())
	require.NoError(t, err)
	require.Empty(t, list)
	require.ErrorIs(t, repo.SetDeadline(row.NativeID, "docker", &expires), sandbox.ErrInvalidInput)
	require.ErrorIs(t, repo.ClaimWarm(row, false, expires, expires.Add(time.Minute)), sandbox.ErrNotFound)
	other := row
	other.ImageManifest = "changed"
	require.ErrorIs(t, repo.ClaimWarm(other, false, now, expires), sandbox.ErrNotFound)

	until := now.Add(time.Minute)
	row.SnapshotPolicy = sandbox.SnapshotPolicy{OnStop: true, KeepLast: 5, Expiration: time.Hour}
	results := make(chan error, 16)
	var wg sync.WaitGroup
	for range cap(results) {
		wg.Go(func() { results <- repo.ClaimWarm(row, false, now, until) })
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, sandbox.ErrNotFound)
		}
	}
	require.Equal(t, 1, successes)
	_, list, err = repo.ListInventory(t.Context())
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.False(t, list[0].Ephemeral)
	require.Equal(t, row.SnapshotPolicy, list[0].SnapshotPolicy)
	require.True(t, list[0].ExpiresAt.Equal(until))
}
