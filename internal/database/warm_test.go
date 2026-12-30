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

func TestWarmClaimRechecksUnboundIntentAtPublication(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	row := Sandbox{ID: "public", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token",
		Isolation: "default", Security: testsupport.CompatiblePolicy(), Ephemeral: true, Warm: true, ExpiresAt: &expires}
	require.NoError(t, r.CreateOwnership(row))
	require.NoError(t, r.RequireOwnerIdle(&row))
	require.NoError(t, r.db.Create(&volumeAttachment{SandboxID: row.ID, VolumeID: "missing"}).Error)
	got, err := r.WarmOwner(row.NativeID)
	require.NoError(t, err)
	require.Nil(t, got)
	require.ErrorIs(t, r.ClaimWarm(row, false, now, expires), sandbox.ErrNotFound)
	require.NoError(t, r.db.Delete(&volumeAttachment{SandboxID: row.ID, VolumeID: "missing"}).Error)
	// A create with a lost native binding can still match either identity.
	for _, op := range []Operation{
		{ID: "by-token", Kind: "create", RuntimeKind: "docker", PublicID: "other", Token: row.AttemptToken},
		{ID: "by-id", Kind: "create", RuntimeKind: "docker", PublicID: row.ID, Token: "other"},
	} {
		require.NoError(t, r.db.Create(&op).Error)
		require.ErrorContains(t, r.ClaimWarm(row, false, now, expires), "pending create")
		require.NoError(t, r.db.Delete(&op).Error)
	}
	stale := row
	stale.AttemptToken = "previous"
	require.ErrorIs(t, r.ClaimWarm(stale, false, now, expires), sandbox.ErrNotFound)
	require.NoError(t, r.ClaimWarm(row, false, now, expires))
	_, err = r.WarmNativeID(row.ID)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestWarmHistoryFailureIsolatedFromPublication(t *testing.T) {
	r := executionRepo(t, ":memory:")
	now := time.Now().UTC()
	idle := now.Add(time.Hour)
	image := sandbox.WarmImage{Ref: "app", Root: "root"}
	row := Sandbox{ID: "reserve", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token",
		Isolation: "default", Security: testsupport.CompatiblePolicy(), ImageRoot: image.Root, ImageRef: image.Ref,
		Warm: true, Ephemeral: true, ExpiresAt: &idle}
	require.NoError(t, r.CreateOwnership(row))
	row.Publication = &sandbox.Publication{Started: now, HistoryImage: &image}
	require.NoError(t, r.db.Exec(`CREATE TRIGGER fail_history AFTER INSERT ON warm_histories
		BEGIN SELECT RAISE(FAIL,'history unavailable'); END`).Error)
	require.NoError(t, r.ClaimWarm(row, false, now, idle))
	h, err := r.LoadWarmHistory("docker")
	require.NoError(t, err)
	require.Empty(t, h.Recent)
	metrics, err := r.ImageMetrics("docker")
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	require.EqualValues(t, 1, metrics[0].WarmHits)
	m, err := r.Metadata(row.ID)
	require.NoError(t, err)
	require.True(t, m.Prewarmed)
	_, err = r.WarmHistory("docker", "clear")
	require.ErrorContains(t, err, "history unavailable")
	after, err := r.ImageMetrics("docker")
	require.NoError(t, err)
	require.Equal(t, metrics, after)
	require.NoError(t, r.db.Exec("DROP TRIGGER fail_history").Error)
	require.NoError(t, r.db.Exec(`INSERT INTO warm_histories(runtime,disabled,recent) VALUES ('docker',0,'broken')`).Error)
	row.ID, row.NativeID, row.AttemptToken = "second", "second", "second"
	require.NoError(t, r.CreateOwnership(row))
	require.NoError(t, r.ClaimWarm(row, false, now, idle))
	after, err = r.ImageMetrics("docker")
	require.NoError(t, err)
	require.EqualValues(t, 2, after[0].WarmHits)
	require.NoError(t, r.db.Exec(`UPDATE warm_histories SET recent=NULL`).Error)
	require.NoError(t, r.db.Exec(`DROP TABLE image_metrics`).Error)
	_, err = r.WarmHistory("docker", "clear")
	require.ErrorContains(t, err, "image_metrics")
}

func TestConcurrentHistoryChangesAndClaimAgreeWithMetrics(t *testing.T) {
	for _, action := range []string{"off", "clear"} {
		t.Run(action, func(t *testing.T) {
			r := executionRepo(t, ":memory:")
			now := time.Now().UTC()
			idle := now.Add(time.Hour)
			row := Sandbox{ID: "reserve", NativeID: "native", RuntimeKind: "docker", AttemptToken: "token",
				Isolation: "default", Security: testsupport.CompatiblePolicy(), ImageRoot: "root", ImageRef: "app",
				Warm: true, Ephemeral: true, ExpiresAt: &idle}
			require.NoError(t, r.CreateOwnership(row))
			row.Publication = &sandbox.Publication{Started: now, HistoryImage: &sandbox.WarmImage{Ref: "app", Root: "root"}}
			done := make(chan error, 1)
			go func() { done <- r.ClaimWarm(row, false, now, idle) }()
			_, err := r.WarmHistory("docker", action)
			require.NoError(t, err)
			require.NoError(t, <-done)
			h, err := r.LoadWarmHistory("docker")
			require.NoError(t, err)
			require.Equal(t, action == "off", h.Disabled)
			metrics, err := r.ImageMetrics("docker")
			require.NoError(t, err)
			require.Len(t, h.Recent, len(metrics))
		})
	}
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
