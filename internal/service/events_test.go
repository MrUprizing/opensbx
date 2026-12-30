package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
	"opensbx/internal/testsupport"

	"github.com/stretchr/testify/require"
)

type stoppedAppleRuntime struct{ sandbox.Runtime }

func (stoppedAppleRuntime) Inspect(context.Context, sandbox.SandboxID) (sandbox.Detail, error) {
	return sandbox.Detail{Summary: sandbox.Summary{Status: "stopped"}}, nil
}

func TestAppleInspectionRestoresConfirmedStopFromHistory(t *testing.T) {
	s, _, _, repo, _, _, path := openPersistentService(t, sandbox.Capabilities{Runtime: "container"})
	s.Runtime = stoppedAppleRuntime{}
	now := time.Now()
	row := database.Sandbox{ID: "app", NativeID: "native", RuntimeKind: "container", Warm: true, Ephemeral: true, AttemptToken: "native",
		Security: testsupport.CompatiblePolicy(), ExpiresAt: new(now.Add(time.Minute)), Publication: &sandbox.Publication{Started: now}}
	require.NoError(t, repo.CreateOwnership(row))
	require.NoError(t, repo.ClaimWarm(row, false, now, now.Add(time.Minute)))
	op, err := repo.BeginStop("container", row.NativeID, "stop")
	require.NoError(t, err)
	require.NoError(t, repo.ObserveRunning(op))
	require.NoError(t, repo.CompleteOperation(*op, nil, nil))
	detail, err := s.Inspect(t.Context(), "app")
	require.NoError(t, err)
	h, err := s.Events(t.Context(), "app")
	require.NoError(t, err)
	finished, err := time.Parse(time.RFC3339Nano, detail.FinishedAt)
	require.NoError(t, err)
	require.Equal(t, h.Sessions[0].EndedAt.UnixMilli(), finished.UnixMilli())
	admin := database.New(path)
	cleanupServiceTestDB(t, admin)
	require.NoError(t, admin.Exec("DROP TABLE sandbox_tags").Error)
	detail, err = s.Inspect(t.Context(), "app")
	require.Error(t, err)
	require.Zero(t, detail)
}

func TestWarningSchedulerRetriesRolledBackWarning(t *testing.T) {
	s, _, _, _, _, _, path := openPersistentService(t, sandbox.Capabilities{Runtime: "fake"})
	created, err := s.Create(t.Context(), createOptions(warmRef))
	require.NoError(t, err)
	row, err := s.repo.FindByID(string(created.ID))
	require.NoError(t, err)
	admin := database.New(path)
	cleanupServiceTestDB(t, admin)
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(62 * time.Second)
		require.NoError(t, s.repo.SetDeadline(row.NativeID, "fake", &deadline))
		require.NoError(t, admin.Exec(`CREATE TRIGGER reject BEFORE INSERT ON event_feed BEGIN SELECT RAISE(ABORT,'disk full'); END`).Error)
		stop := s.StartExpiryWarnings(t.Context())
		defer stop()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		at, _, err := s.repo.NextWarning("fake")
		require.NoError(t, err)
		require.True(t, at.Equal(time.Now()))
		require.NoError(t, admin.Exec("DROP TRIGGER reject").Error)
		time.Sleep(time.Second)
		synctest.Wait()
		h, err := s.Events(t.Context(), created.ID)
		require.NoError(t, err)
		require.Len(t, h.Events, 3)
		require.Equal(t, "expiring", h.Events[2].Type)
	})
}

func TestTelemetryWriteFailurePreservesGuestResults(t *testing.T) {
	s, _, _, _, _, _, path := openPersistentService(t, sandbox.Capabilities{Runtime: "fake"})
	ctx := t.Context()
	created, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	admin := database.New(path)
	cleanupServiceTestDB(t, admin)
	require.NoError(t, admin.Exec("DROP TABLE sandbox_metadata").Error)
	_, err = s.Stats(ctx, created.ID)
	require.NoError(t, err)
	s.Runtime = runRuntime{Runtime: s.Runtime, session: func(context.Context, sandbox.SandboxID, sandbox.ProcessRequest, sandbox.Session) (int, error) {
		return 17, nil
	}}
	code, err := s.Session(ctx, created.ID, sandbox.ProcessRequest{Command: "build"}, sandbox.Session{})
	require.NoError(t, err)
	require.Equal(t, 17, code)
	_, err = s.Events(ctx, created.ID)
	require.Error(t, err)
}

func TestWarningSchedulerWakesOnRenewalAndDrains(t *testing.T) {
	s, _ := warmFixture(t, false, false)
	ctx := t.Context()
	stop := s.StartExpiryWarnings(ctx)
	defer stop()
	created, err := s.Create(ctx, createOptions(warmRef))
	require.NoError(t, err)
	row, err := s.repo.FindByID(string(created.ID))
	require.NoError(t, err)
	_, err = s.ResolveTarget(ctx, "")
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	deadline := time.Now().Add(30 * time.Second)
	require.NoError(t, s.repo.SetDeadline(row.NativeID, "fake", &deadline))
	timeout := time.After(5 * time.Second)
	for {
		page, err := s.RuntimeEvents(ctx, nil)
		require.NoError(t, err)
		if len(page.Events) == 3 {
			require.Equal(t, "expiring", page.Events[2].Type)
			require.Equal(t, deadline.UnixMilli(), page.Events[2].ExpiresAt.UnixMilli())
			h, err := s.Events(ctx, created.ID)
			require.NoError(t, err)
			require.Equal(t, page.Events[2].ID, h.Events[2].ID)
			summary, err := s.RecoverySummary(ctx)
			require.NoError(t, err)
			require.Zero(t, summary.Pending)
			return
		}
		select {
		case <-page.Changed:
		case <-timeout:
			t.Fatalf("missing warning: %+v", page.Events)
		}
	}
}
