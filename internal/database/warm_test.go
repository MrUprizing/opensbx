package database

import (
	"sync"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestWarmClaimIsExclusiveAndResetsDeadline(t *testing.T) {
	repo := executionRepo(t, ":memory:")
	now := time.Now()
	expires := now.Add(time.Hour)
	row := Sandbox{ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token",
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
	require.True(t, list[0].ExpiresAt.Equal(until))
}
